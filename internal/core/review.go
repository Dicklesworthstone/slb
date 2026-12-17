// Package core provides review submission and validation logic.
package core

import (
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/Dicklesworthstone/slb/internal/config"
	"github.com/Dicklesworthstone/slb/internal/db"
	"github.com/Dicklesworthstone/slb/internal/integrations"
)

// Review errors.
var (
	ErrRequestNotPending        = db.ErrReviewNotPending
	ErrSelfReview               = db.ErrSelfReview
	ErrAlreadyReviewed          = db.ErrReviewExists
	ErrRequireDiffModel         = db.ErrReviewDifferentModel
	ErrInvalidDecision          = db.ErrReviewInvalidDecision
	ErrMissingSessionKey        = errors.New("session key required for signature")
	ErrSessionKeyMismatch       = db.ErrReviewSessionKeyMismatch
	ErrCrossProjectReviewDenied = errors.New("cross-project review is not authorized by target policy")
)

// ConflictResolution specifies how to handle conflicting reviews.
type ConflictResolution string

const (
	// ConflictAnyRejectionBlocks means any rejection blocks approval (default).
	ConflictAnyRejectionBlocks ConflictResolution = "any_rejection_blocks"
	// ConflictFirstWins means the first response wins.
	ConflictFirstWins ConflictResolution = "first_wins"
	// ConflictHumanBreaksTie means escalate to human on conflict.
	ConflictHumanBreaksTie ConflictResolution = "human_breaks_tie"
)

// ReviewOptions contains parameters for submitting a review.
type ReviewOptions struct {
	// SessionID is the reviewer's session ID (required).
	SessionID string
	// SessionKey is the session's HMAC key for signing (required).
	SessionKey string
	// RequestID is the request being reviewed (required).
	RequestID string
	// Decision is approve or reject (required).
	Decision db.Decision
	// Responses contains structured responses to justification fields.
	Responses db.ReviewResponse
	// Comments contains optional additional comments.
	Comments string
}

// ReviewConfig provides configuration for the review process.
type ReviewConfig struct {
	// ApprovalPolicy must match the request's stored policy. same_host is
	// an explicit low-assurance workflow, never independent authorization.
	ApprovalPolicy db.ApprovalPolicy
	// ConfigPath preserves an explicit policy source for the fresh check under
	// the review transaction's writer reservation.
	ConfigPath string
	// ConflictResolution specifies how to handle conflicting reviews.
	ConflictResolution ConflictResolution
	// TrustedSelfApprove lists agents that can self-approve after delay.
	TrustedSelfApprove []string
	// TrustedSelfApproveDelay is the delay before trusted agents can self-approve.
	TrustedSelfApproveDelay time.Duration
	// DifferentModelTimeout is how long to wait for a different-model reviewer
	// before escalating to human when require_different_model is set.
	DifferentModelTimeout time.Duration
	// ApprovalTTL starts when the decisive review commits, not at creation.
	ApprovalTTL time.Duration
	// CriticalApprovalTTL is the shorter deadline for critical requests.
	CriticalApprovalTTL time.Duration
	// CrossProjectReviews and ReviewPool belong to the target project.
	// ReviewPool contains reviewer agent names, not project paths.
	CrossProjectReviews bool
	ReviewPool          []string
}

// DefaultReviewConfig returns the default review configuration.
func DefaultReviewConfig() ReviewConfig {
	return ReviewConfig{
		ApprovalPolicy:          db.ApprovalPolicyIndependent,
		ConflictResolution:      ConflictAnyRejectionBlocks,
		TrustedSelfApprove:      nil,
		TrustedSelfApproveDelay: 5 * time.Minute,
		DifferentModelTimeout:   5 * time.Minute,
		ApprovalTTL:             30 * time.Minute,
		CriticalApprovalTTL:     10 * time.Minute,
	}
}

// ReviewResult contains the result of submitting a review.
type ReviewResult struct {
	// Review is the created review.
	Review *db.Review
	// RequestStatus always describes the state committed with this vote.
	RequestStatus db.RequestStatus
	// RequestStatusChanged indicates if the request status was updated.
	RequestStatusChanged bool
	// NewRequestStatus is the new request status (if changed).
	NewRequestStatus db.RequestStatus
	// Approvals is the current approval count.
	Approvals int
	// Rejections is the current rejection count.
	Rejections int
}

// ReviewService handles review operations.
type ReviewService struct {
	db       *db.DB
	config   ReviewConfig
	notifier integrations.RequestNotifier
}

// NewReviewService creates a new review service.
func NewReviewService(database *db.DB, config ReviewConfig) *ReviewService {
	return &ReviewService{
		db:       database,
		config:   config,
		notifier: integrations.NoopNotifier{},
	}
}

// SetNotifier sets the notifier for review events (optional).
func (rs *ReviewService) SetNotifier(n integrations.RequestNotifier) {
	if n != nil {
		rs.notifier = n
	}
}

// SubmitReview validates and submits a review for a request.
// Session authentication, request eligibility, the review, and its resulting
// status/approval deadline are checked and committed under one DB write lock.
func (rs *ReviewService) SubmitReview(opts ReviewOptions) (*ReviewResult, error) {
	return rs.submitReview(opts, nil, nil)
}

// SubmitCrossProjectReview authenticates the reviewer against the source
// project's authoritative DB, enforces the target project's agent allowlist,
// then commits a delegated review to the target. The delegated provenance row
// is ended at commit and therefore never expands target-project reviewer capacity.
func (rs *ReviewService) SubmitCrossProjectReview(sourceDB *db.DB, sourceProject string, opts ReviewOptions) (*ReviewResult, error) {
	if sourceDB == nil {
		return nil, ErrCrossProjectReviewDenied
	}
	return rs.submitCrossProjectReview(sourceProject, opts, func(tx *sql.Tx) (*db.Session, error) {
		if tx != nil && sourceDB == rs.db {
			return sourceDB.AuthenticateSessionTx(tx, opts.SessionID, opts.SessionKey)
		}
		return sourceDB.AuthenticateSession(opts.SessionID, opts.SessionKey)
	})
}

// The source reader uses the target transaction when both roles share a DB
// handle. Separate source stores remain independent read snapshots.
func (rs *ReviewService) submitCrossProjectReview(sourceProject string, opts ReviewOptions, authenticate func(*sql.Tx) (*db.Session, error)) (*ReviewResult, error) {
	if authenticate == nil || !rs.config.CrossProjectReviews {
		return nil, ErrCrossProjectReviewDenied
	}
	if opts.SessionKey == "" {
		return nil, ErrSessionKeyMismatch
	}
	session, err := authenticate(nil)
	if errors.Is(err, db.ErrSessionKeyMismatch) {
		return nil, ErrSessionKeyMismatch
	}
	if err != nil {
		return nil, err
	}
	if session == nil {
		return nil, db.ErrReviewDelegationMismatch
	}
	if !session.IsActive() {
		return nil, ErrSessionInactive
	}
	sourceAbs, err := filepath.Abs(sourceProject)
	if err != nil {
		return nil, ErrCrossProjectReviewDenied
	}
	sessionAbs, err := filepath.Abs(session.ProjectPath)
	if err != nil || filepath.Clean(sourceAbs) != filepath.Clean(sessionAbs) {
		return nil, ErrCrossProjectReviewDenied
	}
	allowed := false
	for _, agent := range rs.config.ReviewPool {
		if agent == session.AgentName {
			allowed = true
			break
		}
	}
	if !allowed {
		return nil, ErrCrossProjectReviewDenied
	}
	snapshot := *session
	identity := &db.DelegatedReviewerIdentity{
		SourceProjectPath: filepath.Clean(sourceAbs),
		SourceSessionID:   snapshot.ID,
		AgentName:         snapshot.AgentName,
		Model:             snapshot.Model,
	}
	return rs.submitReview(opts, identity, func(tx *sql.Tx) error {
		// The target writer may have waited while the source session ended,
		// changed identity or lost its key. Recheck before minting provenance
		// for either kind of vote. Separate stores are not one transaction:
		// this is a fresh source observation, not cross-database isolation.
		current, err := authenticate(tx)
		if errors.Is(err, db.ErrSessionKeyMismatch) {
			return ErrSessionKeyMismatch
		}
		if err != nil {
			return err
		}
		if current == nil {
			return db.ErrReviewDelegationMismatch
		}
		if !current.IsActive() {
			return ErrSessionInactive
		}
		if current.ID != snapshot.ID || current.ProjectPath != snapshot.ProjectPath ||
			current.AgentName != snapshot.AgentName || current.Model != snapshot.Model || current.Program != snapshot.Program {
			return db.ErrReviewDelegationMismatch
		}
		return nil
	})
}

func (rs *ReviewService) submitReview(opts ReviewOptions, delegated *db.DelegatedReviewerIdentity, checkSource func(*sql.Tx) error) (*ReviewResult, error) {
	if opts.SessionID == "" {
		return nil, errors.New("session_id is required")
	}
	if opts.RequestID == "" {
		return nil, errors.New("request_id is required")
	}
	if opts.SessionKey == "" {
		return nil, ErrMissingSessionKey
	}
	if rs.config.ApprovalPolicy.Normalized() == db.ApprovalPolicyHostAttested {
		return nil, db.ErrHostAttestationRequired
	}
	review := &db.Review{
		RequestID: opts.RequestID, ReviewerSessionID: opts.SessionID,
		Decision: opts.Decision, Responses: opts.Responses, Comments: opts.Comments,
	}
	outcome, err := rs.db.ApplyReview(review, opts.SessionKey, db.ReviewPolicy{
		ApprovalPolicy:          rs.config.ApprovalPolicy,
		ResolveSettings:         ReviewPolicyResolver(rs.config.ConfigPath, delegated),
		ConflictResolution:      string(rs.config.ConflictResolution),
		TrustedSelfApprove:      rs.config.TrustedSelfApprove,
		TrustedSelfApproveDelay: rs.config.TrustedSelfApproveDelay,
		ApprovalTTL:             rs.config.ApprovalTTL,
		CriticalApprovalTTL:     rs.config.CriticalApprovalTTL,
		DelegatedReviewer:       delegated,
		DelegatedSourceCheck:    checkSource,
	})
	if errors.Is(err, db.ErrReviewSessionInactive) {
		return nil, ErrSessionInactive
	}
	if err != nil {
		return nil, err
	}
	result := &ReviewResult{
		Review: outcome.Review, Approvals: outcome.Approvals, Rejections: outcome.Rejections,
		RequestStatus:        outcome.Request.Status,
		RequestStatusChanged: outcome.StatusChanged,
	}
	if outcome.StatusChanged {
		result.NewRequestStatus = outcome.Request.Status
	}
	// Notifications describe committed state and are never sent on rollback.
	switch opts.Decision {
	case db.DecisionApprove:
		_ = rs.notifier.NotifyRequestApproved(outcome.Request, outcome.Review)
	case db.DecisionReject:
		_ = rs.notifier.NotifyRequestRejected(outcome.Request, outcome.Review)
	}
	return result, nil
}

// ReviewPolicyResolver loads one current target policy after the DB obtains its
// writer reservation and finishes any delegated source read. Decision controls
// are fresh for both votes; opting out of approval does not prevent rejection.
// Configuration files are not part of the SQLite transaction.
func ReviewPolicyResolver(configPath string, delegated *db.DelegatedReviewerIdentity) func(*db.Request, db.Decision) (db.ReviewSettings, error) {
	return func(request *db.Request, decision db.Decision) (db.ReviewSettings, error) {
		var settings db.ReviewSettings
		if request == nil {
			return settings, errors.New("request is required for review policy check")
		}
		if request.ApprovalPolicy.Normalized() == db.ApprovalPolicyHostAttested {
			return settings, fmt.Errorf("%w: %w", db.ErrModeDowngradeForbidden, db.ErrHostAttestationRequired)
		}
		if decision != db.DecisionApprove && decision != db.DecisionReject {
			return settings, ErrInvalidDecision
		}
		if configPath != "" {
			info, err := os.Stat(configPath)
			if err != nil {
				return settings, fmt.Errorf("reading explicit review config: %w", err)
			}
			if !info.Mode().IsRegular() {
				return settings, errors.New("explicit review config is not a regular file")
			}
		}
		cfg, err := config.Load(config.LoadOptions{ProjectDir: request.ProjectPath, ConfigPath: configPath})
		if err != nil {
			return settings, fmt.Errorf("loading current review policy: %w", err)
		}
		if decision == db.DecisionApprove && request.ApprovalPolicy.Normalized() != db.ApprovalPolicy(cfg.General.ApprovalPolicy) {
			return settings, fmt.Errorf("%w: request approval policy is %q, current policy is %q; submit a new request",
				db.ErrReviewPolicyMismatch, request.ApprovalPolicy.Normalized(), cfg.General.ApprovalPolicy)
		}
		if decision == db.DecisionApprove && delegated != nil && !crossProjectReviewerAllowed(cfg.General, delegated.AgentName) {
			return settings, ErrCrossProjectReviewDenied
		}
		settings.ApprovalPolicy = db.ApprovalPolicy(cfg.General.ApprovalPolicy)
		settings.ConflictResolution = cfg.General.ConflictResolution
		settings.TrustedSelfApprove = append([]string(nil), cfg.Agents.TrustedSelfApprove...)
		for _, value := range []struct {
			name   string
			value  int
			unit   time.Duration
			target *time.Duration
		}{
			{"trusted self-approve delay", cfg.Agents.TrustedSelfApproveDelaySecs, time.Second, &settings.TrustedSelfApproveDelay},
			{"approval TTL", cfg.General.ApprovalTTLMins, time.Minute, &settings.ApprovalTTL},
			{"critical approval TTL", cfg.General.ApprovalTTLCriticalMins, time.Minute, &settings.CriticalApprovalTTL},
		} {
			converted, err := pendingDuration(value.value, value.unit)
			if err != nil {
				return db.ReviewSettings{}, fmt.Errorf("invalid %s: %w", value.name, err)
			}
			*value.target = converted
		}
		return settings, nil
	}
}

func crossProjectReviewerAllowed(cfg config.GeneralConfig, agent string) bool {
	if !cfg.CrossProjectReviews {
		return false
	}
	for _, allowed := range cfg.ReviewPool {
		if allowed == agent {
			return true
		}
	}
	return false
}

// isTrustedSelfApprove checks if an agent is in the trusted self-approve list.
func (rs *ReviewService) isTrustedSelfApprove(agentName string) bool {
	for _, trusted := range rs.config.TrustedSelfApprove {
		if trusted == agentName {
			return true
		}
	}
	return false
}

// determineNewStatus determines what status the request should transition to.
func (rs *ReviewService) determineNewStatus(
	request *db.Request,
	decision db.Decision,
	approvals, rejections int,
) db.RequestStatus {
	switch rs.config.ConflictResolution {
	case ConflictAnyRejectionBlocks:
		// Any rejection immediately blocks
		if rejections > 0 {
			return db.StatusRejected
		}
		// Check if we have enough approvals
		if approvals >= request.MinApprovals {
			return db.StatusApproved
		}

	case ConflictFirstWins:
		// First review determines outcome
		if approvals+rejections == 1 {
			if decision == db.DecisionApprove {
				return db.StatusApproved
			}
			return db.StatusRejected
		}

	case ConflictHumanBreaksTie:
		// If there's a mix of approvals and rejections, escalate
		if approvals > 0 && rejections > 0 {
			return db.StatusEscalated
		}
		// Otherwise, check if we have enough approvals
		if approvals >= request.MinApprovals {
			return db.StatusApproved
		}
		// Or if any rejections
		if rejections > 0 {
			return db.StatusRejected
		}
	}

	return "" // No status change
}

// VerifyReview validates a review's signature.
func VerifyReview(review *db.Review, sessionKey string) bool {
	return db.VerifyReviewEvidenceSignature(review, sessionKey)
}

// CanReview is advisory eligibility for the selected decision. The transactional
// writer still authenticates the session and rechecks all current conditions.
func (rs *ReviewService) CanReview(sessionID, requestID string, decision db.Decision) (bool, string) {
	if decision != db.DecisionApprove && decision != db.DecisionReject {
		return false, ErrInvalidDecision.Error()
	}
	// Get session
	session, err := rs.db.GetSession(sessionID)
	if err != nil {
		return false, fmt.Sprintf("session not found: %v", err)
	}
	if !session.IsActive() {
		return false, "session is not active"
	}

	// Get request
	request, err := rs.db.GetRequest(requestID)
	if err != nil {
		return false, fmt.Sprintf("request not found: %v", err)
	}
	if request.ApprovalPolicy.Normalized() == db.ApprovalPolicyHostAttested {
		return false, db.ErrHostAttestationRequired.Error()
	}
	if !CanApprove(request.Status) && (request.Status != db.StatusApproved || decision != db.DecisionReject) {
		return false, fmt.Sprintf("request cannot be reviewed (status: %s)", request.Status)
	}
	if request.Status == db.StatusPending && request.ExpiresAt != nil && !time.Now().Before(*request.ExpiresAt) {
		return false, db.ErrReviewExpired.Error()
	}

	// Check self-review, including a restarted session with the same agent.
	if sessionID == request.RequestorSessionID || session.AgentName == request.RequestorAgent {
		if request.ApprovalPolicy.Normalized() == db.ApprovalPolicySameHost || !rs.isTrustedSelfApprove(session.AgentName) {
			return false, "cannot review your own request"
		}
		delay := rs.config.TrustedSelfApproveDelay
		if time.Since(request.CreatedAt) < delay {
			return false, fmt.Sprintf("trusted self-approve requires %v delay", delay)
		}
	}
	if decision == db.DecisionApprove && request.RequireDifferentModel && !db.ModelsDiffer(request.RequestorModel, session.Model) {
		return false, ErrRequireDiffModel.Error()
	}

	// Check already reviewed (the write path also checks the stable agent name).
	alreadyReviewed, err := rs.db.HasReviewerAlreadyReviewed(requestID, sessionID)
	if err != nil {
		return false, fmt.Sprintf("error checking previous review: %v", err)
	}
	if alreadyReviewed {
		return false, "you have already reviewed this request"
	}

	return true, ""
}

// GetReviewStatus returns the current review status for a request.
type ReviewStatus struct {
	// RequestStatus is the current request status.
	RequestStatus db.RequestStatus
	// Approvals is the current approval count.
	Approvals int
	// Rejections is the current rejection count.
	Rejections int
	// MinApprovals is the required approval count.
	MinApprovals int
	// NeedsMoreApprovals indicates if more approvals are needed.
	NeedsMoreApprovals bool
	// Reviews contains all reviews for the request.
	Reviews []*db.Review
}

// GetReviewStatus retrieves the current review status for a request.
func (rs *ReviewService) GetReviewStatus(requestID string) (*ReviewStatus, error) {
	request, err := rs.db.GetRequest(requestID)
	if err != nil {
		return nil, fmt.Errorf("getting request: %w", err)
	}

	reviews, err := rs.db.ListReviewsForRequest(requestID)
	if err != nil {
		return nil, fmt.Errorf("listing reviews: %w", err)
	}

	approvals, rejections, err := rs.db.CountReviewsByDecision(requestID)
	if err != nil {
		return nil, fmt.Errorf("counting reviews: %w", err)
	}

	return &ReviewStatus{
		RequestStatus:      request.Status,
		Approvals:          approvals,
		Rejections:         rejections,
		MinApprovals:       request.MinApprovals,
		NeedsMoreApprovals: approvals < request.MinApprovals && request.Status == db.StatusPending,
		Reviews:            reviews,
	}, nil
}

// DifferentModelEscalationStatus contains information about whether a request
// should be escalated due to no different-model reviewers being available.
type DifferentModelEscalationStatus struct {
	// NeedsDifferentModel indicates if the request requires a different model.
	NeedsDifferentModel bool `json:"needs_different_model"`
	// RequestorModel is the model that submitted the request.
	RequestorModel string `json:"requestor_model"`
	// DifferentModelAvailable indicates if any different-model session is active.
	DifferentModelAvailable bool `json:"different_model_available"`
	// AvailableModels lists nonblank model labels from active sessions.
	AvailableModels []string `json:"available_models"`
	// SameModelAgents lists agents using the same model as the requestor.
	SameModelAgents []string `json:"same_model_agents"`
	// DifferentModelAgents lists agents using different models.
	DifferentModelAgents []string `json:"different_model_agents"`
	// TimeoutExpired indicates if the different-model timeout has expired.
	TimeoutExpired bool `json:"timeout_expired"`
	// TimeUntilEscalation is the time remaining until escalation (if not expired).
	TimeUntilEscalation time.Duration `json:"time_until_escalation"`
	// ShouldEscalate indicates if the request should be escalated to human.
	ShouldEscalate bool `json:"should_escalate"`
	// EscalationReason provides the reason for escalation.
	EscalationReason string `json:"escalation_reason,omitempty"`
}

// CheckDifferentModelEscalation checks if a request should be escalated due to
// no different-model reviewers being available after the timeout.
func (rs *ReviewService) CheckDifferentModelEscalation(requestID string) (*DifferentModelEscalationStatus, error) {
	request, err := rs.db.GetRequest(requestID)
	if err != nil {
		return nil, fmt.Errorf("getting request: %w", err)
	}

	status := &DifferentModelEscalationStatus{
		NeedsDifferentModel:  request.RequireDifferentModel,
		RequestorModel:       request.RequestorModel,
		AvailableModels:      []string{},
		SameModelAgents:      []string{},
		DifferentModelAgents: []string{},
	}

	// If different model not required, no escalation needed
	if !request.RequireDifferentModel {
		return status, nil
	}

	// Check current active sessions
	modelStatus, err := rs.db.GetDifferentModelStatus(request.ProjectPath, request.RequestorModel)
	if err != nil {
		return nil, fmt.Errorf("checking different model status: %w", err)
	}

	status.DifferentModelAvailable = modelStatus.HasDifferentModel
	status.AvailableModels = modelStatus.AvailableModels

	for _, s := range modelStatus.SameModelSessions {
		status.SameModelAgents = append(status.SameModelAgents, s.AgentName)
	}
	for _, s := range modelStatus.DifferentModelSessions {
		status.DifferentModelAgents = append(status.DifferentModelAgents, s.AgentName)
	}

	// If different model is available, no escalation needed
	if status.DifferentModelAvailable {
		return status, nil
	}

	// Check if timeout has expired
	timeSinceCreation := time.Since(request.CreatedAt)
	status.TimeUntilEscalation = rs.config.DifferentModelTimeout - timeSinceCreation

	if timeSinceCreation >= rs.config.DifferentModelTimeout {
		status.TimeoutExpired = true
		status.ShouldEscalate = true
		status.EscalationReason = fmt.Sprintf(
			"No reviewer with a distinct, nonblank model label is available after %v timeout. "+
				"Requester label: %q; available labels: %q. Supply explicit distinct model labels for different-model review.",
			rs.config.DifferentModelTimeout,
			request.RequestorModel,
			modelStatus.AvailableModels,
		)
	}

	return status, nil
}

// EscalateDifferentModelTimeout escalates a request to human review because
// no different-model reviewer was available within the timeout.
// The state machine requires pending→timeout→escalated transitions.
func (rs *ReviewService) EscalateDifferentModelTimeout(requestID string) error {
	// Verify escalation is warranted
	status, err := rs.CheckDifferentModelEscalation(requestID)
	if err != nil {
		return fmt.Errorf("checking escalation status: %w", err)
	}

	if !status.ShouldEscalate {
		return errors.New("escalation not warranted: different model available or timeout not expired")
	}

	// Get current request status
	request, err := rs.db.GetRequest(requestID)
	if err != nil {
		return fmt.Errorf("getting request: %w", err)
	}

	// State machine requires: pending → timeout → escalated
	if request.Status == db.StatusPending {
		if err := rs.db.UpdateRequestStatus(requestID, db.StatusTimeout); err != nil {
			return fmt.Errorf("transitioning to timeout: %w", err)
		}
	}

	// Now transition to escalated
	if err := rs.db.UpdateRequestStatus(requestID, db.StatusEscalated); err != nil {
		return fmt.Errorf("transitioning to escalated: %w", err)
	}

	return nil
}

// CheckAndEscalatePendingRequests checks all pending requests with
// require_different_model and escalates those that have timed out.
// Returns the number of requests escalated.
func (rs *ReviewService) CheckAndEscalatePendingRequests(projectPath string) (int, error) {
	requests, err := rs.db.ListPendingRequests(projectPath)
	if err != nil {
		return 0, fmt.Errorf("listing pending requests: %w", err)
	}

	escalated := 0
	for _, req := range requests {
		if !req.RequireDifferentModel {
			continue
		}

		status, err := rs.CheckDifferentModelEscalation(req.ID)
		if err != nil {
			continue // Skip this one, don't fail the whole batch
		}

		if status.ShouldEscalate {
			if err := rs.EscalateDifferentModelTimeout(req.ID); err == nil {
				escalated++
			}
		}
	}

	return escalated, nil
}
