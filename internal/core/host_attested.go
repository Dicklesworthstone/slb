package core

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"time"

	"github.com/Dicklesworthstone/slb/internal/db"
	"github.com/Dicklesworthstone/slb/internal/integrations"
)

// HostAttestedOption configures a HostAttestedService.
type HostAttestedOption func(*HostAttestedService)

// WithHostClock overrides the wall clock used for strict expiry checks (now < expires_at).
func WithHostClock(clock func() time.Time) HostAttestedOption {
	return func(s *HostAttestedService) {
		if clock != nil {
			s.clock = clock
		}
	}
}

// WithHostConflictResolution sets the default conflict resolution policy for
// new host-attested requests.
func WithHostConflictResolution(mode ConflictResolution) HostAttestedOption {
	return func(s *HostAttestedService) {
		if mode != "" {
			s.defaultConflict = mode
		}
	}
}

// WithHostApprovalTTL sets the default approval TTL for non-critical host-attested requests.
func WithHostApprovalTTL(ttl time.Duration) HostAttestedOption {
	return func(s *HostAttestedService) {
		if ttl > 0 {
			s.defaultApprovalTTL = ttl
		}
	}
}

// WithHostCriticalApprovalTTL sets the default approval TTL for critical host-attested requests.
func WithHostCriticalApprovalTTL(ttl time.Duration) HostAttestedOption {
	return func(s *HostAttestedService) {
		if ttl > 0 {
			s.criticalApprovalTTL = ttl
		}
	}
}

// WithHostNotifier sets an optional notifier for committed host-attested lifecycle events.
func WithHostNotifier(n integrations.RequestNotifier) HostAttestedOption {
	return func(s *HostAttestedService) {
		if n != nil {
			s.notifier = n
		}
	}
}

// HostAttestedService implements the opt-in host-attested approval contract for
// enforcing host authorities. It requires a HostPrincipalVerifier and refuses
// silent downgrades to advisory same-host review.
type HostAttestedService struct {
	db                  *db.DB
	verifier            db.HostPrincipalVerifier
	clock               func() time.Time
	defaultConflict     ConflictResolution
	defaultApprovalTTL  time.Duration
	criticalApprovalTTL time.Duration
	notifier            integrations.RequestNotifier
}

// NewHostAttestedService creates an opt-in host-attested approval service.
// Both database and verifier are required; there is no unverified fallback.
func NewHostAttestedService(database *db.DB, verifier db.HostPrincipalVerifier, opts ...HostAttestedOption) (*HostAttestedService, error) {
	if database == nil {
		return nil, errors.New("database is required")
	}
	if verifier == nil {
		return nil, db.ErrHostVerifierRequired
	}
	svc := &HostAttestedService{
		db:                  database,
		verifier:            verifier,
		clock:               time.Now,
		defaultConflict:     ConflictAnyRejectionBlocks,
		defaultApprovalTTL:  30 * time.Minute,
		criticalApprovalTTL: 10 * time.Minute,
		notifier:            integrations.NoopNotifier{},
	}
	for _, opt := range opts {
		if opt != nil {
			opt(svc)
		}
	}
	return svc, nil
}

// HostAttestedRequestOptions defines inputs for admitting an opt-in
// host-attested approval request.
type HostAttestedRequestOptions struct {
	// Mode must explicitly opt into db.ApprovalModeHostAttested.
	Mode db.ApprovalMode
	// RequestID optionally fixes the request identifier (UUID generated if empty).
	RequestID string
	// ProjectPath is the absolute project directory.
	ProjectPath string
	// Command is the raw command text.
	Command string
	// Cwd is the absolute command working directory (defaults to ProjectPath if empty).
	Cwd string
	// Shell indicates shell execution mode.
	Shell bool
	// RiskTier defaults to dangerous if empty.
	RiskTier db.RiskTier
	// MinApprovals is required and must be >= 1.
	MinApprovals int
	// Justification explains why the operation is requested.
	Justification db.Justification
	// Attachments are optional context attachments.
	Attachments []db.Attachment
	// RedactPatterns are optional display redaction regexes.
	RedactPatterns []string
	// ProposerAttestation is the host-verified principal chain of the proposer.
	ProposerAttestation db.HostPrincipalAttestation
	// Effect binds canonical effect digest, resolved target generation, and policy revision.
	Effect db.HostEffectBinding
	// CanonicalEffect optionally supplies structured inputs to derive Effect.EffectDigest
	// when Effect.EffectDigest is left empty.
	CanonicalEffect *db.CanonicalEffect
	// ConflictResolution overrides the service default when non-empty.
	ConflictResolution ConflictResolution
	// ApprovalTTL overrides the default TTL after quorum is reached.
	ApprovalTTL time.Duration
	// StrictExpiresAt is the mandatory strict expiry deadline (now < expires_at).
	StrictExpiresAt time.Time
}

// HostAttestedReviewOptions defines inputs for submitting a host-attested
// approval or objection.
type HostAttestedReviewOptions struct {
	// Mode must explicitly be db.ApprovalModeHostAttested.
	Mode db.ApprovalMode
	// RequestID identifies the host-attested request.
	RequestID string
	// ReviewerAttestation is the host-verified principal chain of the reviewer.
	ReviewerAttestation db.HostPrincipalAttestation
	// Decision is approve or reject.
	Decision db.Decision
	// ExpectedEffectDigest optionally asserts the exact reviewed effect digest.
	ExpectedEffectDigest string
	// ExpectedTargetGeneration optionally asserts the exact reviewed target generation.
	ExpectedTargetGeneration string
	// ExpectedPolicyRevision asserts the current host policy revision at review time.
	ExpectedPolicyRevision string
	// Responses contains optional structured justification responses.
	Responses db.ReviewResponse
	// Comments contains optional reviewer comments.
	Comments string
}

// HostAttestedClaimOptions defines inputs for atomically consuming a single-use
// host-attested approval decision before dispatch.
type HostAttestedClaimOptions struct {
	// Mode must explicitly be db.ApprovalModeHostAttested.
	Mode db.ApprovalMode
	// RequestID identifies the approved host-attested request.
	RequestID string
	// DispatchID is the enforcing host's unique attempt identifier used for
	// explicit recovery if the acknowledgement is lost.
	DispatchID string
	// EnforcerAttestation is the host-verified principal chain of the enforcing authority.
	EnforcerAttestation db.HostPrincipalAttestation
	// LiveEffect is the live resolved effect, target generation(s), and policy revision
	// observed immediately before dispatch.
	LiveEffect db.HostEffectBinding
	// ExpectedCommandHash optionally asserts the command hash before dispatch.
	ExpectedCommandHash string
	// CurrentConflictResolution optionally overrides/tightens conflict policy at dispatch.
	CurrentConflictResolution ConflictResolution
}

// HostAttestedRecoverOptions defines inputs for recovering a committed decision
// or terminal outcome after a lost acknowledgement without replaying permission.
type HostAttestedRecoverOptions struct {
	Mode                db.ApprovalMode
	RequestID           string
	DispatchID          string
	DecisionID          string
	EnforcerAttestation db.HostPrincipalAttestation
}

// HostAttestedOutcomeOptions defines inputs for reporting (or idempotently
// recovering) the terminal outcome of a consumed single-use decision.
type HostAttestedOutcomeOptions struct {
	Mode                db.ApprovalMode
	RequestID           string
	DecisionID          string
	DispatchID          string
	EnforcerAttestation db.HostPrincipalAttestation
	Status              db.RequestStatus
	ExitCode            *int
	DurationMs          *int64
	OutcomeSummary      string
	Error               string
}

func requireHostAttestedMode(mode db.ApprovalMode) error {
	switch mode {
	case db.ApprovalModeHostAttested:
		return nil
	case db.ApprovalModeAdvisorySameHost, db.ApprovalModeUnattestedLocal:
		return fmt.Errorf("%w: got mode %q", db.ErrModeDowngradeForbidden, mode)
	case "":
		return fmt.Errorf("%w: mode must be %q", db.ErrHostAttestationRequired, db.ApprovalModeHostAttested)
	default:
		return fmt.Errorf("%w: unknown approval mode %q", db.ErrModeDowngradeForbidden, mode)
	}
}

// CreateRequest verifies the proposer's host principal attestation and persists
// a host-attested approval request bound to its canonical effect digest,
// resolved target generation, policy revision, and strict expiry.
func (s *HostAttestedService) CreateRequest(ctx context.Context, opts HostAttestedRequestOptions) (*db.HostAttestedRequestRecord, error) {
	if err := requireHostAttestedMode(opts.Mode); err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if opts.Command == "" {
		return nil, ErrCommandRequired
	}
	now := s.clock().UTC()
	proposer, err := s.verifier.VerifyPrincipal(ctx, opts.ProposerAttestation, now)
	if err != nil {
		return nil, fmt.Errorf("verifying proposer principal: %w", err)
	}
	argv, err := parseRequestArgv(opts.Command, opts.Shell)
	if err != nil {
		return nil, fmt.Errorf("parsing requested command: %w", err)
	}
	cwdInput := opts.Cwd
	if cwdInput == "" {
		cwdInput = opts.ProjectPath
	}
	cwd, err := bindCommandCWD(cwdInput)
	if err != nil {
		return nil, err
	}
	cmdSpec := db.CommandSpec{
		Raw:   opts.Command,
		Argv:  argv,
		Cwd:   cwd,
		Shell: opts.Shell,
	}
	cmdSpec.DisplayRedacted = ApplyRedaction(opts.Command, opts.RedactPatterns)
	cmdSpec.ContainsSensitive = cmdSpec.DisplayRedacted != opts.Command
	cmdSpec.Hash = db.ComputeCommandHash(cmdSpec)

	effect := opts.Effect
	if effect.TargetGeneration == "" && len(effect.Targets) > 0 {
		gen, err := db.ComputeTargetGeneration(effect.Targets)
		if err != nil {
			return nil, fmt.Errorf("computing target generation: %w", err)
		}
		effect.TargetGeneration = gen
	}
	if opts.CanonicalEffect != nil {
		canonical := *opts.CanonicalEffect
		if canonical.CommandHash == "" {
			canonical.CommandHash = cmdSpec.Hash
		}
		if len(canonical.Targets) == 0 && len(effect.Targets) > 0 {
			canonical.Targets = effect.Targets
		}
		if canonical.ActionScope == "" && effect.ActionScope != "" {
			canonical.ActionScope = effect.ActionScope
		}
		digest, err := db.ComputeCanonicalEffectDigest(canonical)
		if err != nil {
			return nil, fmt.Errorf("computing canonical effect digest: %w", err)
		}
		if effect.EffectDigest != "" && effect.EffectDigest != digest {
			return nil, fmt.Errorf("%w: supplied effect_digest does not match canonical effect", db.ErrEffectDigestMismatch)
		}
		effect.EffectDigest = digest
		if effect.ActionScope == "" {
			effect.ActionScope = canonical.ActionScope
		}
		if len(effect.Targets) == 0 && len(canonical.Targets) > 0 {
			effect.Targets = canonical.Targets
		}
		if effect.TargetGeneration == "" && len(effect.Targets) > 0 {
			gen, err := db.ComputeTargetGeneration(effect.Targets)
			if err != nil {
				return nil, fmt.Errorf("computing target generation: %w", err)
			}
			effect.TargetGeneration = gen
		}
	}

	riskTier := opts.RiskTier
	if riskTier == "" {
		riskTier = db.RiskTierDangerous
	}
	conflictMode := opts.ConflictResolution
	if conflictMode == "" {
		conflictMode = s.defaultConflict
	}
	approvalTTL := opts.ApprovalTTL
	if approvalTTL <= 0 {
		if riskTier == db.RiskTierCritical {
			approvalTTL = s.criticalApprovalTTL
		} else {
			approvalTTL = s.defaultApprovalTTL
		}
	}
	rec, err := s.db.CreateHostAttestedRequest(db.CreateHostAttestedRequestParams{
		RequestID:          opts.RequestID,
		ProjectPath:        opts.ProjectPath,
		Command:            cmdSpec,
		RiskTier:           riskTier,
		MinApprovals:       opts.MinApprovals,
		Justification:      opts.Justification,
		Attachments:        opts.Attachments,
		Proposer:           *proposer,
		Effect:             effect,
		ConflictResolution: string(conflictMode),
		ApprovalTTL:        approvalTTL,
		StrictExpiresAt:    opts.StrictExpiresAt,
		Now:                now,
	})
	if err != nil {
		return nil, err
	}
	_ = s.notifier.NotifyNewRequest(rec.Request)
	return rec, nil
}

// SubmitReview verifies the reviewer's host principal attestation and records
// an approval or objection under one writer reservation.
func (s *HostAttestedService) SubmitReview(ctx context.Context, opts HostAttestedReviewOptions) (*db.HostAttestedReviewOutcome, error) {
	if err := requireHostAttestedMode(opts.Mode); err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	now := s.clock().UTC()
	reviewer, err := s.verifier.VerifyPrincipal(ctx, opts.ReviewerAttestation, now)
	if err != nil {
		return nil, fmt.Errorf("verifying reviewer principal: %w", err)
	}
	outcome, err := s.db.ApplyHostAttestedReview(db.ApplyHostAttestedReviewParams{
		RequestID:                opts.RequestID,
		Reviewer:                 *reviewer,
		Decision:                 opts.Decision,
		ExpectedEffectDigest:     opts.ExpectedEffectDigest,
		ExpectedTargetGeneration: opts.ExpectedTargetGeneration,
		ExpectedPolicyRevision:   opts.ExpectedPolicyRevision,
		Responses:                opts.Responses,
		Comments:                 opts.Comments,
		Now:                      now,
	})
	if err != nil {
		return nil, err
	}
	switch opts.Decision {
	case db.DecisionApprove:
		_ = s.notifier.NotifyRequestApproved(outcome.Record.Request, outcome.Review.Review)
	case db.DecisionReject:
		_ = s.notifier.NotifyRequestRejected(outcome.Record.Request, outcome.Review.Review)
	}
	return outcome, nil
}

// ClaimDecision atomically verifies live effect digest, resolved target
// generation, policy revision, strict expiry, and immutable quorum provenance,
// then consumes the approval ONCE and returns a narrowly scoped single-use
// HostApprovalDecision to the enforcing authority.
func (s *HostAttestedService) ClaimDecision(ctx context.Context, opts HostAttestedClaimOptions) (*db.HostApprovalDecision, error) {
	if err := requireHostAttestedMode(opts.Mode); err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	now := s.clock().UTC()
	enforcer, err := s.verifier.VerifyPrincipal(ctx, opts.EnforcerAttestation, now)
	if err != nil {
		return nil, fmt.Errorf("verifying enforcer principal: %w", err)
	}
	return s.db.ClaimHostAttestedDecision(db.ClaimHostAttestedDecisionParams{
		RequestID:                 opts.RequestID,
		DispatchID:                opts.DispatchID,
		Enforcer:                  *enforcer,
		LiveEffect:                opts.LiveEffect,
		CommandHash:               opts.ExpectedCommandHash,
		CurrentConflictResolution: string(opts.CurrentConflictResolution),
		Now:                       now,
	})
}

// RecoverDecision explicitly recovers a previously committed decision or
// terminal outcome after a lost acknowledgement without replaying permission.
func (s *HostAttestedService) RecoverDecision(ctx context.Context, opts HostAttestedRecoverOptions) (*db.HostApprovalDecision, error) {
	if err := requireHostAttestedMode(opts.Mode); err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	now := s.clock().UTC()
	enforcer, err := s.verifier.VerifyPrincipal(ctx, opts.EnforcerAttestation, now)
	if err != nil {
		return nil, fmt.Errorf("verifying enforcer principal: %w", err)
	}
	return s.db.RecoverHostAttestedDecision(db.RecoverHostAttestedDecisionParams{
		RequestID:  opts.RequestID,
		DispatchID: opts.DispatchID,
		DecisionID: opts.DecisionID,
		Enforcer:   *enforcer,
		Now:        now,
	})
}

// RecordOutcome persists the terminal outcome of a consumed decision. Exact
// retries after a lost acknowledgement return the original committed receipt
// with Recovered=true and zero replay of consumed permission.
func (s *HostAttestedService) RecordOutcome(ctx context.Context, opts HostAttestedOutcomeOptions) (*db.HostApprovalDecision, error) {
	if err := requireHostAttestedMode(opts.Mode); err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	now := s.clock().UTC()
	enforcer, err := s.verifier.VerifyPrincipal(ctx, opts.EnforcerAttestation, now)
	if err != nil {
		return nil, fmt.Errorf("verifying enforcer principal: %w", err)
	}
	return s.db.RecordHostAttestedOutcome(db.RecordHostAttestedOutcomeParams{
		RequestID:      opts.RequestID,
		DecisionID:     opts.DecisionID,
		DispatchID:     opts.DispatchID,
		Enforcer:       *enforcer,
		Status:         opts.Status,
		ExitCode:       opts.ExitCode,
		DurationMs:     opts.DurationMs,
		OutcomeSummary: opts.OutcomeSummary,
		Error:          opts.Error,
		Now:            now,
	})
}

// GetRequest loads a host-attested request and its immutable binding.
func (s *HostAttestedService) GetRequest(requestID string) (*db.HostAttestedRequestRecord, error) {
	return s.db.GetHostAttestedRequest(requestID)
}

// ListReviews returns all host-attested reviews recorded for requestID.
func (s *HostAttestedService) ListReviews(requestID string) ([]*db.HostAttestedReviewRecord, error) {
	return s.db.ListHostAttestedReviews(requestID)
}

// ResolveFilesystemTarget resolves a filesystem path into a canonical
// ResolvedTarget capturing its resolved physical path, OS object identity
// (device/inode where available), size, mtime, mode, and SHA-256 content digest
// for regular files. Mutating or replacing the file changes Generation and/or
// Digest even when the command text targeting the path is unchanged.
func ResolveFilesystemTarget(path string) (db.ResolvedTarget, error) {
	if path == "" {
		return db.ResolvedTarget{}, errors.New("target path is required")
	}
	absPath, err := filepath.Abs(path)
	if err != nil {
		return db.ResolvedTarget{}, fmt.Errorf("resolving target path: %w", err)
	}
	resolved, err := filepath.EvalSymlinks(absPath)
	if err != nil {
		return db.ResolvedTarget{}, fmt.Errorf("resolving target symlinks: %w", err)
	}
	info, err := os.Lstat(resolved)
	if err != nil {
		return db.ResolvedTarget{}, fmt.Errorf("stat target %q: %w", resolved, err)
	}
	var contentDigest string
	if info.Mode().IsRegular() {
		file, err := os.Open(resolved)
		if err != nil {
			return db.ResolvedTarget{}, fmt.Errorf("opening target %q: %w", resolved, err)
		}
		h := sha256.New()
		_, copyErr := io.Copy(h, file)
		closeErr := file.Close()
		if err := errors.Join(copyErr, closeErr); err != nil {
			return db.ResolvedTarget{}, fmt.Errorf("hashing target %q: %w", resolved, err)
		}
		contentDigest = hex.EncodeToString(h.Sum(nil))
	}
	platformID := platformFileIdentity(info)
	genMaterial := fmt.Sprintf("fs-v1|%s|size=%d|mtime=%d|mode=%o|sha256=%s",
		platformID, info.Size(), info.ModTime().UTC().UnixNano(), info.Mode().Perm(), contentDigest)
	genSum := sha256.Sum256([]byte(genMaterial))
	return db.ResolvedTarget{
		TargetID:   resolved,
		Generation: "fs:" + hex.EncodeToString(genSum[:]),
		Digest:     contentDigest,
	}, nil
}
