package db

import (
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"time"

	"github.com/google/uuid"
)

// ErrApprovalExpired indicates an approval deadline has been reached or passed
// under strict expiry semantics (now < expires_at).
var ErrApprovalExpired = errors.New("approval has expired")

const (
	hostAttestedSessionProgram = "host-attested-principal"
	hostAttestedSignatureVer   = 3
)

// hostAttestedApprovalSchema is migration version 9. It stores immutable
// host-attested request bindings, attested reviewer provenance, and single-use
// dispatch decisions separately from advisory same-host workflows.
const hostAttestedApprovalSchema = `
CREATE TABLE host_attested_requests (
  request_id TEXT PRIMARY KEY REFERENCES requests(id) ON DELETE CASCADE,
  mode TEXT NOT NULL CHECK(mode = 'host_attested'),
  authority_id TEXT NOT NULL,
  proposer_attestation_id TEXT NOT NULL,
  proposer_leaf_principal_id TEXT NOT NULL,
  proposer_chain_json TEXT NOT NULL CHECK(json_valid(proposer_chain_json)),
  proposer_chain_digest TEXT NOT NULL,
  proposer_attestation_issued_at TEXT NOT NULL,
  proposer_attestation_expires_at TEXT NOT NULL,
  effect_digest TEXT NOT NULL,
  target_generation TEXT NOT NULL,
  targets_json TEXT NOT NULL CHECK(json_valid(targets_json)),
  policy_revision TEXT NOT NULL,
  action_scope TEXT NOT NULL DEFAULT '',
  conflict_resolution TEXT NOT NULL DEFAULT 'any_rejection_blocks'
    CHECK(conflict_resolution IN ('any_rejection_blocks', 'first_wins', 'human_breaks_tie')),
  approval_ttl_ns INTEGER NOT NULL CHECK(approval_ttl_ns > 0),
  strict_expires_at TEXT NOT NULL,
  approval_strict_expires_at TEXT,
  binding_digest TEXT NOT NULL,
  invalidated_at TEXT,
  invalidation_reason TEXT NOT NULL DEFAULT '',
  created_at TEXT NOT NULL
);

CREATE TRIGGER host_attested_requests_immutable_binding
BEFORE UPDATE ON host_attested_requests
WHEN OLD.request_id IS NOT NEW.request_id
  OR OLD.mode IS NOT NEW.mode
  OR OLD.authority_id IS NOT NEW.authority_id
  OR OLD.proposer_attestation_id IS NOT NEW.proposer_attestation_id
  OR OLD.proposer_leaf_principal_id IS NOT NEW.proposer_leaf_principal_id
  OR OLD.proposer_chain_json IS NOT NEW.proposer_chain_json
  OR OLD.proposer_chain_digest IS NOT NEW.proposer_chain_digest
  OR OLD.proposer_attestation_issued_at IS NOT NEW.proposer_attestation_issued_at
  OR OLD.proposer_attestation_expires_at IS NOT NEW.proposer_attestation_expires_at
  OR OLD.effect_digest IS NOT NEW.effect_digest
  OR OLD.target_generation IS NOT NEW.target_generation
  OR OLD.targets_json IS NOT NEW.targets_json
  OR OLD.policy_revision IS NOT NEW.policy_revision
  OR OLD.action_scope IS NOT NEW.action_scope
  OR OLD.conflict_resolution IS NOT NEW.conflict_resolution
  OR OLD.approval_ttl_ns IS NOT NEW.approval_ttl_ns
  OR OLD.strict_expires_at IS NOT NEW.strict_expires_at
  OR OLD.binding_digest IS NOT NEW.binding_digest
  OR (OLD.invalidated_at IS NOT NULL AND (NEW.invalidated_at IS NOT OLD.invalidated_at OR NEW.invalidation_reason IS NOT OLD.invalidation_reason))
BEGIN
  SELECT RAISE(ABORT, 'host-attested request binding is immutable');
END;

CREATE TABLE host_attested_reviews (
  review_id TEXT PRIMARY KEY REFERENCES reviews(id) ON DELETE CASCADE,
  request_id TEXT NOT NULL REFERENCES host_attested_requests(request_id) ON DELETE CASCADE,
  mode TEXT NOT NULL CHECK(mode = 'host_attested'),
  authority_id TEXT NOT NULL,
  reviewer_attestation_id TEXT NOT NULL,
  reviewer_leaf_principal_id TEXT NOT NULL,
  reviewer_chain_json TEXT NOT NULL CHECK(json_valid(reviewer_chain_json)),
  reviewer_chain_digest TEXT NOT NULL,
  reviewer_attestation_issued_at TEXT NOT NULL,
  reviewer_attestation_expires_at TEXT NOT NULL,
  decision TEXT NOT NULL CHECK(decision IN ('approve', 'reject')),
  effect_digest TEXT NOT NULL,
  target_generation TEXT NOT NULL,
  policy_revision TEXT NOT NULL,
  binding_digest TEXT NOT NULL,
  review_digest TEXT NOT NULL,
  reviewed_at TEXT NOT NULL
);
CREATE INDEX idx_host_attested_reviews_request ON host_attested_reviews(request_id, reviewed_at);

CREATE TRIGGER host_attested_reviews_immutable
BEFORE UPDATE ON host_attested_reviews
BEGIN
  SELECT RAISE(ABORT, 'host-attested review record is immutable');
END;

CREATE TABLE host_attested_decisions (
  decision_id TEXT PRIMARY KEY,
  request_id TEXT NOT NULL UNIQUE REFERENCES host_attested_requests(request_id) ON DELETE CASCADE,
  dispatch_id TEXT NOT NULL,
  mode TEXT NOT NULL CHECK(mode = 'host_attested'),
  approval_policy TEXT NOT NULL CHECK(approval_policy = 'host_attested'),
  assurance TEXT NOT NULL CHECK(assurance = 'host_attested'),
  authority_id TEXT NOT NULL,
  enforcer_attestation_id TEXT NOT NULL,
  enforcer_leaf_principal_id TEXT NOT NULL,
  enforcer_chain_json TEXT NOT NULL CHECK(json_valid(enforcer_chain_json)),
  enforcer_chain_digest TEXT NOT NULL,
  enforcer_attestation_issued_at TEXT NOT NULL,
  enforcer_attestation_expires_at TEXT NOT NULL,
  command_hash TEXT NOT NULL,
  effect_digest TEXT NOT NULL,
  target_generation TEXT NOT NULL,
  targets_json TEXT NOT NULL CHECK(json_valid(targets_json)),
  policy_revision TEXT NOT NULL,
  action_scope TEXT NOT NULL DEFAULT '',
  reviewer_provenance_json TEXT NOT NULL CHECK(json_valid(reviewer_provenance_json)),
  binding_digest TEXT NOT NULL,
  decision_digest TEXT NOT NULL,
  decided_at TEXT NOT NULL,
  expires_at TEXT NOT NULL,
  status TEXT NOT NULL CHECK(status IN ('executing', 'executed', 'execution_failed', 'timed_out')),
  resolved_at TEXT,
  exit_code INTEGER CHECK(exit_code IS NULL OR exit_code >= -1),
  duration_ms INTEGER CHECK(duration_ms IS NULL OR duration_ms >= 0),
  outcome_summary TEXT NOT NULL DEFAULT '',
  error TEXT NOT NULL DEFAULT '',
  CHECK((status = 'executing' AND resolved_at IS NULL AND exit_code IS NULL AND duration_ms IS NULL AND outcome_summary = '' AND error = '')
     OR (status <> 'executing' AND resolved_at IS NOT NULL)),
  CHECK(status <> 'executed' OR (exit_code IS NOT NULL AND exit_code = 0 AND error = ''))
);
CREATE UNIQUE INDEX idx_host_attested_decisions_req_dispatch ON host_attested_decisions(request_id, dispatch_id);

CREATE TRIGGER host_attested_decisions_no_terminal_update
BEFORE UPDATE ON host_attested_decisions
WHEN OLD.status IN ('executed', 'execution_failed', 'timed_out')
BEGIN
  SELECT RAISE(ABORT, 'terminal host-attested decision is immutable');
END;
`

// HostAttestedRequestRecord pairs a persisted Request with its immutable
// host-attested binding and proposer provenance.
type HostAttestedRequestRecord struct {
	Request                 *Request          `json:"request"`
	Mode                    ApprovalMode      `json:"mode"`
	AuthorityID             string            `json:"authority_id"`
	Proposer                VerifiedPrincipal `json:"proposer"`
	Effect                  HostEffectBinding `json:"effect"`
	ConflictResolution      string            `json:"conflict_resolution"`
	ApprovalTTL             time.Duration     `json:"approval_ttl"`
	StrictExpiresAt         time.Time         `json:"strict_expires_at"`
	ApprovalStrictExpiresAt *time.Time        `json:"approval_strict_expires_at,omitempty"`
	BindingDigest           string            `json:"binding_digest"`
	InvalidatedAt           *time.Time        `json:"invalidated_at,omitempty"`
	InvalidationReason      string            `json:"invalidation_reason,omitempty"`
}

// HostAttestedReviewRecord pairs a persisted Review with its host-verified
// reviewer provenance and effect binding.
type HostAttestedReviewRecord struct {
	Review           *Review           `json:"review"`
	Mode             ApprovalMode      `json:"mode"`
	AuthorityID      string            `json:"authority_id"`
	Reviewer         VerifiedPrincipal `json:"reviewer"`
	EffectDigest     string            `json:"effect_digest"`
	TargetGeneration string            `json:"target_generation"`
	PolicyRevision   string            `json:"policy_revision"`
	BindingDigest    string            `json:"binding_digest"`
	ReviewDigest     string            `json:"review_digest"`
	ReviewedAt       time.Time         `json:"reviewed_at"`
}

// HostAttestedReviewOutcome describes the committed result of a host-attested review.
type HostAttestedReviewOutcome struct {
	Record        *HostAttestedRequestRecord `json:"record"`
	Review        *HostAttestedReviewRecord  `json:"review"`
	Approvals     int                        `json:"approvals"`
	Rejections    int                        `json:"rejections"`
	StatusChanged bool                       `json:"status_changed"`
}

// HostApprovalDecision is the narrowly scoped, single-use decision returned to
// the enforcing authority. Recovered decisions and completion receipts always
// set Permitted=false and PermitReplayable=false so consumed permission can
// never be replayed.
type HostApprovalDecision struct {
	DecisionID         string              `json:"decision_id"`
	RequestID          string              `json:"request_id"`
	DispatchID         string              `json:"dispatch_id"`
	Mode               ApprovalMode        `json:"mode"`
	ApprovalPolicy     ApprovalPolicy      `json:"approval_policy"`
	Assurance          ReviewAssurance     `json:"assurance"`
	AuthorityID        string              `json:"authority_id"`
	Permitted          bool                `json:"permitted"`
	SingleUse          bool                `json:"single_use"`
	PermitReplayable   bool                `json:"permit_replayable"`
	Recovered          bool                `json:"recovered"`
	CommandHash        string              `json:"command_hash"`
	Effect             HostEffectBinding   `json:"effect"`
	Enforcer           VerifiedPrincipal   `json:"enforcer"`
	ReviewerPrincipals []VerifiedPrincipal `json:"reviewer_principals"`
	BindingDigest      string              `json:"binding_digest"`
	DecisionDigest     string              `json:"decision_digest"`
	DecidedAt          time.Time           `json:"decided_at"`
	ExpiresAt          time.Time           `json:"expires_at"`
	Status             RequestStatus       `json:"status"`
	ResolvedAt         *time.Time          `json:"resolved_at,omitempty"`
	ExitCode           *int                `json:"exit_code,omitempty"`
	DurationMs         *int64              `json:"duration_ms,omitempty"`
	OutcomeSummary     string              `json:"outcome_summary,omitempty"`
	Error              string              `json:"error,omitempty"`
}

// CreateHostAttestedRequestParams holds validated inputs for creating an
// immutable host-attested request.
type CreateHostAttestedRequestParams struct {
	RequestID          string
	ProjectPath        string
	Command            CommandSpec
	RiskTier           RiskTier
	MinApprovals       int
	Justification      Justification
	Attachments        []Attachment
	Proposer           VerifiedPrincipal
	Effect             HostEffectBinding
	ConflictResolution string
	ApprovalTTL        time.Duration
	StrictExpiresAt    time.Time
	Now                time.Time
}

// ApplyHostAttestedReviewParams holds inputs for committing a host-attested review.
type ApplyHostAttestedReviewParams struct {
	RequestID                string
	Reviewer                 VerifiedPrincipal
	Decision                 Decision
	ExpectedEffectDigest     string
	ExpectedTargetGeneration string
	ExpectedPolicyRevision   string
	Responses                ReviewResponse
	Comments                 string
	Now                      time.Time
}

// ClaimHostAttestedDecisionParams holds inputs for atomically consuming a
// single-use host-attested approval decision against live host state.
type ClaimHostAttestedDecisionParams struct {
	RequestID                 string
	DispatchID                string
	Enforcer                  VerifiedPrincipal
	LiveEffect                HostEffectBinding
	CommandHash               string
	CurrentConflictResolution string
	Now                       time.Time
}

// RecoverHostAttestedDecisionParams holds inputs for recovering a previously
// committed decision or terminal outcome after a lost acknowledgement.
type RecoverHostAttestedDecisionParams struct {
	RequestID  string
	DispatchID string
	DecisionID string
	Enforcer   VerifiedPrincipal
	Now        time.Time
}

// RecordHostAttestedOutcomeParams holds inputs for recording (or idempotently
// recovering after lost ack) the terminal outcome of a consumed decision.
type RecordHostAttestedOutcomeParams struct {
	RequestID      string
	DecisionID     string
	DispatchID     string
	Enforcer       VerifiedPrincipal
	Status         RequestStatus
	ExitCode       *int
	DurationMs     *int64
	OutcomeSummary string
	Error          string
	Now            time.Time
}

func validateHostConflictResolution(mode string) (string, error) {
	if mode == "" {
		return "any_rejection_blocks", nil
	}
	switch mode {
	case "any_rejection_blocks", "first_wins", "human_breaks_tie":
		return mode, nil
	default:
		return "", fmt.Errorf("invalid host-attested conflict resolution %q", mode)
	}
}

func ensureHostAttestedSessionTx(tx *sql.Tx, project string, principal VerifiedPrincipal, now time.Time) (string, error) {
	if err := principal.Validate(); err != nil {
		return "", err
	}
	binding := []byte("slb-host-attested-session-v1\x00")
	for _, field := range []string{project, principal.AuthorityID, principal.AttestationID, principal.ChainDigest} {
		binding = fmt.Appendf(binding, "%d:%s", len(field), field)
	}
	sum := sha256.Sum256(binding)
	id := "hap-" + hex.EncodeToString(sum[:16])
	ts := now.UTC().Format(time.RFC3339Nano)
	_, err := tx.Exec(`
		INSERT OR IGNORE INTO sessions (
			id, agent_name, program, model, project_path, session_key, session_key_digest,
			started_at, last_active_at, ended_at
		) VALUES (?, ?, ?, '', ?, '', NULL, ?, ?, ?)
	`, id, principal.LeafPrincipalID, hostAttestedSessionProgram, project, ts, ts, ts)
	if err != nil {
		return "", fmt.Errorf("recording host-attested provenance session: %w", err)
	}
	var agent, program, storedProject string
	var digest, ended sql.NullString
	if err := tx.QueryRow(`
		SELECT agent_name, COALESCE(program, ''), project_path, session_key_digest, ended_at
		FROM sessions WHERE id = ?
	`, id).Scan(&agent, &program, &storedProject, &digest, &ended); err != nil {
		return "", fmt.Errorf("reading host-attested provenance session: %w", err)
	}
	if program != hostAttestedSessionProgram || storedProject != project || agent != principal.LeafPrincipalID ||
		digest.Valid || !ended.Valid {
		return "", fmt.Errorf("%w: provenance session integrity mismatch", ErrHostAttestationInvalid)
	}
	return id, nil
}

// CreateHostAttestedRequest atomically persists a host-attested approval request
// bound to a verified proposer principal chain, canonical effect digest, resolved
// target generation, policy revision, and strict expiry (now < expires_at).
func (db *DB) CreateHostAttestedRequest(params CreateHostAttestedRequestParams) (*HostAttestedRequestRecord, error) {
	now := params.Now
	if now.IsZero() {
		now = time.Now().UTC()
	} else {
		now = now.UTC()
	}
	if params.ProjectPath == "" || !filepath.IsAbs(params.ProjectPath) {
		return nil, errors.New("host-attested request requires an absolute project_path")
	}
	if err := params.Proposer.Validate(); err != nil {
		return nil, err
	}
	if !now.Before(params.Proposer.ExpiresAt) {
		return nil, fmt.Errorf("%w: proposer attestation expired", ErrHostAttestationExpired)
	}
	if now.Before(params.Proposer.IssuedAt) {
		return nil, fmt.Errorf("%w: proposer attestation is not yet valid", ErrHostAttestationInvalid)
	}
	canonicalEffect, err := params.Effect.Canonical()
	if err != nil {
		return nil, fmt.Errorf("invalid host effect binding: %w", err)
	}
	if !params.RiskTier.Valid() {
		return nil, fmt.Errorf("invalid risk tier %q", params.RiskTier)
	}
	if params.MinApprovals < 1 {
		return nil, errors.New("host-attested approval requires min_approvals >= 1")
	}
	if params.StrictExpiresAt.IsZero() || !now.Before(params.StrictExpiresAt.UTC()) {
		return nil, fmt.Errorf("%w: strict expires_at must be strictly in the future", ErrReviewExpired)
	}
	conflictMode, err := validateHostConflictResolution(params.ConflictResolution)
	if err != nil {
		return nil, err
	}
	approvalTTL := params.ApprovalTTL
	if approvalTTL <= 0 {
		if params.RiskTier == RiskTierCritical {
			approvalTTL = 10 * time.Minute
		} else {
			approvalTTL = 30 * time.Minute
		}
	}
	cmd := params.Command
	computedHash := ComputeCommandHash(cmd)
	if cmd.Hash != "" && cmd.Hash != computedHash {
		return nil, errors.New("command hash does not match command spec")
	}
	cmd.Hash = computedHash

	requestID := params.RequestID
	if requestID == "" {
		requestID = uuid.New().String()
	}
	strictExpiry := params.StrictExpiresAt.UTC()
	bindingDigest := HostRequestBindingDigest(
		requestID, params.ProjectPath, cmd.Hash, params.Proposer.AuthorityID, params.Proposer.ChainDigest,
		canonicalEffect, params.RiskTier, params.MinApprovals, conflictMode, strictExpiry,
	)

	argvJSON, err := json.Marshal(cmd.Argv)
	if err != nil {
		return nil, fmt.Errorf("encoding command argv: %w", err)
	}
	attachmentsJSON, err := json.Marshal(params.Attachments)
	if err != nil {
		return nil, fmt.Errorf("encoding attachments: %w", err)
	}
	chainJSON, err := json.Marshal([]PrincipalLink(params.Proposer.Chain))
	if err != nil {
		return nil, fmt.Errorf("encoding proposer chain: %w", err)
	}
	targetsSlice := canonicalEffect.Targets
	if targetsSlice == nil {
		targetsSlice = []ResolvedTarget{}
	}
	targetsJSON, err := json.Marshal(targetsSlice)
	if err != nil {
		return nil, fmt.Errorf("encoding resolved targets: %w", err)
	}

	var record *HostAttestedRequestRecord
	err = db.Transaction(func(tx *sql.Tx) error {
		sessionID, err := ensureHostAttestedSessionTx(tx, params.ProjectPath, params.Proposer, now)
		if err != nil {
			return err
		}
		_, err = tx.Exec(`
			INSERT INTO requests (
				id, project_path,
				command_raw, command_argv_json, command_cwd, command_shell, command_hash,
				command_display_redacted, command_contains_sensitive,
				risk_tier, requestor_session_id, requestor_agent, requestor_model,
				justification_reason, justification_expected_effect, justification_goal, justification_safety_argument,
				dry_run_command, dry_run_output, attachments_json,
				status, min_approvals, require_different_model,
				created_at, expires_at, approval_expires_at, approval_policy
			) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, '', ?, ?, ?, ?, NULL, NULL, ?, 'pending', ?, 0, ?, ?, NULL, 'host_attested')
		`,
			requestID, params.ProjectPath,
			cmd.Raw, string(argvJSON), cmd.Cwd, boolToInt(cmd.Shell), cmd.Hash,
			nullString(cmd.DisplayRedacted), boolToInt(cmd.ContainsSensitive),
			string(params.RiskTier), sessionID, params.Proposer.LeafPrincipalID,
			params.Justification.Reason, nullString(params.Justification.ExpectedEffect),
			nullString(params.Justification.Goal), nullString(params.Justification.SafetyArgument),
			string(attachmentsJSON), params.MinApprovals,
			now.Format(time.RFC3339Nano), strictExpiry.Format(time.RFC3339Nano),
		)
		if err != nil {
			return fmt.Errorf("inserting host-attested request: %w", err)
		}
		_, err = tx.Exec(`
			INSERT INTO host_attested_requests (
				request_id, mode, authority_id,
				proposer_attestation_id, proposer_leaf_principal_id,
				proposer_chain_json, proposer_chain_digest,
				proposer_attestation_issued_at, proposer_attestation_expires_at,
				effect_digest, target_generation, targets_json, policy_revision, action_scope,
				conflict_resolution, approval_ttl_ns, strict_expires_at, approval_strict_expires_at,
				binding_digest, invalidated_at, invalidation_reason, created_at
			) VALUES (?, 'host_attested', ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, NULL, ?, NULL, '', ?)
		`,
			requestID, params.Proposer.AuthorityID,
			params.Proposer.AttestationID, params.Proposer.LeafPrincipalID,
			string(chainJSON), params.Proposer.ChainDigest,
			params.Proposer.IssuedAt.UTC().Format(time.RFC3339Nano),
			params.Proposer.ExpiresAt.UTC().Format(time.RFC3339Nano),
			canonicalEffect.EffectDigest, canonicalEffect.TargetGeneration, string(targetsJSON),
			canonicalEffect.PolicyRevision, canonicalEffect.ActionScope,
			conflictMode, int64(approvalTTL), strictExpiry.Format(time.RFC3339Nano),
			bindingDigest, now.Format(time.RFC3339Nano),
		)
		if err != nil {
			return fmt.Errorf("inserting host-attested binding: %w", err)
		}
		record, err = db.getHostAttestedRequestTx(tx, requestID)
		return err
	})
	if err != nil {
		return nil, err
	}
	return record, nil
}

// GetHostAttestedRequest retrieves a host-attested request and its immutable binding.
func (db *DB) GetHostAttestedRequest(requestID string) (*HostAttestedRequestRecord, error) {
	var record *HostAttestedRequestRecord
	err := db.Transaction(func(tx *sql.Tx) error {
		var err error
		record, err = db.getHostAttestedRequestTx(tx, requestID)
		return err
	})
	if err != nil {
		return nil, err
	}
	return record, nil
}

func (db *DB) getHostAttestedRequestTx(tx *sql.Tx, requestID string) (*HostAttestedRequestRecord, error) {
	req, err := db.GetRequestTx(tx, requestID)
	if err != nil {
		return nil, err
	}
	if req.ApprovalPolicy.Normalized() != ApprovalPolicyHostAttested {
		return nil, fmt.Errorf("%w: request %s has policy %q", ErrModeDowngradeForbidden, requestID, req.ApprovalPolicy.Normalized())
	}
	rec := &HostAttestedRequestRecord{Request: req}
	var mode, chainJSON, targetsJSON, propIssued, propExpires, strictExp, createdAt string
	var approvalStrictExp, invalidatedAt sql.NullString
	var ttlNs int64
	err = tx.QueryRow(`
		SELECT mode, authority_id,
			proposer_attestation_id, proposer_leaf_principal_id,
			proposer_chain_json, proposer_chain_digest,
			proposer_attestation_issued_at, proposer_attestation_expires_at,
			effect_digest, target_generation, targets_json, policy_revision, action_scope,
			conflict_resolution, approval_ttl_ns, strict_expires_at, approval_strict_expires_at,
			binding_digest, invalidated_at, invalidation_reason, created_at
		FROM host_attested_requests WHERE request_id = ?
	`, requestID).Scan(
		&mode, &rec.AuthorityID,
		&rec.Proposer.AttestationID, &rec.Proposer.LeafPrincipalID,
		&chainJSON, &rec.Proposer.ChainDigest,
		&propIssued, &propExpires,
		&rec.Effect.EffectDigest, &rec.Effect.TargetGeneration, &targetsJSON,
		&rec.Effect.PolicyRevision, &rec.Effect.ActionScope,
		&rec.ConflictResolution, &ttlNs, &strictExp, &approvalStrictExp,
		&rec.BindingDigest, &invalidatedAt, &rec.InvalidationReason, &createdAt,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, fmt.Errorf("%w: missing host-attested binding for request %s", ErrInvalidApprovalProof, requestID)
	}
	if err != nil {
		return nil, fmt.Errorf("reading host-attested binding: %w", err)
	}
	rec.Mode = ApprovalMode(mode)
	rec.Proposer.AuthorityID = rec.AuthorityID
	rec.ApprovalTTL = time.Duration(ttlNs)
	if err := json.Unmarshal([]byte(chainJSON), &rec.Proposer.Chain); err != nil {
		return nil, fmt.Errorf("decoding proposer chain: %w", err)
	}
	rec.Proposer.ControllingPrincipals = rec.Proposer.Chain.ControllingIDs()
	if rec.Proposer.IssuedAt, err = time.Parse(time.RFC3339Nano, propIssued); err != nil {
		return nil, fmt.Errorf("parsing proposer issued_at: %w", err)
	}
	if rec.Proposer.ExpiresAt, err = time.Parse(time.RFC3339Nano, propExpires); err != nil {
		return nil, fmt.Errorf("parsing proposer expires_at: %w", err)
	}
	var targets []ResolvedTarget
	if err := json.Unmarshal([]byte(targetsJSON), &targets); err != nil {
		return nil, fmt.Errorf("decoding resolved targets: %w", err)
	}
	if len(targets) > 0 {
		rec.Effect.Targets = targets
	}
	if rec.StrictExpiresAt, err = time.Parse(time.RFC3339Nano, strictExp); err != nil {
		return nil, fmt.Errorf("parsing strict_expires_at: %w", err)
	}
	if approvalStrictExp.Valid && approvalStrictExp.String != "" {
		t, err := time.Parse(time.RFC3339Nano, approvalStrictExp.String)
		if err != nil {
			return nil, fmt.Errorf("parsing approval_strict_expires_at: %w", err)
		}
		rec.ApprovalStrictExpiresAt = &t
	}
	if invalidatedAt.Valid && invalidatedAt.String != "" {
		t, err := time.Parse(time.RFC3339Nano, invalidatedAt.String)
		if err != nil {
			return nil, fmt.Errorf("parsing invalidated_at: %w", err)
		}
		rec.InvalidatedAt = &t
	}
	if err := verifyHostBindingIntegrity(rec); err != nil {
		return nil, err
	}
	return rec, nil
}

func verifyHostBindingIntegrity(rec *HostAttestedRequestRecord) error {
	if rec == nil || rec.Request == nil {
		return fmt.Errorf("%w: missing host-attested record", ErrInvalidApprovalProof)
	}
	if rec.Mode != ApprovalModeHostAttested || rec.Request.ApprovalPolicy.Normalized() != ApprovalPolicyHostAttested {
		return fmt.Errorf("%w: mode mismatch", ErrModeDowngradeForbidden)
	}
	if err := rec.Proposer.Validate(); err != nil {
		return fmt.Errorf("%w: %w", ErrInvalidApprovalProof, err)
	}
	canonicalEffect, err := rec.Effect.Canonical()
	if err != nil {
		return fmt.Errorf("%w: %w", ErrInvalidApprovalProof, err)
	}
	if rec.Request.Command.Hash == "" || ComputeCommandHash(rec.Request.Command) != rec.Request.Command.Hash {
		return fmt.Errorf("%w: command hash mismatch", ErrInvalidApprovalProof)
	}
	expected := HostRequestBindingDigest(
		rec.Request.ID, rec.Request.ProjectPath, rec.Request.Command.Hash,
		rec.AuthorityID, rec.Proposer.ChainDigest, canonicalEffect,
		rec.Request.RiskTier, rec.Request.MinApprovals, rec.ConflictResolution, rec.StrictExpiresAt,
	)
	if !constantTimeEqual(rec.BindingDigest, expected) {
		return fmt.Errorf("%w: host-attested binding digest mismatch", ErrInvalidApprovalProof)
	}
	return nil
}

// ListHostAttestedReviews lists all host-attested reviews for a request in commit order.
func (db *DB) ListHostAttestedReviews(requestID string) ([]*HostAttestedReviewRecord, error) {
	var list []*HostAttestedReviewRecord
	err := db.Transaction(func(tx *sql.Tx) error {
		var err error
		list, err = db.listHostAttestedReviewsTx(tx, requestID)
		return err
	})
	return list, err
}

func (db *DB) listHostAttestedReviewsTx(tx *sql.Tx, requestID string) ([]*HostAttestedReviewRecord, error) {
	rows, err := tx.Query(`
		SELECT h.review_id, h.mode, h.authority_id,
			h.reviewer_attestation_id, h.reviewer_leaf_principal_id,
			h.reviewer_chain_json, h.reviewer_chain_digest,
			h.reviewer_attestation_issued_at, h.reviewer_attestation_expires_at,
			h.decision, r.decision, h.effect_digest, h.target_generation, h.policy_revision,
			h.binding_digest, h.review_digest, h.reviewed_at,
			r.reviewer_session_id, r.reviewer_agent, r.reviewer_model,
			r.signature, r.signature_timestamp, r.responses_json, r.comments, r.created_at,
			r.approval_policy, r.assurance, r.command_hash, r.request_binding, r.signature_version
		FROM host_attested_reviews h
		JOIN reviews r ON r.id = h.review_id
		WHERE h.request_id = ?
		ORDER BY h.rowid ASC
	`, requestID)
	if err != nil {
		return nil, fmt.Errorf("reading host-attested reviews: %w", err)
	}
	defer rows.Close()
	var list []*HostAttestedReviewRecord
	for rows.Next() {
		rec := &HostAttestedReviewRecord{Review: &Review{RequestID: requestID}}
		var mode, chainJSON, issuedAt, expiresAt, decision, rawDecision, reviewedAt string
		var sigTs, createdAt string
		var responsesJSON, comments sql.NullString
		if err := rows.Scan(
			&rec.Review.ID, &mode, &rec.AuthorityID,
			&rec.Reviewer.AttestationID, &rec.Reviewer.LeafPrincipalID,
			&chainJSON, &rec.Reviewer.ChainDigest,
			&issuedAt, &expiresAt,
			&decision, &rawDecision, &rec.EffectDigest, &rec.TargetGeneration, &rec.PolicyRevision,
			&rec.BindingDigest, &rec.ReviewDigest, &reviewedAt,
			&rec.Review.ReviewerSessionID, &rec.Review.ReviewerAgent, &rec.Review.ReviewerModel,
			&rec.Review.Signature, &sigTs, &responsesJSON, &comments, &createdAt,
			&rec.Review.ApprovalPolicy, &rec.Review.Assurance, &rec.Review.CommandHash,
			&rec.Review.RequestBinding, &rec.Review.SignatureVersion,
		); err != nil {
			return nil, fmt.Errorf("scanning host-attested review: %w", err)
		}
		if decision != rawDecision {
			return nil, fmt.Errorf("%w: review %s decision mismatch between reviews and host_attested_reviews", ErrInvalidApprovalProof, rec.Review.ID)
		}
		rec.Mode = ApprovalMode(mode)
		rec.Reviewer.AuthorityID = rec.AuthorityID
		rec.Review.Decision = Decision(decision)
		if err := json.Unmarshal([]byte(chainJSON), &rec.Reviewer.Chain); err != nil {
			return nil, fmt.Errorf("decoding reviewer chain: %w", err)
		}
		rec.Reviewer.ControllingPrincipals = rec.Reviewer.Chain.ControllingIDs()
		if rec.Reviewer.IssuedAt, err = time.Parse(time.RFC3339Nano, issuedAt); err != nil {
			return nil, fmt.Errorf("parsing reviewer issued_at: %w", err)
		}
		if rec.Reviewer.ExpiresAt, err = time.Parse(time.RFC3339Nano, expiresAt); err != nil {
			return nil, fmt.Errorf("parsing reviewer expires_at: %w", err)
		}
		if rec.ReviewedAt, err = time.Parse(time.RFC3339Nano, reviewedAt); err != nil {
			return nil, fmt.Errorf("parsing reviewed_at: %w", err)
		}
		rec.Review.SignatureTimestamp, _ = time.Parse(time.RFC3339Nano, sigTs)
		rec.Review.CreatedAt, _ = time.Parse(time.RFC3339Nano, createdAt)
		if responsesJSON.Valid {
			_ = json.Unmarshal([]byte(responsesJSON.String), &rec.Review.Responses)
		}
		if comments.Valid {
			rec.Review.Comments = comments.String
		}
		list = append(list, rec)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return list, nil
}

// ApplyHostAttestedReview atomically records a host-attested approval or
// objection under one writer reservation. It enforces immutable authority
// provenance independence (rejecting restarted proposers and multiple identities
// controlled by a single delegate while permitting independent principals sharing
// a neutral session provisioner), binding checks, strict expiry, and existing
// conflict/late-objection semantics.
func (db *DB) ApplyHostAttestedReview(params ApplyHostAttestedReviewParams) (*HostAttestedReviewOutcome, error) {
	now := params.Now
	if now.IsZero() {
		now = time.Now().UTC()
	} else {
		now = now.UTC()
	}
	if params.RequestID == "" {
		return nil, errors.New("request_id is required")
	}
	if params.Decision != DecisionApprove && params.Decision != DecisionReject {
		return nil, ErrReviewInvalidDecision
	}
	if err := params.Reviewer.Validate(); err != nil {
		return nil, err
	}
	if now.Before(params.Reviewer.IssuedAt) {
		return nil, fmt.Errorf("%w: reviewer attestation is not yet valid", ErrHostAttestationInvalid)
	}
	if !now.Before(params.Reviewer.ExpiresAt) {
		return nil, fmt.Errorf("%w: reviewer attestation expired", ErrHostAttestationExpired)
	}

	var outcome *HostAttestedReviewOutcome
	err := db.Transaction(func(tx *sql.Tx) error {
		// Writable transactions begin with BEGIN IMMEDIATE, so the writer lock
		// is already held. Reading before any write avoids firing terminal
		// immutability triggers when rejecting late reviews on consumed work.
		rec, err := db.getHostAttestedRequestTx(tx, params.RequestID)
		if err != nil {
			return err
		}
		req := rec.Request
		if params.Reviewer.AuthorityID != rec.AuthorityID {
			return fmt.Errorf("%w: reviewer authority %q does not match request authority %q",
				ErrHostAttestationInvalid, params.Reviewer.AuthorityID, rec.AuthorityID)
		}
		if rec.InvalidatedAt != nil {
			return fmt.Errorf("%w: %s", ErrApprovalInvalidated, rec.InvalidationReason)
		}
		var existingDecisionCount int
		if err := tx.QueryRow(`SELECT COUNT(*) FROM host_attested_decisions WHERE request_id = ?`, req.ID).Scan(&existingDecisionCount); err != nil {
			return fmt.Errorf("checking committed decision: %w", err)
		}
		if existingDecisionCount > 0 || req.Status == StatusExecuting || req.Status == StatusExecuted ||
			req.Status == StatusExecutionFailed || req.Status == StatusTimedOut {
			return fmt.Errorf("%w: %w", ErrApprovalAlreadyConsumed, ErrReviewNotPending)
		}
		if req.Status != StatusPending && req.Status != StatusEscalated &&
			(req.Status != StatusApproved || params.Decision != DecisionReject) {
			return fmt.Errorf("%w: status is %s", ErrReviewNotPending, req.Status)
		}
		if (req.Status == StatusPending || req.Status == StatusEscalated) && !now.Before(rec.StrictExpiresAt) {
			return ErrReviewExpired
		}
		if params.ExpectedPolicyRevision != "" && params.ExpectedPolicyRevision != rec.Effect.PolicyRevision {
			return fmt.Errorf("%w: expected %q, bound %q", ErrPolicyRevisionMismatch, params.ExpectedPolicyRevision, rec.Effect.PolicyRevision)
		}
		if params.ExpectedTargetGeneration != "" && params.ExpectedTargetGeneration != rec.Effect.TargetGeneration {
			return fmt.Errorf("%w: expected %q, bound %q", ErrTargetGenerationMismatch, params.ExpectedTargetGeneration, rec.Effect.TargetGeneration)
		}
		if params.ExpectedEffectDigest != "" && params.ExpectedEffectDigest != rec.Effect.EffectDigest {
			return fmt.Errorf("%w: expected %q, bound %q", ErrEffectDigestMismatch, params.ExpectedEffectDigest, rec.Effect.EffectDigest)
		}

		// Self-review check against immutable authority provenance (catches
		// restarted proposers and proposer-controlled delegates regardless of
		// self-reported names or session IDs).
		if independent, shared := PrincipalsIndependent(rec.Proposer.Chain, params.Reviewer.Chain); !independent {
			return fmt.Errorf("%w: shared controlling authority %q", ErrSelfReview, shared)
		}

		// Check all existing reviews for integrity and provenance independence.
		existingReviews, err := verifyHostAttestedReviewsTx(tx, rec)
		if err != nil {
			return err
		}
		for _, existing := range existingReviews {
			if independent, shared := PrincipalsIndependent(existing.Reviewer.Chain, params.Reviewer.Chain); !independent {
				return fmt.Errorf("%w: %w: shared controlling authority %q", ErrNonIndependentReviewer, ErrReviewExists, shared)
			}
		}

		sessionID, err := ensureHostAttestedSessionTx(tx, req.ProjectPath, params.Reviewer, now)
		if err != nil {
			return err
		}
		reviewID := uuid.New().String()
		reviewDigest := computeHostReviewDigest(
			reviewID, req.ID, rec.AuthorityID, params.Reviewer.AttestationID, params.Reviewer.ChainDigest,
			params.Decision, rec.Effect.EffectDigest, rec.Effect.TargetGeneration, rec.Effect.PolicyRevision,
			rec.BindingDigest, now,
		)
		review := &Review{
			ID:                 reviewID,
			RequestID:          req.ID,
			ReviewerSessionID:  sessionID,
			ReviewerAgent:      params.Reviewer.LeafPrincipalID,
			ReviewerModel:      "",
			Decision:           params.Decision,
			ApprovalPolicy:     ApprovalPolicyHostAttested,
			Assurance:          AssuranceHostAttested,
			CommandHash:        req.Command.Hash,
			RequestBinding:     rec.BindingDigest,
			SignatureVersion:   hostAttestedSignatureVer,
			Signature:          reviewDigest,
			SignatureTimestamp: now,
			Responses:          params.Responses,
			Comments:           params.Comments,
			CreatedAt:          now,
		}
		respJSON, err := json.Marshal(review.Responses)
		if err != nil {
			return fmt.Errorf("encoding review responses: %w", err)
		}
		_, err = tx.Exec(`
			INSERT INTO reviews (
				id, request_id, reviewer_session_id, reviewer_agent, reviewer_model,
				decision, signature, signature_timestamp, responses_json, comments, created_at,
				approval_policy, assurance, command_hash, request_binding, signature_version
			) VALUES (?, ?, ?, ?, '', ?, ?, ?, ?, ?, ?, 'host_attested', 'host_attested', ?, ?, ?)
		`,
			review.ID, review.RequestID, review.ReviewerSessionID, review.ReviewerAgent,
			string(review.Decision), review.Signature, now.Format(time.RFC3339Nano),
			nullString(string(respJSON)), nullString(review.Comments), now.Format(time.RFC3339Nano),
			review.CommandHash, review.RequestBinding, review.SignatureVersion,
		)
		if err != nil {
			if isUniqueConstraintError(err) {
				return ErrReviewExists
			}
			return fmt.Errorf("inserting host-attested review: %w", err)
		}
		reviewerChainJSON, err := json.Marshal([]PrincipalLink(params.Reviewer.Chain))
		if err != nil {
			return fmt.Errorf("encoding reviewer chain: %w", err)
		}
		_, err = tx.Exec(`
			INSERT INTO host_attested_reviews (
				review_id, request_id, mode, authority_id,
				reviewer_attestation_id, reviewer_leaf_principal_id,
				reviewer_chain_json, reviewer_chain_digest,
				reviewer_attestation_issued_at, reviewer_attestation_expires_at,
				decision, effect_digest, target_generation, policy_revision,
				binding_digest, review_digest, reviewed_at
			) VALUES (?, ?, 'host_attested', ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		`,
			review.ID, req.ID, rec.AuthorityID,
			params.Reviewer.AttestationID, params.Reviewer.LeafPrincipalID,
			string(reviewerChainJSON), params.Reviewer.ChainDigest,
			params.Reviewer.IssuedAt.UTC().Format(time.RFC3339Nano),
			params.Reviewer.ExpiresAt.UTC().Format(time.RFC3339Nano),
			string(params.Decision), rec.Effect.EffectDigest, rec.Effect.TargetGeneration,
			rec.Effect.PolicyRevision, rec.BindingDigest, reviewDigest, now.Format(time.RFC3339Nano),
		)
		if err != nil {
			return fmt.Errorf("inserting host-attested review evidence: %w", err)
		}

		// Re-verify complete review set and compute conflict-policy status.
		allReviews, err := verifyHostAttestedReviewsTx(tx, rec)
		if err != nil {
			return err
		}
		approvals, rejections := 0, 0
		var first Decision
		for i, item := range allReviews {
			if i == 0 {
				first = item.Review.Decision
			}
			if item.Review.Decision == DecisionApprove {
				approvals++
			} else {
				rejections++
			}
		}
		policy := ReviewPolicy{ConflictResolution: rec.ConflictResolution}
		nextStatus := policy.resolvedStatus(req.MinApprovals, approvals, rejections, first)
		if params.Decision == DecisionReject && req.Status != StatusApproved && nextStatus == StatusApproved {
			nextStatus = ""
		}
		statusChanged := false
		if nextStatus != "" && nextStatus != req.Status {
			var approvalExpPtr *string
			if nextStatus == StatusApproved {
				exp := now.Add(rec.ApprovalTTL)
				if rec.StrictExpiresAt.Before(exp) {
					exp = rec.StrictExpiresAt
				}
				if !now.Before(exp) {
					return ErrReviewExpired
				}
				formatted := exp.UTC().Format(time.RFC3339Nano)
				approvalExpPtr = &formatted
				if _, err := tx.Exec(`UPDATE host_attested_requests SET approval_strict_expires_at = ? WHERE request_id = ?`, formatted, req.ID); err != nil {
					return fmt.Errorf("updating host-attested approval expiry: %w", err)
				}
			} else if rec.ApprovalStrictExpiresAt != nil {
				// Preserve historical approval expiry on late veto/escalation.
				formatted := rec.ApprovalStrictExpiresAt.UTC().Format(time.RFC3339Nano)
				approvalExpPtr = &formatted
			}
			res, err := tx.Exec(`UPDATE requests SET status = ?, resolved_at = ?, approval_expires_at = ? WHERE id = ? AND status = ?`,
				string(nextStatus), now.Format(time.RFC3339Nano), approvalExpPtr, req.ID, string(req.Status))
			if err != nil {
				return fmt.Errorf("resolving host-attested request: %w", err)
			}
			changed, err := res.RowsAffected()
			if err != nil {
				return err
			}
			if changed != 1 {
				return ErrInvalidTransition
			}
			statusChanged = true
		}

		updatedRec, err := db.getHostAttestedRequestTx(tx, req.ID)
		if err != nil {
			return err
		}
		reviewRec := &HostAttestedReviewRecord{
			Review:           review,
			Mode:             ApprovalModeHostAttested,
			AuthorityID:      rec.AuthorityID,
			Reviewer:         params.Reviewer,
			EffectDigest:     rec.Effect.EffectDigest,
			TargetGeneration: rec.Effect.TargetGeneration,
			PolicyRevision:   rec.Effect.PolicyRevision,
			BindingDigest:    rec.BindingDigest,
			ReviewDigest:     reviewDigest,
			ReviewedAt:       now,
		}
		outcome = &HostAttestedReviewOutcome{
			Record:        updatedRec,
			Review:        reviewRec,
			Approvals:     approvals,
			Rejections:    rejections,
			StatusChanged: statusChanged,
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return outcome, nil
}

// verifyHostAttestedReviewsTx verifies EVERY review row on a host-attested
// request: zero unattested/same-host reviews may exist, every binding & review
// digest must verify, and every reviewer chain must be mutually independent of
// the proposer and of every other reviewer.
func verifyHostAttestedReviewsTx(tx *sql.Tx, rec *HostAttestedRequestRecord) ([]*HostAttestedReviewRecord, error) {
	var totalRawReviews int
	if err := tx.QueryRow(`SELECT COUNT(*) FROM reviews WHERE request_id = ?`, rec.Request.ID).Scan(&totalRawReviews); err != nil {
		return nil, fmt.Errorf("counting request reviews: %w", err)
	}
	list, err := dbListHostAttestedReviewsTx(tx, rec.Request.ID)
	if err != nil {
		return nil, err
	}
	if len(list) != totalRawReviews {
		return nil, fmt.Errorf("%w: unattested or advisory reviews present on host-attested request", ErrInvalidApprovalProof)
	}
	for i, item := range list {
		if item.Mode != ApprovalModeHostAttested ||
			item.Review.ApprovalPolicy != ApprovalPolicyHostAttested ||
			item.Review.Assurance != AssuranceHostAttested ||
			item.Review.SignatureVersion != hostAttestedSignatureVer {
			return nil, fmt.Errorf("%w: review %s is not host-attested evidence", ErrInvalidApprovalProof, item.Review.ID)
		}
		if !constantTimeEqual(item.AuthorityID, rec.AuthorityID) {
			return nil, fmt.Errorf("%w: review %s authority mismatch", ErrInvalidApprovalProof, item.Review.ID)
		}
		if err := item.Reviewer.Validate(); err != nil {
			return nil, fmt.Errorf("%w: review %s: %w", ErrInvalidApprovalProof, item.Review.ID, err)
		}
		if !constantTimeEqual(item.BindingDigest, rec.BindingDigest) ||
			!constantTimeEqual(item.Review.RequestBinding, rec.BindingDigest) ||
			!constantTimeEqual(item.Review.CommandHash, rec.Request.Command.Hash) ||
			!constantTimeEqual(item.EffectDigest, rec.Effect.EffectDigest) ||
			item.TargetGeneration != rec.Effect.TargetGeneration ||
			item.PolicyRevision != rec.Effect.PolicyRevision {
			return nil, fmt.Errorf("%w: review %s binding mismatch", ErrInvalidApprovalProof, item.Review.ID)
		}
		expectedDigest := computeHostReviewDigest(
			item.Review.ID, rec.Request.ID, item.AuthorityID, item.Reviewer.AttestationID, item.Reviewer.ChainDigest,
			item.Review.Decision, item.EffectDigest, item.TargetGeneration, item.PolicyRevision,
			item.BindingDigest, item.ReviewedAt,
		)
		if !constantTimeEqual(item.ReviewDigest, expectedDigest) || !constantTimeEqual(item.Review.Signature, expectedDigest) {
			return nil, fmt.Errorf("%w: review %s digest mismatch", ErrInvalidApprovalProof, item.Review.ID)
		}
		if independent, shared := PrincipalsIndependent(rec.Proposer.Chain, item.Reviewer.Chain); !independent {
			return nil, fmt.Errorf("%w: %w: review %s shares controlling authority %q with proposer", ErrInvalidApprovalProof, ErrSelfReview, item.Review.ID, shared)
		}
		for j := 0; j < i; j++ {
			if independent, shared := PrincipalsIndependent(list[j].Reviewer.Chain, item.Reviewer.Chain); !independent {
				return nil, fmt.Errorf("%w: %w: reviews %s and %s share controlling authority %q",
					ErrInvalidApprovalProof, ErrNonIndependentReviewer, list[j].Review.ID, item.Review.ID, shared)
			}
		}
	}
	return list, nil
}

func dbListHostAttestedReviewsTx(tx *sql.Tx, requestID string) ([]*HostAttestedReviewRecord, error) {
	var helper DB
	return helper.listHostAttestedReviewsTx(tx, requestID)
}

// ClaimHostAttestedDecision atomically verifies and consumes a single-use
// host-attested approval decision for the enforcing authority.
//
// If live effect digest, resolved target generation, or policy revision has
// drifted from the approved binding, the prior approval is durably invalidated
// and a new review is required with zero effect permitted.
//
// Once consumed, ANY subsequent call to ClaimHostAttestedDecision (even with the
// same dispatch ID) fails closed with ErrApprovalAlreadyConsumed — zero replay of
// consumed permission. After a lost acknowledgement, callers must use
// RecoverHostAttestedDecision or idempotent RecordHostAttestedOutcome instead.
func (db *DB) ClaimHostAttestedDecision(params ClaimHostAttestedDecisionParams) (*HostApprovalDecision, error) {
	now := params.Now
	if now.IsZero() {
		now = time.Now().UTC()
	} else {
		now = now.UTC()
	}
	if params.RequestID == "" {
		return nil, errors.New("request_id is required")
	}
	if err := validateCanonicalToken("dispatch_id", params.DispatchID); err != nil {
		return nil, err
	}
	if err := params.Enforcer.Validate(); err != nil {
		return nil, err
	}
	if now.Before(params.Enforcer.IssuedAt) {
		return nil, fmt.Errorf("%w: enforcer attestation is not yet valid", ErrHostAttestationInvalid)
	}
	if !now.Before(params.Enforcer.ExpiresAt) {
		return nil, fmt.Errorf("%w: enforcer attestation expired", ErrHostAttestationExpired)
	}
	liveEffect, err := params.LiveEffect.Canonical()
	if err != nil {
		return nil, fmt.Errorf("invalid live effect snapshot: %w", err)
	}
	if params.CommandHash != "" && !isCanonicalSHA256Hex(params.CommandHash) {
		return nil, errors.New("command_hash must be a lowercase 64-hex SHA-256 digest")
	}
	conflictOverride := ""
	if params.CurrentConflictResolution != "" {
		conflictOverride, err = validateHostConflictResolution(params.CurrentConflictResolution)
		if err != nil {
			return nil, err
		}
	}

	var decision *HostApprovalDecision
	var invalidatedErr error
	err = db.Transaction(func(tx *sql.Tx) error {
		rec, err := db.getHostAttestedRequestTx(tx, params.RequestID)
		if err != nil {
			return err
		}
		req := rec.Request
		if params.Enforcer.AuthorityID != rec.AuthorityID {
			return fmt.Errorf("%w: enforcer authority %q does not match request authority %q",
				ErrHostAttestationInvalid, params.Enforcer.AuthorityID, rec.AuthorityID)
		}

		// Never replay a consumed approval, even for the same dispatch_id.
		var existingDecisions int
		if err := tx.QueryRow(`SELECT COUNT(*) FROM host_attested_decisions WHERE request_id = ?`, req.ID).Scan(&existingDecisions); err != nil {
			return fmt.Errorf("checking existing decision: %w", err)
		}
		if existingDecisions > 0 || req.Status == StatusExecuting || req.Status == StatusExecuted ||
			req.Status == StatusExecutionFailed || req.Status == StatusTimedOut {
			return ErrApprovalAlreadyConsumed
		}
		if rec.InvalidatedAt != nil {
			return fmt.Errorf("%w: %s", ErrApprovalInvalidated, rec.InvalidationReason)
		}
		if req.Status != StatusApproved {
			return fmt.Errorf("%w: request status is %s", ErrInvalidTransition, req.Status)
		}
		if req.MinApprovals < 1 {
			return fmt.Errorf("%w: host-attested request requires quorum >= 1", ErrInvalidApprovalProof)
		}
		if rec.ApprovalStrictExpiresAt == nil {
			return fmt.Errorf("%w: missing approval expiry", ErrInvalidApprovalProof)
		}

		// Strict expiry: now < min(strict_expires_at, approval_strict_expires_at, enforcer.expires_at).
		effectiveExpiry := rec.StrictExpiresAt
		if rec.ApprovalStrictExpiresAt.Before(effectiveExpiry) {
			effectiveExpiry = *rec.ApprovalStrictExpiresAt
		}
		if params.Enforcer.ExpiresAt.Before(effectiveExpiry) {
			effectiveExpiry = params.Enforcer.ExpiresAt
		}
		if !now.Before(effectiveExpiry) {
			return ErrApprovalExpired
		}

		// Check command hash, policy revision, target generation, and effect digest.
		// Any live drift permanently invalidates the prior approval so a new review
		// is required and zero effects occur on the replacement/drifted object.
		if params.CommandHash != "" && params.CommandHash != req.Command.Hash {
			invalidatedErr = fmt.Errorf("%w: %w: command hash changed before dispatch", ErrApprovalInvalidated, ErrEffectDigestMismatch)
			return persistInvalidationTx(tx, req.ID, now, "command hash changed before dispatch")
		}
		if liveEffect.PolicyRevision != rec.Effect.PolicyRevision {
			reason := fmt.Sprintf("policy revision changed from %q to %q", rec.Effect.PolicyRevision, liveEffect.PolicyRevision)
			invalidatedErr = fmt.Errorf("%w: %w: %s", ErrApprovalInvalidated, ErrPolicyRevisionMismatch, reason)
			return persistInvalidationTx(tx, req.ID, now, reason)
		}
		if liveEffect.TargetGeneration != rec.Effect.TargetGeneration ||
			!resolvedTargetsEqual(liveEffect.Targets, rec.Effect.Targets) {
			reason := fmt.Sprintf("resolved target generation changed from %q to %q", rec.Effect.TargetGeneration, liveEffect.TargetGeneration)
			invalidatedErr = fmt.Errorf("%w: %w: %s", ErrApprovalInvalidated, ErrTargetGenerationMismatch, reason)
			return persistInvalidationTx(tx, req.ID, now, reason)
		}
		if liveEffect.EffectDigest != rec.Effect.EffectDigest || liveEffect.ActionScope != rec.Effect.ActionScope {
			reason := fmt.Sprintf("canonical effect digest changed from %q to %q", rec.Effect.EffectDigest, liveEffect.EffectDigest)
			invalidatedErr = fmt.Errorf("%w: %w: %s", ErrApprovalInvalidated, ErrEffectDigestMismatch, reason)
			return persistInvalidationTx(tx, req.ID, now, reason)
		}

		// Re-verify all persisted host-attested reviews against immutable provenance.
		reviews, err := verifyHostAttestedReviewsTx(tx, rec)
		if err != nil {
			return err
		}
		conflictMode := rec.ConflictResolution
		if conflictOverride != "" {
			conflictMode = conflictOverride
		}
		approvals, rejections := 0, 0
		var first Decision
		approvers := make([]VerifiedPrincipal, 0, len(reviews))
		for i, item := range reviews {
			if i == 0 {
				first = item.Review.Decision
			}
			if item.Review.Decision == DecisionApprove {
				approvals++
				approvers = append(approvers, item.Reviewer)
			} else {
				rejections++
			}
		}
		if rejections > 0 && (conflictMode != "first_wins" || first != DecisionApprove) {
			return fmt.Errorf("%w: objection blocks approval under conflict policy %q", ErrInvalidApprovalProof, conflictMode)
		}
		if approvals < req.MinApprovals {
			return fmt.Errorf("%w: insufficient independent host-attested approvals: %d < %d required",
				ErrInvalidApprovalProof, approvals, req.MinApprovals)
		}

		var tokenBytes [32]byte
		if _, err := rand.Read(tokenBytes[:]); err != nil {
			return fmt.Errorf("generating single-use decision token: %w", err)
		}
		decisionID := "had-" + hex.EncodeToString(tokenBytes[:])
		enforcerSessionID, err := ensureHostAttestedSessionTx(tx, req.ProjectPath, params.Enforcer, now)
		if err != nil {
			return err
		}

		candidate := &HostApprovalDecision{
			DecisionID:         decisionID,
			RequestID:          req.ID,
			DispatchID:         params.DispatchID,
			Mode:               ApprovalModeHostAttested,
			ApprovalPolicy:     ApprovalPolicyHostAttested,
			Assurance:          AssuranceHostAttested,
			AuthorityID:        rec.AuthorityID,
			Permitted:          true,
			SingleUse:          true,
			PermitReplayable:   false,
			Recovered:          false,
			CommandHash:        req.Command.Hash,
			Effect:             rec.Effect,
			Enforcer:           params.Enforcer,
			ReviewerPrincipals: approvers,
			BindingDigest:      rec.BindingDigest,
			DecidedAt:          now,
			ExpiresAt:          effectiveExpiry,
			Status:             StatusExecuting,
		}
		candidate.DecisionDigest = computeHostDecisionDigest(candidate)

		enforcerChainJSON, err := json.Marshal([]PrincipalLink(params.Enforcer.Chain))
		if err != nil {
			return fmt.Errorf("encoding enforcer chain: %w", err)
		}
		targetsSlice := rec.Effect.Targets
		if targetsSlice == nil {
			targetsSlice = []ResolvedTarget{}
		}
		targetsJSON, err := json.Marshal(targetsSlice)
		if err != nil {
			return fmt.Errorf("encoding decision targets: %w", err)
		}
		reviewersJSON, err := json.Marshal(approvers)
		if err != nil {
			return fmt.Errorf("encoding reviewer provenance: %w", err)
		}

		res, err := tx.Exec(`
			UPDATE requests SET
				status = 'executing', resolved_at = NULL,
				execution_executed_at = ?, execution_executed_by_session_id = ?,
				execution_executed_by_agent = ?, execution_executed_by_model = '',
				execution_log_path = ?, execution_exit_code = NULL, execution_duration_ms = NULL,
				execution_approval_policy = 'host_attested', execution_assurance = 'host_attested',
				rollback_path = NULL, rollback_rolled_back_at = NULL
			WHERE id = ? AND status = 'approved' AND approval_policy = 'host_attested'
				AND command_hash = ?
		`, now.Format(time.RFC3339Nano), enforcerSessionID, params.Enforcer.LeafPrincipalID,
			decisionID, req.ID, req.Command.Hash)
		if err != nil {
			return fmt.Errorf("claiming host-attested request: %w", err)
		}
		changed, err := res.RowsAffected()
		if err != nil {
			return err
		}
		if changed != 1 {
			return ErrApprovalAlreadyConsumed
		}
		_, err = tx.Exec(`
			INSERT INTO host_attested_decisions (
				decision_id, request_id, dispatch_id, mode, approval_policy, assurance,
				authority_id, enforcer_attestation_id, enforcer_leaf_principal_id,
				enforcer_chain_json, enforcer_chain_digest,
				enforcer_attestation_issued_at, enforcer_attestation_expires_at,
				command_hash, effect_digest, target_generation, targets_json, policy_revision, action_scope,
				reviewer_provenance_json, binding_digest, decision_digest,
				decided_at, expires_at, status, resolved_at, exit_code, duration_ms, outcome_summary, error
			) VALUES (?, ?, ?, 'host_attested', 'host_attested', 'host_attested',
				?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, 'executing', NULL, NULL, NULL, '', '')
		`,
			candidate.DecisionID, candidate.RequestID, candidate.DispatchID,
			candidate.AuthorityID, params.Enforcer.AttestationID, params.Enforcer.LeafPrincipalID,
			string(enforcerChainJSON), params.Enforcer.ChainDigest,
			params.Enforcer.IssuedAt.UTC().Format(time.RFC3339Nano),
			params.Enforcer.ExpiresAt.UTC().Format(time.RFC3339Nano),
			candidate.CommandHash, candidate.Effect.EffectDigest, candidate.Effect.TargetGeneration,
			string(targetsJSON), candidate.Effect.PolicyRevision, candidate.Effect.ActionScope,
			string(reviewersJSON), candidate.BindingDigest, candidate.DecisionDigest,
			candidate.DecidedAt.Format(time.RFC3339Nano), candidate.ExpiresAt.Format(time.RFC3339Nano),
		)
		if err != nil {
			if isUniqueConstraintError(err) {
				return ErrApprovalAlreadyConsumed
			}
			return fmt.Errorf("recording host-attested decision: %w", err)
		}
		decision = candidate
		return nil
	})
	if err != nil {
		return nil, err
	}
	if invalidatedErr != nil {
		return nil, invalidatedErr
	}
	return decision, nil
}

func persistInvalidationTx(tx *sql.Tx, requestID string, now time.Time, reason string) error {
	_, err := tx.Exec(`
		UPDATE host_attested_requests
		SET invalidated_at = ?, invalidation_reason = ?
		WHERE request_id = ? AND invalidated_at IS NULL
	`, now.UTC().Format(time.RFC3339Nano), reason, requestID)
	if err != nil {
		return fmt.Errorf("recording host-attested approval invalidation: %w", err)
	}
	return nil
}

// RecoverHostAttestedDecision explicitly recovers a previously committed
// decision or terminal result after a lost acknowledgement. The caller must
// authenticate as the winning enforcer and supply the matching dispatch_id
// and/or decision_id. Returned records ALWAYS set Permitted=false and
// PermitReplayable=false — never replaying consumed permission.
func (db *DB) RecoverHostAttestedDecision(params RecoverHostAttestedDecisionParams) (*HostApprovalDecision, error) {
	now := params.Now
	if now.IsZero() {
		now = time.Now().UTC()
	} else {
		now = now.UTC()
	}
	if params.RequestID == "" {
		return nil, errors.New("request_id is required")
	}
	if params.DispatchID == "" && params.DecisionID == "" {
		return nil, errors.New("dispatch_id or decision_id is required for recovery")
	}
	if err := params.Enforcer.Validate(); err != nil {
		return nil, err
	}
	if now.Before(params.Enforcer.IssuedAt) {
		return nil, fmt.Errorf("%w: enforcer attestation is not yet valid", ErrHostAttestationInvalid)
	}
	if !now.Before(params.Enforcer.ExpiresAt) {
		return nil, fmt.Errorf("%w: enforcer attestation expired", ErrHostAttestationExpired)
	}

	var recovered *HostApprovalDecision
	err := db.Transaction(func(tx *sql.Tx) error {
		stored, err := readHostAttestedDecisionTx(tx, params.RequestID)
		if err != nil {
			return err
		}
		if !constantTimeEqual(stored.AuthorityID, params.Enforcer.AuthorityID) ||
			!constantTimeEqual(stored.Enforcer.ChainDigest, params.Enforcer.ChainDigest) {
			return ErrDecisionOwnershipMismatch
		}
		if params.DispatchID != "" && !constantTimeEqual(stored.DispatchID, params.DispatchID) {
			return ErrDecisionOwnershipMismatch
		}
		if params.DecisionID != "" && !constantTimeEqual(stored.DecisionID, params.DecisionID) {
			return ErrDecisionOwnershipMismatch
		}
		stored.Permitted = false
		stored.SingleUse = true
		stored.PermitReplayable = false
		stored.Recovered = true
		recovered = stored
		return nil
	})
	if err != nil {
		return nil, err
	}
	return recovered, nil
}

// RecordHostAttestedOutcome commits the terminal execution outcome for a
// consumed host-attested decision. Retrying the exact same authenticated report
// after a lost acknowledgement returns the original committed result with
// Recovered=true, Permitted=false, PermitReplayable=false, performing zero DB
// writes and emitting zero extra journal events. Conflicting retries fail closed.
func (db *DB) RecordHostAttestedOutcome(params RecordHostAttestedOutcomeParams) (*HostApprovalDecision, error) {
	now := params.Now
	if now.IsZero() {
		now = time.Now().UTC()
	} else {
		now = now.UTC()
	}
	if params.RequestID == "" || params.DecisionID == "" || params.DispatchID == "" {
		return nil, errors.New("request_id, decision_id, and dispatch_id are required")
	}
	if params.Status != StatusExecuted && params.Status != StatusExecutionFailed && params.Status != StatusTimedOut {
		return nil, fmt.Errorf("%w: invalid execution outcome status %q", ErrInvalidTransition, params.Status)
	}
	if params.Status == StatusExecuted && (params.ExitCode == nil || *params.ExitCode != 0 || params.Error != "") {
		return nil, errors.New("executed outcome requires exit_code zero and empty error")
	}
	if params.ExitCode != nil && *params.ExitCode < -1 {
		return nil, errors.New("exit_code must be >= -1")
	}
	if params.DurationMs != nil && *params.DurationMs < 0 {
		return nil, errors.New("duration_ms must not be negative")
	}
	if err := params.Enforcer.Validate(); err != nil {
		return nil, err
	}
	if now.Before(params.Enforcer.IssuedAt) {
		return nil, fmt.Errorf("%w: enforcer attestation is not yet valid", ErrHostAttestationInvalid)
	}
	if !now.Before(params.Enforcer.ExpiresAt) {
		return nil, fmt.Errorf("%w: enforcer attestation expired", ErrHostAttestationExpired)
	}

	var receipt *HostApprovalDecision
	err := db.Transaction(func(tx *sql.Tx) error {
		// BEGIN IMMEDIATE already holds the writer reservation. Reading before
		// updating lets exact idempotent retries succeed without touching any
		// terminal row or firing terminal immutability triggers.
		stored, err := readHostAttestedDecisionTx(tx, params.RequestID)
		if err != nil {
			return err
		}
		if !constantTimeEqual(stored.AuthorityID, params.Enforcer.AuthorityID) ||
			!constantTimeEqual(stored.Enforcer.ChainDigest, params.Enforcer.ChainDigest) ||
			!constantTimeEqual(stored.DecisionID, params.DecisionID) ||
			!constantTimeEqual(stored.DispatchID, params.DispatchID) {
			return ErrDecisionOwnershipMismatch
		}
		if stored.Status != StatusExecuting {
			if !matchesHostOutcome(stored, params) {
				return ErrOutcomeConflict
			}
			stored.Permitted = false
			stored.SingleUse = true
			stored.PermitReplayable = false
			stored.Recovered = true
			receipt = stored
			return nil
		}

		resolvedAtStr := now.Format(time.RFC3339Nano)
		res, err := tx.Exec(`
			UPDATE requests SET status = ?, resolved_at = ?,
				execution_exit_code = ?, execution_duration_ms = ?
			WHERE id = ? AND status = 'executing'
				AND approval_policy = 'host_attested' AND execution_log_path = ?
		`, string(params.Status), resolvedAtStr, params.ExitCode, params.DurationMs,
			params.RequestID, params.DecisionID)
		if err != nil {
			return fmt.Errorf("recording host-attested request outcome: %w", err)
		}
		changed, err := res.RowsAffected()
		if err != nil {
			return err
		}
		if changed != 1 {
			return fmt.Errorf("%w: decision is no longer in executing state", ErrInvalidTransition)
		}
		res, err = tx.Exec(`
			UPDATE host_attested_decisions
			SET status = ?, resolved_at = ?, exit_code = ?, duration_ms = ?,
				outcome_summary = ?, error = ?
			WHERE decision_id = ? AND status = 'executing'
		`, string(params.Status), resolvedAtStr, params.ExitCode, params.DurationMs,
			params.OutcomeSummary, params.Error, params.DecisionID)
		if err != nil {
			return fmt.Errorf("recording host-attested decision outcome: %w", err)
		}
		changed, err = res.RowsAffected()
		if err != nil {
			return err
		}
		if changed != 1 {
			return fmt.Errorf("%w: decision could not transition to terminal outcome", ErrInvalidTransition)
		}
		committed, err := readHostAttestedDecisionTx(tx, params.RequestID)
		if err != nil {
			return err
		}
		committed.Permitted = false
		committed.SingleUse = true
		committed.PermitReplayable = false
		committed.Recovered = false
		receipt = committed
		return nil
	})
	if err != nil {
		return nil, err
	}
	return receipt, nil
}

func matchesHostOutcome(stored *HostApprovalDecision, report RecordHostAttestedOutcomeParams) bool {
	return stored.Status == report.Status &&
		stored.ResolvedAt != nil &&
		sameCompletionValue(stored.ExitCode, report.ExitCode) &&
		sameCompletionValue(stored.DurationMs, report.DurationMs) &&
		stored.OutcomeSummary == report.OutcomeSummary &&
		stored.Error == report.Error
}

func readHostAttestedDecisionTx(tx *sql.Tx, requestID string) (*HostApprovalDecision, error) {
	d := &HostApprovalDecision{}
	var mode, policy, assurance, status string
	var enforcerChainJSON, enforcerIssued, enforcerExpires string
	var targetsJSON, reviewersJSON, decidedAt, expiresAt string
	var resolvedAt sql.NullString
	var exitCode, durationMs sql.NullInt64
	err := tx.QueryRow(`
		SELECT decision_id, request_id, dispatch_id, mode, approval_policy, assurance,
			authority_id, enforcer_attestation_id, enforcer_leaf_principal_id,
			enforcer_chain_json, enforcer_chain_digest,
			enforcer_attestation_issued_at, enforcer_attestation_expires_at,
			command_hash, effect_digest, target_generation, targets_json, policy_revision, action_scope,
			reviewer_provenance_json, binding_digest, decision_digest,
			decided_at, expires_at, status, resolved_at, exit_code, duration_ms, outcome_summary, error
		FROM host_attested_decisions WHERE request_id = ?
	`, requestID).Scan(
		&d.DecisionID, &d.RequestID, &d.DispatchID, &mode, &policy, &assurance,
		&d.AuthorityID, &d.Enforcer.AttestationID, &d.Enforcer.LeafPrincipalID,
		&enforcerChainJSON, &d.Enforcer.ChainDigest,
		&enforcerIssued, &enforcerExpires,
		&d.CommandHash, &d.Effect.EffectDigest, &d.Effect.TargetGeneration, &targetsJSON,
		&d.Effect.PolicyRevision, &d.Effect.ActionScope,
		&reviewersJSON, &d.BindingDigest, &d.DecisionDigest,
		&decidedAt, &expiresAt, &status, &resolvedAt, &exitCode, &durationMs,
		&d.OutcomeSummary, &d.Error,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrDecisionNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("reading host-attested decision: %w", err)
	}
	d.Mode = ApprovalMode(mode)
	d.ApprovalPolicy = ApprovalPolicy(policy)
	d.Assurance = ReviewAssurance(assurance)
	d.Status = RequestStatus(status)
	d.SingleUse = true
	d.PermitReplayable = false
	d.Enforcer.AuthorityID = d.AuthorityID
	if err := json.Unmarshal([]byte(enforcerChainJSON), &d.Enforcer.Chain); err != nil {
		return nil, fmt.Errorf("decoding enforcer chain: %w", err)
	}
	d.Enforcer.ControllingPrincipals = d.Enforcer.Chain.ControllingIDs()
	if d.Enforcer.IssuedAt, err = time.Parse(time.RFC3339Nano, enforcerIssued); err != nil {
		return nil, fmt.Errorf("parsing enforcer issued_at: %w", err)
	}
	if d.Enforcer.ExpiresAt, err = time.Parse(time.RFC3339Nano, enforcerExpires); err != nil {
		return nil, fmt.Errorf("parsing enforcer expires_at: %w", err)
	}
	var targets []ResolvedTarget
	if err := json.Unmarshal([]byte(targetsJSON), &targets); err != nil {
		return nil, fmt.Errorf("decoding decision targets: %w", err)
	}
	if len(targets) > 0 {
		d.Effect.Targets = targets
	}
	if err := json.Unmarshal([]byte(reviewersJSON), &d.ReviewerPrincipals); err != nil {
		return nil, fmt.Errorf("decoding reviewer provenance: %w", err)
	}
	if d.DecidedAt, err = time.Parse(time.RFC3339Nano, decidedAt); err != nil {
		return nil, fmt.Errorf("parsing decided_at: %w", err)
	}
	if d.ExpiresAt, err = time.Parse(time.RFC3339Nano, expiresAt); err != nil {
		return nil, fmt.Errorf("parsing decision expires_at: %w", err)
	}
	if resolvedAt.Valid && resolvedAt.String != "" {
		t, err := time.Parse(time.RFC3339Nano, resolvedAt.String)
		if err != nil {
			return nil, fmt.Errorf("parsing decision resolved_at: %w", err)
		}
		d.ResolvedAt = &t
	}
	if exitCode.Valid {
		v := int(exitCode.Int64)
		d.ExitCode = &v
	}
	if durationMs.Valid {
		v := durationMs.Int64
		d.DurationMs = &v
	}
	expectedDigest := computeHostDecisionDigest(d)
	if !constantTimeEqual(d.DecisionDigest, expectedDigest) {
		return nil, fmt.Errorf("%w: host-attested decision digest mismatch", ErrInvalidApprovalProof)
	}
	return d, nil
}
