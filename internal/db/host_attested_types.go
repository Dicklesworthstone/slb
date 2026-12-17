package db

import (
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"
)

// Host-attested approval contract errors.
var (
	// ErrHostAttestationRequired indicates an operation requires the opt-in
	// host-attested approval contract rather than an unattested local workflow.
	ErrHostAttestationRequired = errors.New("host-attested approval requires the opt-in host-attested contract")
	// ErrHostVerifierRequired indicates no host principal verifier was configured.
	ErrHostVerifierRequired = errors.New("host principal verifier is required")
	// ErrHostAttestationInvalid indicates a missing, malformed, or unverified host attestation.
	ErrHostAttestationInvalid = errors.New("invalid host principal attestation")
	// ErrHostAttestationExpired indicates a host principal attestation has reached or passed expiry.
	ErrHostAttestationExpired = errors.New("host principal attestation has expired")
	// ErrInvalidPrincipalChain indicates a malformed or empty authority provenance chain.
	ErrInvalidPrincipalChain = errors.New("invalid host-verified principal chain")
	// ErrNonIndependentReviewer indicates a reviewer shares controlling authority
	// provenance with another reviewer already counted for the request.
	ErrNonIndependentReviewer = errors.New("reviewer shares controlling authority provenance with an existing reviewer")
	// ErrModeDowngradeForbidden indicates an attempt to downgrade a host-attested
	// mandatory approval to advisory mode or mix incompatible approval modes.
	ErrModeDowngradeForbidden = errors.New("cannot downgrade host-attested mandatory approval to advisory mode")
	// ErrApprovalInvalidated indicates a prior host-attested approval was invalidated
	// by target drift, effect drift, or policy revision change and requires a new review.
	ErrApprovalInvalidated = errors.New("prior approval was invalidated and requires a new review")
	// ErrEffectDigestMismatch indicates the live canonical effect digest differs from
	// the approved effect digest.
	ErrEffectDigestMismatch = errors.New("canonical effect digest changed before dispatch; new review required")
	// ErrTargetGenerationMismatch indicates a resolved target's generation or digest
	// changed before dispatch even if the raw command text did not.
	ErrTargetGenerationMismatch = errors.New("resolved target generation changed before dispatch; new review required")
	// ErrPolicyRevisionMismatch indicates the enforcing host policy revision changed
	// before review or dispatch.
	ErrPolicyRevisionMismatch = errors.New("policy revision changed before dispatch; new review required")
	// ErrApprovalAlreadyConsumed indicates the single-use approval decision was already
	// consumed and cannot be replayed.
	ErrApprovalAlreadyConsumed = errors.New("single-use approval decision has already been consumed")
	// ErrDecisionNotFound indicates no committed host-attested decision exists for the request.
	ErrDecisionNotFound = errors.New("host-attested decision not found")
	// ErrDecisionOwnershipMismatch indicates the caller does not match the enforcer or
	// dispatch identity that owns the committed decision.
	ErrDecisionOwnershipMismatch = errors.New("caller does not own the committed host-attested decision")
	// ErrOutcomeConflict indicates an outcome retry differs from the committed terminal result.
	ErrOutcomeConflict = errors.New("reported execution outcome conflicts with the committed decision")
)

// PrincipalRole classifies a link in an immutable host-verified authority provenance chain.
type PrincipalRole string

const (
	// PrincipalRoleAuthority identifies a sovereign or root accountable principal
	// (such as a human operator or independent service principal).
	PrincipalRoleAuthority PrincipalRole = "authority"
	// PrincipalRoleDelegate identifies a delegated agent, worker, or intermediate
	// delegator that controls downstream identities.
	PrincipalRoleDelegate PrincipalRole = "delegate"
	// PrincipalRoleNeutralProvisioner identifies neutral host infrastructure
	// (such as a session daemon or sandbox launcher) that provisions sessions for
	// independent principals without controlling their approval decisions.
	PrincipalRoleNeutralProvisioner PrincipalRole = "neutral_provisioner"
)

// Valid reports whether r is a recognized principal provenance role.
func (r PrincipalRole) Valid() bool {
	switch r {
	case PrincipalRoleAuthority, PrincipalRoleDelegate, PrincipalRoleNeutralProvisioner:
		return true
	default:
		return false
	}
}

// IsControlling reports whether this link represents controlling authority provenance
// that participates in self-review and reviewer-independence checks.
func (r PrincipalRole) IsControlling() bool {
	return r == PrincipalRoleAuthority || r == PrincipalRoleDelegate
}

// PrincipalLink is one immutable link in a host-verified authority provenance chain.
type PrincipalLink struct {
	ID   string        `json:"id"`
	Role PrincipalRole `json:"role"`
	Kind string        `json:"kind,omitempty"`
}

// PrincipalChain is an ordered host-verified provenance chain from provisioning /
// root authority down to the acting leaf principal.
type PrincipalChain []PrincipalLink

// Clone returns a deep copy of the chain.
func (c PrincipalChain) Clone() PrincipalChain {
	if c == nil {
		return nil
	}
	out := make(PrincipalChain, len(c))
	copy(out, c)
	return out
}

// Validate enforces structural invariants on an authority provenance chain:
// non-empty, valid canonical IDs and roles, no duplicate IDs, at least one
// controlling authority/delegate link, and a controlling (non-neutral) leaf actor.
func (c PrincipalChain) Validate() error {
	if len(c) == 0 {
		return fmt.Errorf("%w: chain must not be empty", ErrInvalidPrincipalChain)
	}
	seen := make(map[string]struct{}, len(c))
	controlling := 0
	for i, link := range c {
		if err := validateCanonicalToken("principal id", link.ID); err != nil {
			return fmt.Errorf("%w: link %d: %w", ErrInvalidPrincipalChain, i, err)
		}
		if !link.Role.Valid() {
			return fmt.Errorf("%w: link %d has unknown role %q", ErrInvalidPrincipalChain, i, link.Role)
		}
		if link.Kind != "" {
			if err := validateCanonicalToken("principal kind", link.Kind); err != nil {
				return fmt.Errorf("%w: link %d: %w", ErrInvalidPrincipalChain, i, err)
			}
		}
		if _, dup := seen[link.ID]; dup {
			return fmt.Errorf("%w: duplicate principal id %q", ErrInvalidPrincipalChain, link.ID)
		}
		seen[link.ID] = struct{}{}
		if link.Role.IsControlling() {
			controlling++
		}
	}
	if controlling == 0 {
		return fmt.Errorf("%w: chain must include at least one controlling authority or delegate", ErrInvalidPrincipalChain)
	}
	if !c[len(c)-1].Role.IsControlling() {
		return fmt.Errorf("%w: leaf principal cannot be a neutral provisioner", ErrInvalidPrincipalChain)
	}
	return nil
}

// ControllingIDs returns the ordered controlling principal IDs in the chain,
// excluding neutral session provisioners.
func (c PrincipalChain) ControllingIDs() []string {
	ids := make([]string, 0, len(c))
	for _, link := range c {
		if link.Role.IsControlling() {
			ids = append(ids, link.ID)
		}
	}
	return ids
}

// NeutralProvisionerIDs returns the ordered neutral provisioner IDs in the chain.
func (c PrincipalChain) NeutralProvisionerIDs() []string {
	ids := make([]string, 0, len(c))
	for _, link := range c {
		if link.Role == PrincipalRoleNeutralProvisioner {
			ids = append(ids, link.ID)
		}
	}
	return ids
}

// LeafPrincipalID returns the acting leaf principal ID, or "" if empty.
func (c PrincipalChain) LeafPrincipalID() string {
	if len(c) == 0 {
		return ""
	}
	return c[len(c)-1].ID
}

// Digest computes the canonical domain-separated SHA-256 hex digest of the chain.
func (c PrincipalChain) Digest() (string, error) {
	if err := c.Validate(); err != nil {
		return "", err
	}
	data, err := json.Marshal([]any{"slb-principal-chain-v1", []PrincipalLink(c)})
	if err != nil {
		return "", fmt.Errorf("encoding principal chain: %w", err)
	}
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:]), nil
}

// PrincipalsIndependent reports whether two validated provenance chains represent
// independent controlling authorities.
//
// Neutral session provisioners shared by both chains do NOT exclude independent
// principals. Any shared controlling authority or delegate (including a restarted
// proposer sharing a root authority, two leaf identities sharing a controlling
// delegate, or an ID claimed as neutral in one chain while controlling in the
// other) returns (false, collidingID).
func PrincipalsIndependent(a, b PrincipalChain) (bool, string) {
	ctrlA := make(map[string]struct{}, len(a))
	neutA := make(map[string]struct{}, len(a))
	for _, link := range a {
		if link.Role.IsControlling() {
			ctrlA[link.ID] = struct{}{}
		} else if link.Role == PrincipalRoleNeutralProvisioner {
			neutA[link.ID] = struct{}{}
		}
	}
	for _, link := range b {
		if link.Role.IsControlling() {
			if _, overlap := ctrlA[link.ID]; overlap {
				return false, link.ID
			}
			// A principal cannot be controlling for one party and neutral for another.
			if _, roleMismatch := neutA[link.ID]; roleMismatch {
				return false, link.ID
			}
		} else if link.Role == PrincipalRoleNeutralProvisioner {
			if _, roleMismatch := ctrlA[link.ID]; roleMismatch {
				return false, link.ID
			}
		}
	}
	return true, ""
}

// HostPrincipalAttestation is an enforcing-host signed statement binding a
// principal's immutable authority provenance chain for a bounded window.
type HostPrincipalAttestation struct {
	AuthorityID   string         `json:"authority_id"`
	AttestationID string         `json:"attestation_id"`
	Chain         PrincipalChain `json:"chain"`
	IssuedAt      time.Time      `json:"issued_at"`
	ExpiresAt     time.Time      `json:"expires_at"`
	Signature     string         `json:"signature"`
}

// VerifiedPrincipal is the immutable host-verified principal provenance produced
// by a HostPrincipalVerifier after cryptographic and temporal verification.
type VerifiedPrincipal struct {
	AuthorityID           string         `json:"authority_id"`
	AttestationID         string         `json:"attestation_id"`
	Chain                 PrincipalChain `json:"chain"`
	ChainDigest           string         `json:"chain_digest"`
	LeafPrincipalID       string         `json:"leaf_principal_id"`
	ControllingPrincipals []string       `json:"controlling_principals"`
	IssuedAt              time.Time      `json:"issued_at"`
	ExpiresAt             time.Time      `json:"expires_at"`
}

// Validate checks internal consistency of a verified principal record.
func (vp VerifiedPrincipal) Validate() error {
	if err := validateCanonicalToken("authority_id", vp.AuthorityID); err != nil {
		return fmt.Errorf("%w: %w", ErrHostAttestationInvalid, err)
	}
	if err := validateCanonicalToken("attestation_id", vp.AttestationID); err != nil {
		return fmt.Errorf("%w: %w", ErrHostAttestationInvalid, err)
	}
	digest, err := vp.Chain.Digest()
	if err != nil {
		return err
	}
	if !constantTimeEqual(vp.ChainDigest, digest) {
		return fmt.Errorf("%w: principal chain digest mismatch", ErrHostAttestationInvalid)
	}
	if vp.LeafPrincipalID != vp.Chain.LeafPrincipalID() {
		return fmt.Errorf("%w: leaf principal mismatch", ErrHostAttestationInvalid)
	}
	if vp.IssuedAt.IsZero() || vp.ExpiresAt.IsZero() || !vp.IssuedAt.Before(vp.ExpiresAt) {
		return fmt.Errorf("%w: attestation validity window is invalid", ErrHostAttestationInvalid)
	}
	return nil
}

// HostPrincipalVerifier verifies host-issued principal attestations against the
// enforcing host's trust anchor.
type HostPrincipalVerifier interface {
	VerifyPrincipal(ctx context.Context, attestation HostPrincipalAttestation, now time.Time) (*VerifiedPrincipal, error)
}

func hostAttestationSigningBytes(att HostPrincipalAttestation) ([]byte, error) {
	return json.Marshal([]any{
		"slb-host-principal-attestation-v1",
		att.AuthorityID,
		att.AttestationID,
		[]PrincipalLink(att.Chain),
		att.IssuedAt.UTC().Format(time.RFC3339Nano),
		att.ExpiresAt.UTC().Format(time.RFC3339Nano),
	})
}

// Ed25519HostAttestor signs HostPrincipalAttestations with an enforcing host's
// Ed25519 private key.
type Ed25519HostAttestor struct {
	authorityID string
	privateKey  ed25519.PrivateKey
}

// NewEd25519HostAttestor constructs a host principal attestor for authorityID.
func NewEd25519HostAttestor(authorityID string, privateKey ed25519.PrivateKey) (*Ed25519HostAttestor, error) {
	if err := validateCanonicalToken("authority_id", authorityID); err != nil {
		return nil, err
	}
	if len(privateKey) != ed25519.PrivateKeySize {
		return nil, errors.New("ed25519 private key must be 64 bytes")
	}
	keyCopy := make(ed25519.PrivateKey, len(privateKey))
	copy(keyCopy, privateKey)
	return &Ed25519HostAttestor{authorityID: authorityID, privateKey: keyCopy}, nil
}

// AuthorityID returns the attestor's authority identifier.
func (a *Ed25519HostAttestor) AuthorityID() string {
	return a.authorityID
}

// PublicKey returns a copy of the corresponding Ed25519 public key.
func (a *Ed25519HostAttestor) PublicKey() ed25519.PublicKey {
	pub := a.privateKey.Public().(ed25519.PublicKey)
	out := make(ed25519.PublicKey, len(pub))
	copy(out, pub)
	return out
}

// Attest signs an immutable principal provenance chain for [issuedAt, expiresAt).
func (a *Ed25519HostAttestor) Attest(attestationID string, chain PrincipalChain, issuedAt, expiresAt time.Time) (HostPrincipalAttestation, error) {
	if err := validateCanonicalToken("attestation_id", attestationID); err != nil {
		return HostPrincipalAttestation{}, err
	}
	if err := chain.Validate(); err != nil {
		return HostPrincipalAttestation{}, err
	}
	if issuedAt.IsZero() || expiresAt.IsZero() || !issuedAt.Before(expiresAt) {
		return HostPrincipalAttestation{}, fmt.Errorf("%w: issued_at must precede expires_at", ErrHostAttestationInvalid)
	}
	att := HostPrincipalAttestation{
		AuthorityID:   a.authorityID,
		AttestationID: attestationID,
		Chain:         chain.Clone(),
		IssuedAt:      issuedAt.UTC(),
		ExpiresAt:     expiresAt.UTC(),
	}
	payload, err := hostAttestationSigningBytes(att)
	if err != nil {
		return HostPrincipalAttestation{}, fmt.Errorf("encoding attestation payload: %w", err)
	}
	sig := ed25519.Sign(a.privateKey, payload)
	att.Signature = hex.EncodeToString(sig)
	return att, nil
}

// Ed25519HostVerifier verifies Ed25519-signed host principal attestations against
// a pinned authority ID and public key, optionally constraining which principal
// IDs may carry the neutral_provisioner role.
type Ed25519HostVerifier struct {
	authorityID                string
	publicKey                  ed25519.PublicKey
	allowedNeutralProvisioners map[string]struct{}
	restrictNeutral            bool
}

// NewEd25519HostVerifier creates a verifier pinned to authorityID and publicKey.
// If allowedNeutralProvisioners is non-empty, only those IDs may carry
// PrincipalRoleNeutralProvisioner; any other neutral link fails closed.
func NewEd25519HostVerifier(authorityID string, publicKey ed25519.PublicKey, allowedNeutralProvisioners ...string) (*Ed25519HostVerifier, error) {
	if err := validateCanonicalToken("authority_id", authorityID); err != nil {
		return nil, err
	}
	if len(publicKey) != ed25519.PublicKeySize {
		return nil, errors.New("ed25519 public key must be 32 bytes")
	}
	pubCopy := make(ed25519.PublicKey, len(publicKey))
	copy(pubCopy, publicKey)
	var allowed map[string]struct{}
	if len(allowedNeutralProvisioners) > 0 {
		allowed = make(map[string]struct{}, len(allowedNeutralProvisioners))
		for _, id := range allowedNeutralProvisioners {
			if err := validateCanonicalToken("neutral provisioner id", id); err != nil {
				return nil, err
			}
			allowed[id] = struct{}{}
		}
	}
	return &Ed25519HostVerifier{
		authorityID:                authorityID,
		publicKey:                  pubCopy,
		allowedNeutralProvisioners: allowed,
		restrictNeutral:            len(allowed) > 0,
	}, nil
}

// VerifyPrincipal verifies the attestation signature, pinned authority, strict
// temporal validity (issued_at <= now < expires_at), and chain invariants.
func (v *Ed25519HostVerifier) VerifyPrincipal(ctx context.Context, att HostPrincipalAttestation, now time.Time) (*VerifiedPrincipal, error) {
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
	}
	if err := validateCanonicalToken("authority_id", att.AuthorityID); err != nil {
		return nil, fmt.Errorf("%w: %w", ErrHostAttestationInvalid, err)
	}
	if !constantTimeEqual(att.AuthorityID, v.authorityID) {
		return nil, fmt.Errorf("%w: unexpected authority %q", ErrHostAttestationInvalid, att.AuthorityID)
	}
	if err := validateCanonicalToken("attestation_id", att.AttestationID); err != nil {
		return nil, fmt.Errorf("%w: %w", ErrHostAttestationInvalid, err)
	}
	if err := att.Chain.Validate(); err != nil {
		return nil, err
	}
	if v.restrictNeutral {
		for _, id := range att.Chain.NeutralProvisionerIDs() {
			if _, ok := v.allowedNeutralProvisioners[id]; !ok {
				return nil, fmt.Errorf("%w: untrusted neutral provisioner %q", ErrInvalidPrincipalChain, id)
			}
		}
	}
	if att.IssuedAt.IsZero() || att.ExpiresAt.IsZero() || !att.IssuedAt.Before(att.ExpiresAt) {
		return nil, fmt.Errorf("%w: invalid attestation timestamps", ErrHostAttestationInvalid)
	}
	sig, err := hex.DecodeString(att.Signature)
	if err != nil || len(sig) != ed25519.SignatureSize {
		return nil, fmt.Errorf("%w: malformed signature", ErrHostAttestationInvalid)
	}
	payload, err := hostAttestationSigningBytes(att)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrHostAttestationInvalid, err)
	}
	if !ed25519.Verify(v.publicKey, payload, sig) {
		return nil, fmt.Errorf("%w: signature verification failed", ErrHostAttestationInvalid)
	}
	nowUTC := now.UTC()
	if nowUTC.Before(att.IssuedAt.UTC()) {
		return nil, fmt.Errorf("%w: attestation is not yet valid", ErrHostAttestationInvalid)
	}
	// Strict expiry: now < expires_at.
	if !nowUTC.Before(att.ExpiresAt.UTC()) {
		return nil, fmt.Errorf("%w: attestation expired at %s", ErrHostAttestationExpired, att.ExpiresAt.UTC().Format(time.RFC3339Nano))
	}
	digest, err := att.Chain.Digest()
	if err != nil {
		return nil, err
	}
	return &VerifiedPrincipal{
		AuthorityID:           att.AuthorityID,
		AttestationID:         att.AttestationID,
		Chain:                 att.Chain.Clone(),
		ChainDigest:           digest,
		LeafPrincipalID:       att.Chain.LeafPrincipalID(),
		ControllingPrincipals: att.Chain.ControllingIDs(),
		IssuedAt:              att.IssuedAt.UTC(),
		ExpiresAt:             att.ExpiresAt.UTC(),
	}, nil
}

// ResolvedTarget identifies one host-resolved target object at a specific generation
// (and optional content/state digest). Replacing or mutating the object changes its
// generation or digest even when command text is unchanged.
type ResolvedTarget struct {
	TargetID   string `json:"target_id"`
	Generation string `json:"generation"`
	Digest     string `json:"digest,omitempty"`
}

// HostEffectBinding binds a host-attested approval to a resolved operation effect,
// resolved target generation(s), and enforcing-host policy revision.
type HostEffectBinding struct {
	EffectDigest     string           `json:"effect_digest"`
	TargetGeneration string           `json:"target_generation"`
	Targets          []ResolvedTarget `json:"targets,omitempty"`
	PolicyRevision   string           `json:"policy_revision"`
	ActionScope      string           `json:"action_scope,omitempty"`
}

// Canonical returns a validated, canonically ordered copy of the effect binding.
func (b HostEffectBinding) Canonical() (HostEffectBinding, error) {
	if !isCanonicalSHA256Hex(b.EffectDigest) {
		return HostEffectBinding{}, errors.New("effect_digest must be a lowercase 64-hex SHA-256 digest")
	}
	if err := validateCanonicalToken("target_generation", b.TargetGeneration); err != nil {
		return HostEffectBinding{}, err
	}
	if err := validateCanonicalToken("policy_revision", b.PolicyRevision); err != nil {
		return HostEffectBinding{}, err
	}
	if b.ActionScope != "" {
		if err := validateCanonicalToken("action_scope", b.ActionScope); err != nil {
			return HostEffectBinding{}, err
		}
	}
	out := HostEffectBinding{
		EffectDigest:     b.EffectDigest,
		TargetGeneration: b.TargetGeneration,
		PolicyRevision:   b.PolicyRevision,
		ActionScope:      b.ActionScope,
	}
	if len(b.Targets) > 0 {
		canonicalTargets, err := canonicalizeResolvedTargets(b.Targets)
		if err != nil {
			return HostEffectBinding{}, err
		}
		out.Targets = canonicalTargets
	}
	return out, nil
}

func canonicalizeResolvedTargets(targets []ResolvedTarget) ([]ResolvedTarget, error) {
	out := make([]ResolvedTarget, len(targets))
	seen := make(map[string]struct{}, len(targets))
	for i, target := range targets {
		if err := validateCanonicalToken("target_id", target.TargetID); err != nil {
			return nil, fmt.Errorf("target %d: %w", i, err)
		}
		if err := validateCanonicalToken("target generation", target.Generation); err != nil {
			return nil, fmt.Errorf("target %d: %w", i, err)
		}
		if target.Digest != "" && !isCanonicalSHA256Hex(target.Digest) {
			return nil, fmt.Errorf("target %d: digest must be a lowercase 64-hex SHA-256 digest", i)
		}
		if _, dup := seen[target.TargetID]; dup {
			return nil, fmt.Errorf("duplicate resolved target_id %q", target.TargetID)
		}
		seen[target.TargetID] = struct{}{}
		out[i] = target
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].TargetID != out[j].TargetID {
			return out[i].TargetID < out[j].TargetID
		}
		if out[i].Generation != out[j].Generation {
			return out[i].Generation < out[j].Generation
		}
		return out[i].Digest < out[j].Digest
	})
	return out, nil
}

func resolvedTargetsEqual(a, b []ResolvedTarget) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// CanonicalEffect describes the host-resolved effect inputs hashed into EffectDigest.
type CanonicalEffect struct {
	ActionScope string            `json:"action_scope"`
	CommandHash string            `json:"command_hash"`
	Targets     []ResolvedTarget  `json:"targets,omitempty"`
	Parameters  map[string]string `json:"parameters,omitempty"`
}

// ComputeCanonicalEffectDigest computes a deterministic lowercase SHA-256 digest
// over the resolved operation effect (action scope, command hash, canonically sorted
// resolved targets with generations/digests, and canonically sorted parameters).
func ComputeCanonicalEffectDigest(effect CanonicalEffect) (string, error) {
	if err := validateCanonicalToken("action_scope", effect.ActionScope); err != nil {
		return "", err
	}
	if !isCanonicalSHA256Hex(effect.CommandHash) {
		return "", errors.New("command_hash must be a lowercase 64-hex SHA-256 digest")
	}
	targets, err := canonicalizeResolvedTargets(effect.Targets)
	if err != nil {
		return "", err
	}
	type kv struct {
		K string `json:"k"`
		V string `json:"v"`
	}
	params := make([]kv, 0, len(effect.Parameters))
	for k, v := range effect.Parameters {
		if err := validateCanonicalToken("effect parameter key", k); err != nil {
			return "", err
		}
		if strings.ContainsRune(v, '\x00') {
			return "", errors.New("effect parameter value must not contain NUL bytes")
		}
		params = append(params, kv{K: k, V: v})
	}
	sort.Slice(params, func(i, j int) bool { return params[i].K < params[j].K })
	data, err := json.Marshal([]any{
		"slb-canonical-effect-v1",
		effect.ActionScope,
		effect.CommandHash,
		targets,
		params,
	})
	if err != nil {
		return "", fmt.Errorf("encoding canonical effect: %w", err)
	}
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:]), nil
}

// ComputeTargetGeneration computes a canonical generation digest over one or more
// resolved target snapshots.
func ComputeTargetGeneration(targets []ResolvedTarget) (string, error) {
	if len(targets) == 0 {
		return "", errors.New("at least one resolved target is required")
	}
	canonical, err := canonicalizeResolvedTargets(targets)
	if err != nil {
		return "", err
	}
	data, err := json.Marshal([]any{"slb-target-generation-v1", canonical})
	if err != nil {
		return "", fmt.Errorf("encoding target generation: %w", err)
	}
	sum := sha256.Sum256(data)
	return "gen:" + hex.EncodeToString(sum[:]), nil
}

// HostRequestBindingDigest computes the immutable SHA-256 digest binding a
// host-attested request's identity, command, effect, target generation, policy
// revision, quorum, conflict policy, and strict deadline.
func HostRequestBindingDigest(
	requestID, projectPath, commandHash, authorityID, proposerChainDigest string,
	effect HostEffectBinding,
	riskTier RiskTier,
	minApprovals int,
	conflictResolution string,
	strictExpiresAt time.Time,
) string {
	data, _ := json.Marshal([]any{
		"slb-host-attested-request-v1",
		requestID,
		projectPath,
		commandHash,
		ApprovalModeHostAttested,
		ApprovalPolicyHostAttested,
		authorityID,
		proposerChainDigest,
		effect.EffectDigest,
		effect.TargetGeneration,
		effect.Targets,
		effect.PolicyRevision,
		effect.ActionScope,
		riskTier,
		minApprovals,
		conflictResolution,
		strictExpiresAt.UTC().Format(time.RFC3339Nano),
	})
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func computeHostReviewDigest(
	reviewID, requestID, authorityID, reviewerAttestationID, reviewerChainDigest string,
	decision Decision,
	effectDigest, targetGeneration, policyRevision, bindingDigest string,
	reviewedAt time.Time,
) string {
	data, _ := json.Marshal([]any{
		"slb-host-attested-review-v1",
		reviewID,
		requestID,
		ApprovalModeHostAttested,
		ApprovalPolicyHostAttested,
		AssuranceHostAttested,
		authorityID,
		reviewerAttestationID,
		reviewerChainDigest,
		decision,
		effectDigest,
		targetGeneration,
		policyRevision,
		bindingDigest,
		reviewedAt.UTC().Format(time.RFC3339Nano),
	})
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func computeHostDecisionDigest(d *HostApprovalDecision) string {
	reviewerDigests := make([]string, 0, len(d.ReviewerPrincipals))
	for _, r := range d.ReviewerPrincipals {
		reviewerDigests = append(reviewerDigests, r.ChainDigest+":"+r.AttestationID)
	}
	data, _ := json.Marshal([]any{
		"slb-host-attested-decision-v1",
		d.DecisionID,
		d.RequestID,
		d.DispatchID,
		d.Mode,
		d.ApprovalPolicy,
		d.Assurance,
		d.AuthorityID,
		d.Enforcer.AttestationID,
		d.Enforcer.ChainDigest,
		d.CommandHash,
		d.Effect.EffectDigest,
		d.Effect.TargetGeneration,
		d.Effect.Targets,
		d.Effect.PolicyRevision,
		d.Effect.ActionScope,
		reviewerDigests,
		d.BindingDigest,
		d.DecidedAt.UTC().Format(time.RFC3339Nano),
		d.ExpiresAt.UTC().Format(time.RFC3339Nano),
	})
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func validateCanonicalToken(label, value string) error {
	if value == "" {
		return fmt.Errorf("%s is required", label)
	}
	if strings.TrimSpace(value) != value {
		return fmt.Errorf("%s must not have leading or trailing whitespace", label)
	}
	for _, r := range value {
		if r < 0x20 || r == 0x7f {
			return fmt.Errorf("%s must not contain control characters", label)
		}
	}
	return nil
}

func isCanonicalSHA256Hex(value string) bool {
	if len(value) != sha256.Size*2 {
		return false
	}
	if strings.ToLower(value) != value {
		return false
	}
	_, err := hex.DecodeString(value)
	return err == nil
}

// IsHostAttestedSessionID reports whether id belongs to the reserved ended
// provenance session namespace used by host-attested requests and reviews.
func IsHostAttestedSessionID(id string) bool {
	return strings.HasPrefix(id, "hap-")
}

func constantTimeEqual(a, b string) bool {
	return subtle.ConstantTimeCompare([]byte(a), []byte(b)) == 1
}
