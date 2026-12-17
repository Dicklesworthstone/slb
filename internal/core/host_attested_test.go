package core

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Dicklesworthstone/slb/internal/config"
	"github.com/Dicklesworthstone/slb/internal/db"
)

type hostTestFixture struct {
	project  string
	dbPath   string
	database *db.DB
	attestor *db.Ed25519HostAttestor
	verifier *db.Ed25519HostVerifier
	mu       sync.Mutex
	now      time.Time
}

func newHostTestFixture(t *testing.T, allowedNeutral ...string) *hostTestFixture {
	t.Helper()
	project := t.TempDir()
	dbPath := filepath.Join(project, ".slb", "state.db")
	database, err := db.OpenAndMigrate(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = database.Close() })

	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	attestor, err := db.NewEd25519HostAttestor("frankenos-enforcer", priv)
	if err != nil {
		t.Fatal(err)
	}
	verifier, err := db.NewEd25519HostVerifier("frankenos-enforcer", pub, allowedNeutral...)
	if err != nil {
		t.Fatal(err)
	}
	return &hostTestFixture{
		project:  project,
		dbPath:   dbPath,
		database: database,
		attestor: attestor,
		verifier: verifier,
		now:      time.Date(2026, 12, 17, 15, 0, 0, 0, time.UTC),
	}
}

func (f *hostTestFixture) clock() time.Time {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.now
}

func (f *hostTestFixture) setNow(ts time.Time) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.now = ts.UTC()
}

func (f *hostTestFixture) advance(d time.Duration) time.Time {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.now = f.now.Add(d)
	return f.now
}

func (f *hostTestFixture) newService(t *testing.T, opts ...HostAttestedOption) *HostAttestedService {
	t.Helper()
	allOpts := append([]HostAttestedOption{WithHostClock(f.clock)}, opts...)
	svc, err := NewHostAttestedService(f.database, f.verifier, allOpts...)
	if err != nil {
		t.Fatal(err)
	}
	return svc
}

func (f *hostTestFixture) attest(t *testing.T, id string, chain db.PrincipalChain, ttl time.Duration) db.HostPrincipalAttestation {
	t.Helper()
	now := f.clock()
	att, err := f.attestor.Attest(id, chain, now.Add(-time.Second), now.Add(ttl))
	if err != nil {
		t.Fatal(err)
	}
	return att
}

func buildFileEffect(t *testing.T, project, cmdRaw, targetPath, policyRevision, actionScope string, params map[string]string) (db.CommandSpec, db.HostEffectBinding, db.CanonicalEffect) {
	t.Helper()
	argv, err := ParseCommandToArgv(cmdRaw)
	if err != nil {
		t.Fatal(err)
	}
	cwd, err := bindCommandCWD(project)
	if err != nil {
		t.Fatal(err)
	}
	cmdSpec := db.CommandSpec{Raw: cmdRaw, Argv: argv, Cwd: cwd, Shell: false}
	cmdSpec.Hash = db.ComputeCommandHash(cmdSpec)

	resolved, err := ResolveFilesystemTarget(targetPath)
	if err != nil {
		t.Fatal(err)
	}
	targets := []db.ResolvedTarget{resolved}
	gen, err := db.ComputeTargetGeneration(targets)
	if err != nil {
		t.Fatal(err)
	}
	canonical := db.CanonicalEffect{
		ActionScope: actionScope,
		CommandHash: cmdSpec.Hash,
		Targets:     targets,
		Parameters:  params,
	}
	digest, err := db.ComputeCanonicalEffectDigest(canonical)
	if err != nil {
		t.Fatal(err)
	}
	binding := db.HostEffectBinding{
		EffectDigest:     digest,
		TargetGeneration: gen,
		Targets:          targets,
		PolicyRevision:   policyRevision,
		ActionScope:      actionScope,
	}
	return cmdSpec, binding, canonical
}

// Acceptance Test 1:
// With harmless disposable fixtures, keep the command text fixed but change the
// approved object (target generation/digest) OR change the policy revision before
// dispatch. Require a new review and ZERO effects on the replacement.
func TestHostAttested_FixedCommandTargetMutationReplacementAndPolicyDrift(t *testing.T) {
	const fixedCommand = "rm -f target.txt"
	neutral := db.PrincipalLink{ID: "host/session-provisioner", Role: db.PrincipalRoleNeutralProvisioner}
	proposerChain := db.PrincipalChain{neutral, {ID: "principal/alice", Role: db.PrincipalRoleAuthority}}
	reviewerChain := db.PrincipalChain{neutral, {ID: "principal/bob", Role: db.PrincipalRoleAuthority}}
	enforcerChain := db.PrincipalChain{{ID: "host/enforcer", Role: db.PrincipalRoleAuthority}}

	t.Run("target_mutated_in_place_requires_new_review_zero_effects", func(t *testing.T) {
		f := newHostTestFixture(t, "host/session-provisioner")
		svc := f.newService(t)
		targetPath := filepath.Join(f.project, "target.txt")
		if err := os.WriteFile(targetPath, []byte("original-v1"), 0600); err != nil {
			t.Fatal(err)
		}

		cmdSpec, approvedEffect, _ := buildFileEffect(t, f.project, fixedCommand, targetPath, "policy-rev-1", "fs.unlink", nil)
		rec, err := svc.CreateRequest(context.Background(), HostAttestedRequestOptions{
			Mode:                db.ApprovalModeHostAttested,
			ProjectPath:         f.project,
			Command:             fixedCommand,
			Cwd:                 f.project,
			RiskTier:            db.RiskTierDangerous,
			MinApprovals:        1,
			Justification:       db.Justification{Reason: "remove disposable fixture v1"},
			ProposerAttestation: f.attest(t, "prop-1", proposerChain, time.Hour),
			Effect:              approvedEffect,
			StrictExpiresAt:     f.clock().Add(10 * time.Minute),
		})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := svc.SubmitReview(context.Background(), HostAttestedReviewOptions{
			Mode:                     db.ApprovalModeHostAttested,
			RequestID:                rec.Request.ID,
			ReviewerAttestation:      f.attest(t, "rev-1", reviewerChain, time.Hour),
			Decision:                 db.DecisionApprove,
			ExpectedEffectDigest:     approvedEffect.EffectDigest,
			ExpectedTargetGeneration: approvedEffect.TargetGeneration,
			ExpectedPolicyRevision:   approvedEffect.PolicyRevision,
		}); err != nil {
			t.Fatal(err)
		}

		// Mutate target object in place while command text stays IDENTICAL.
		if err := os.WriteFile(targetPath, []byte("mutated-v2-precious"), 0600); err != nil {
			t.Fatal(err)
		}
		liveCmdSpec, liveEffect, _ := buildFileEffect(t, f.project, fixedCommand, targetPath, "policy-rev-1", "fs.unlink", nil)
		if liveCmdSpec.Hash != cmdSpec.Hash {
			t.Fatalf("command hash should remain fixed: %s vs %s", liveCmdSpec.Hash, cmdSpec.Hash)
		}
		if liveEffect.TargetGeneration == approvedEffect.TargetGeneration {
			t.Fatal("mutated fixture did not change target generation")
		}

		effectsApplied := 0
		decision, err := svc.ClaimDecision(context.Background(), HostAttestedClaimOptions{
			Mode:                db.ApprovalModeHostAttested,
			RequestID:           rec.Request.ID,
			DispatchID:          "dispatch-mutated",
			EnforcerAttestation: f.attest(t, "enf-1", enforcerChain, time.Hour),
			LiveEffect:          liveEffect,
			ExpectedCommandHash: liveCmdSpec.Hash,
		})
		if err == nil || decision != nil {
			t.Fatalf("mutated target was authorized: decision=%+v err=%v", decision, err)
		}
		if !errors.Is(err, db.ErrTargetGenerationMismatch) || !errors.Is(err, db.ErrApprovalInvalidated) {
			t.Fatalf("expected target generation invalidation, got: %v", err)
		}
		// Zero effects on mutated target!
		raw, err := os.ReadFile(targetPath)
		if err != nil || string(raw) != "mutated-v2-precious" || effectsApplied != 0 {
			t.Fatalf("mutated target was affected: content=%q err=%v effects=%d", string(raw), err, effectsApplied)
		}
		// Prior approval is permanently invalidated even if caller replays old snapshot.
		if _, err := svc.ClaimDecision(context.Background(), HostAttestedClaimOptions{
			Mode:                db.ApprovalModeHostAttested,
			RequestID:           rec.Request.ID,
			DispatchID:          "dispatch-stale-replay",
			EnforcerAttestation: f.attest(t, "enf-2", enforcerChain, time.Hour),
			LiveEffect:          approvedEffect,
			ExpectedCommandHash: cmdSpec.Hash,
		}); !errors.Is(err, db.ErrApprovalInvalidated) {
			t.Fatalf("invalidated approval remained usable with stale snapshot: %v", err)
		}

		// A fresh request and review bound to the new target generation succeeds ONCE.
		newRec, err := svc.CreateRequest(context.Background(), HostAttestedRequestOptions{
			Mode:                db.ApprovalModeHostAttested,
			ProjectPath:         f.project,
			Command:             fixedCommand,
			Cwd:                 f.project,
			RiskTier:            db.RiskTierDangerous,
			MinApprovals:        1,
			Justification:       db.Justification{Reason: "review mutated v2 target explicitly"},
			ProposerAttestation: f.attest(t, "prop-2", proposerChain, time.Hour),
			Effect:              liveEffect,
			StrictExpiresAt:     f.clock().Add(10 * time.Minute),
		})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := svc.SubmitReview(context.Background(), HostAttestedReviewOptions{
			Mode:                     db.ApprovalModeHostAttested,
			RequestID:                newRec.Request.ID,
			ReviewerAttestation:      f.attest(t, "rev-2", reviewerChain, time.Hour),
			Decision:                 db.DecisionApprove,
			ExpectedEffectDigest:     liveEffect.EffectDigest,
			ExpectedTargetGeneration: liveEffect.TargetGeneration,
			ExpectedPolicyRevision:   liveEffect.PolicyRevision,
		}); err != nil {
			t.Fatal(err)
		}
		approvedDecision, err := svc.ClaimDecision(context.Background(), HostAttestedClaimOptions{
			Mode:                db.ApprovalModeHostAttested,
			RequestID:           newRec.Request.ID,
			DispatchID:          "dispatch-fresh-v2",
			EnforcerAttestation: f.attest(t, "enf-3", enforcerChain, time.Hour),
			LiveEffect:          liveEffect,
			ExpectedCommandHash: liveCmdSpec.Hash,
		})
		if err != nil || approvedDecision == nil || !approvedDecision.Permitted {
			t.Fatalf("fresh review for v2 failed dispatch: decision=%+v err=%v", approvedDecision, err)
		}
		effectsApplied++
		if effectsApplied != 1 {
			t.Fatalf("expected 1 effect after fresh review, got %d", effectsApplied)
		}
	})

	t.Run("target_replaced_at_same_path_with_identical_bytes_invalidates_approval", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("inode identity check requires Unix stat")
		}
		f := newHostTestFixture(t, "host/session-provisioner")
		svc := f.newService(t)
		targetPath := filepath.Join(f.project, "target.txt")
		if err := os.WriteFile(targetPath, []byte("identical-payload"), 0600); err != nil {
			t.Fatal(err)
		}
		origInfo, err := os.Lstat(targetPath)
		if err != nil {
			t.Fatal(err)
		}

		cmdSpec, approvedEffect, _ := buildFileEffect(t, f.project, fixedCommand, targetPath, "policy-rev-1", "fs.unlink", nil)
		rec, err := svc.CreateRequest(context.Background(), HostAttestedRequestOptions{
			Mode:                db.ApprovalModeHostAttested,
			ProjectPath:         f.project,
			Command:             fixedCommand,
			Cwd:                 f.project,
			RiskTier:            db.RiskTierDangerous,
			MinApprovals:        1,
			Justification:       db.Justification{Reason: "remove original inode"},
			ProposerAttestation: f.attest(t, "prop-swap", proposerChain, time.Hour),
			Effect:              approvedEffect,
			StrictExpiresAt:     f.clock().Add(10 * time.Minute),
		})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := svc.SubmitReview(context.Background(), HostAttestedReviewOptions{
			Mode:                     db.ApprovalModeHostAttested,
			RequestID:                rec.Request.ID,
			ReviewerAttestation:      f.attest(t, "rev-swap", reviewerChain, time.Hour),
			Decision:                 db.DecisionApprove,
			ExpectedEffectDigest:     approvedEffect.EffectDigest,
			ExpectedTargetGeneration: approvedEffect.TargetGeneration,
			ExpectedPolicyRevision:   approvedEffect.PolicyRevision,
		}); err != nil {
			t.Fatal(err)
		}

		// Replace target.txt via atomic rename with a NEW file holding identical bytes and mtime!
		replacementPath := filepath.Join(f.project, "replacement.txt")
		if err := os.WriteFile(replacementPath, []byte("identical-payload"), 0600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(replacementPath, origInfo.ModTime(), origInfo.ModTime()); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(replacementPath, targetPath); err != nil {
			t.Fatal(err)
		}

		_, liveEffect, _ := buildFileEffect(t, f.project, fixedCommand, targetPath, "policy-rev-1", "fs.unlink", nil)
		if liveEffect.TargetGeneration == approvedEffect.TargetGeneration {
			t.Fatal("atomic replacement with new inode did not change target generation")
		}
		if decision, err := svc.ClaimDecision(context.Background(), HostAttestedClaimOptions{
			Mode:                db.ApprovalModeHostAttested,
			RequestID:           rec.Request.ID,
			DispatchID:          "dispatch-after-swap",
			EnforcerAttestation: f.attest(t, "enf-swap", enforcerChain, time.Hour),
			LiveEffect:          liveEffect,
			ExpectedCommandHash: cmdSpec.Hash,
		}); !errors.Is(err, db.ErrTargetGenerationMismatch) || !errors.Is(err, db.ErrApprovalInvalidated) || decision != nil {
			t.Fatalf("replaced target object was not blocked: decision=%+v err=%v", decision, err)
		}
		// Replacement file remains completely untouched.
		if data, err := os.ReadFile(targetPath); err != nil || string(data) != "identical-payload" {
			t.Fatalf("replacement object was altered: %q %v", string(data), err)
		}
	})

	t.Run("policy_revision_change_before_dispatch_invalidates_approval", func(t *testing.T) {
		f := newHostTestFixture(t, "host/session-provisioner")
		svc := f.newService(t)
		targetPath := filepath.Join(f.project, "target.txt")
		if err := os.WriteFile(targetPath, []byte("unchanged-object"), 0600); err != nil {
			t.Fatal(err)
		}

		cmdSpec, rev1Effect, _ := buildFileEffect(t, f.project, fixedCommand, targetPath, "policy-rev-1", "fs.unlink", nil)
		rec, err := svc.CreateRequest(context.Background(), HostAttestedRequestOptions{
			Mode:                db.ApprovalModeHostAttested,
			ProjectPath:         f.project,
			Command:             fixedCommand,
			Cwd:                 f.project,
			RiskTier:            db.RiskTierDangerous,
			MinApprovals:        1,
			Justification:       db.Justification{Reason: "remove under policy-rev-1"},
			ProposerAttestation: f.attest(t, "prop-pol", proposerChain, time.Hour),
			Effect:              rev1Effect,
			StrictExpiresAt:     f.clock().Add(10 * time.Minute),
		})
		if err != nil {
			t.Fatal(err)
		}
		// A review expecting a different policy revision is also rejected.
		if _, err := svc.SubmitReview(context.Background(), HostAttestedReviewOptions{
			Mode:                     db.ApprovalModeHostAttested,
			RequestID:                rec.Request.ID,
			ReviewerAttestation:      f.attest(t, "rev-pol-wrong", reviewerChain, time.Hour),
			Decision:                 db.DecisionApprove,
			ExpectedEffectDigest:     rev1Effect.EffectDigest,
			ExpectedTargetGeneration: rev1Effect.TargetGeneration,
			ExpectedPolicyRevision:   "policy-rev-2",
		}); !errors.Is(err, db.ErrPolicyRevisionMismatch) {
			t.Fatalf("review with mismatched policy revision was accepted: %v", err)
		}

		// Approve under policy-rev-1.
		if _, err := svc.SubmitReview(context.Background(), HostAttestedReviewOptions{
			Mode:                     db.ApprovalModeHostAttested,
			RequestID:                rec.Request.ID,
			ReviewerAttestation:      f.attest(t, "rev-pol-ok", reviewerChain, time.Hour),
			Decision:                 db.DecisionApprove,
			ExpectedEffectDigest:     rev1Effect.EffectDigest,
			ExpectedTargetGeneration: rev1Effect.TargetGeneration,
			ExpectedPolicyRevision:   "policy-rev-1",
		}); err != nil {
			t.Fatal(err)
		}

		// Policy revision changes to policy-rev-2 before dispatch while command & target are unchanged.
		_, rev2Effect, _ := buildFileEffect(t, f.project, fixedCommand, targetPath, "policy-rev-2", "fs.unlink", nil)
		if decision, err := svc.ClaimDecision(context.Background(), HostAttestedClaimOptions{
			Mode:                db.ApprovalModeHostAttested,
			RequestID:           rec.Request.ID,
			DispatchID:          "dispatch-pol-drift",
			EnforcerAttestation: f.attest(t, "enf-pol", enforcerChain, time.Hour),
			LiveEffect:          rev2Effect,
			ExpectedCommandHash: cmdSpec.Hash,
		}); !errors.Is(err, db.ErrPolicyRevisionMismatch) || !errors.Is(err, db.ErrApprovalInvalidated) || decision != nil {
			t.Fatalf("policy revision drift did not invalidate approval: decision=%+v err=%v", decision, err)
		}
		if data, err := os.ReadFile(targetPath); err != nil || string(data) != "unchanged-object" {
			t.Fatalf("target was affected despite policy drift: %q %v", string(data), err)
		}
		// Reverting to policy-rev-1 cannot resurrect the invalidated approval.
		if _, err := svc.ClaimDecision(context.Background(), HostAttestedClaimOptions{
			Mode:                db.ApprovalModeHostAttested,
			RequestID:           rec.Request.ID,
			DispatchID:          "dispatch-pol-revert",
			EnforcerAttestation: f.attest(t, "enf-pol-2", enforcerChain, time.Hour),
			LiveEffect:          rev1Effect,
			ExpectedCommandHash: cmdSpec.Hash,
		}); !errors.Is(err, db.ErrApprovalInvalidated) {
			t.Fatalf("invalidated approval resurrected after policy revert: %v", err)
		}
	})

	t.Run("effect_digest_drift_with_same_command_and_target_invalidates_approval", func(t *testing.T) {
		f := newHostTestFixture(t, "host/session-provisioner")
		svc := f.newService(t)
		targetPath := filepath.Join(f.project, "target.txt")
		if err := os.WriteFile(targetPath, []byte("payload"), 0600); err != nil {
			t.Fatal(err)
		}
		cmdSpec, effect1, _ := buildFileEffect(t, f.project, fixedCommand, targetPath, "policy-rev-1", "fs.unlink", map[string]string{"recursive": "false"})
		_, effect2, _ := buildFileEffect(t, f.project, fixedCommand, targetPath, "policy-rev-1", "fs.unlink", map[string]string{"recursive": "true"})

		rec, err := svc.CreateRequest(context.Background(), HostAttestedRequestOptions{
			Mode:                db.ApprovalModeHostAttested,
			ProjectPath:         f.project,
			Command:             fixedCommand,
			Cwd:                 f.project,
			RiskTier:            db.RiskTierDangerous,
			MinApprovals:        1,
			Justification:       db.Justification{Reason: "non-recursive unlink"},
			ProposerAttestation: f.attest(t, "prop-eff", proposerChain, time.Hour),
			Effect:              effect1,
			StrictExpiresAt:     f.clock().Add(10 * time.Minute),
		})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := svc.SubmitReview(context.Background(), HostAttestedReviewOptions{
			Mode:                     db.ApprovalModeHostAttested,
			RequestID:                rec.Request.ID,
			ReviewerAttestation:      f.attest(t, "rev-eff", reviewerChain, time.Hour),
			Decision:                 db.DecisionApprove,
			ExpectedEffectDigest:     effect1.EffectDigest,
			ExpectedTargetGeneration: effect1.TargetGeneration,
			ExpectedPolicyRevision:   effect1.PolicyRevision,
		}); err != nil {
			t.Fatal(err)
		}
		if decision, err := svc.ClaimDecision(context.Background(), HostAttestedClaimOptions{
			Mode:                db.ApprovalModeHostAttested,
			RequestID:           rec.Request.ID,
			DispatchID:          "dispatch-eff-drift",
			EnforcerAttestation: f.attest(t, "enf-eff", enforcerChain, time.Hour),
			LiveEffect:          effect2,
			ExpectedCommandHash: cmdSpec.Hash,
		}); !errors.Is(err, db.ErrEffectDigestMismatch) || !errors.Is(err, db.ErrApprovalInvalidated) || decision != nil {
			t.Fatalf("effect digest drift did not invalidate approval: decision=%+v err=%v", decision, err)
		}
	})
}

// Acceptance Test 2:
// Test a restarted proposer, two identities controlled by one delegate (must NOT
// count as two independent reviewers!), genuinely independent reviewers, and a
// neutral session provisioner (must NOT exclude independent principals who happen
// to share a neutral session provisioner!). Check quorum against immutable authority provenance.
func TestHostAttested_AuthorityProvenanceQuorumAndIndependence(t *testing.T) {
	f := newHostTestFixture(t, "frankenos/session-provisioner")
	svc := f.newService(t)
	targetPath := filepath.Join(f.project, "critical.dat")
	if err := os.WriteFile(targetPath, []byte("critical-fixture"), 0600); err != nil {
		t.Fatal(err)
	}
	cmdSpec, effect, _ := buildFileEffect(t, f.project, "rm -f critical.dat", targetPath, "policy-rev-7", "fs.unlink", nil)

	neutralProvisioner := db.PrincipalLink{
		ID: "frankenos/session-provisioner", Role: db.PrincipalRoleNeutralProvisioner, Kind: "session_daemon",
	}

	proposerInitial := db.PrincipalChain{
		neutralProvisioner,
		{ID: "principal/alice", Role: db.PrincipalRoleAuthority, Kind: "human"},
		{ID: "session/alice-run-1", Role: db.PrincipalRoleDelegate, Kind: "agent_session"},
	}
	proposerRestarted := db.PrincipalChain{
		neutralProvisioner,
		{ID: "principal/alice", Role: db.PrincipalRoleAuthority, Kind: "human"},
		{ID: "session/alice-restarted-run-2", Role: db.PrincipalRoleDelegate, Kind: "agent_session"},
	}
	delegateControlledIdentityA := db.PrincipalChain{
		neutralProvisioner,
		{ID: "principal/bob", Role: db.PrincipalRoleAuthority, Kind: "human"},
		{ID: "delegate/ops-coordinator", Role: db.PrincipalRoleDelegate, Kind: "orchestrator"},
		{ID: "identity/reviewer-alpha", Role: db.PrincipalRoleDelegate, Kind: "subagent"},
	}
	delegateControlledIdentityB := db.PrincipalChain{
		neutralProvisioner,
		{ID: "principal/bob", Role: db.PrincipalRoleAuthority, Kind: "human"},
		{ID: "delegate/ops-coordinator", Role: db.PrincipalRoleDelegate, Kind: "orchestrator"},
		{ID: "identity/reviewer-beta", Role: db.PrincipalRoleDelegate, Kind: "subagent"},
	}
	sharedDelegateDifferentRoot := db.PrincipalChain{
		neutralProvisioner,
		{ID: "principal/dave", Role: db.PrincipalRoleAuthority, Kind: "human"},
		{ID: "delegate/ops-coordinator", Role: db.PrincipalRoleDelegate, Kind: "orchestrator"},
		{ID: "identity/reviewer-gamma", Role: db.PrincipalRoleDelegate, Kind: "subagent"},
	}
	independentReviewerCarol := db.PrincipalChain{
		neutralProvisioner,
		{ID: "principal/carol", Role: db.PrincipalRoleAuthority, Kind: "human"},
		{ID: "session/carol-review-1", Role: db.PrincipalRoleDelegate, Kind: "agent_session"},
	}
	enforcerChain := db.PrincipalChain{
		neutralProvisioner,
		{ID: "host/enforcing-authority", Role: db.PrincipalRoleAuthority, Kind: "kernel_broker"},
	}

	rec, err := svc.CreateRequest(context.Background(), HostAttestedRequestOptions{
		Mode:                db.ApprovalModeHostAttested,
		ProjectPath:         f.project,
		Command:             "rm -f critical.dat",
		Cwd:                 f.project,
		RiskTier:            db.RiskTierCritical,
		MinApprovals:        2,
		Justification:       db.Justification{Reason: "requires 2 genuinely independent principals"},
		ProposerAttestation: f.attest(t, "att-prop-1", proposerInitial, time.Hour),
		Effect:              effect,
		StrictExpiresAt:     f.clock().Add(15 * time.Minute),
	})
	if err != nil {
		t.Fatal(err)
	}

	// 1. Restarted proposer (different attestation, different leaf identity) MUST be rejected.
	if _, err := svc.SubmitReview(context.Background(), HostAttestedReviewOptions{
		Mode:                     db.ApprovalModeHostAttested,
		RequestID:                rec.Request.ID,
		ReviewerAttestation:      f.attest(t, "att-prop-restarted", proposerRestarted, time.Hour),
		Decision:                 db.DecisionApprove,
		ExpectedEffectDigest:     effect.EffectDigest,
		ExpectedTargetGeneration: effect.TargetGeneration,
		ExpectedPolicyRevision:   effect.PolicyRevision,
	}); !errors.Is(err, db.ErrSelfReview) {
		t.Fatalf("restarted proposer was allowed to approve: %v", err)
	}

	// 2. First identity under delegate/ops-coordinator approves -> count = 1 (still pending, quorum = 2).
	out1, err := svc.SubmitReview(context.Background(), HostAttestedReviewOptions{
		Mode:                     db.ApprovalModeHostAttested,
		RequestID:                rec.Request.ID,
		ReviewerAttestation:      f.attest(t, "att-del-a", delegateControlledIdentityA, time.Hour),
		Decision:                 db.DecisionApprove,
		ExpectedEffectDigest:     effect.EffectDigest,
		ExpectedTargetGeneration: effect.TargetGeneration,
		ExpectedPolicyRevision:   effect.PolicyRevision,
	})
	if err != nil || out1.Approvals != 1 || out1.Record.Request.Status != db.StatusPending {
		t.Fatalf("first valid independent reviewer failed: out=%+v err=%v", out1, err)
	}

	// 3. Second identity controlled by the SAME delegate MUST NOT count as a second reviewer!
	if _, err := svc.SubmitReview(context.Background(), HostAttestedReviewOptions{
		Mode:                     db.ApprovalModeHostAttested,
		RequestID:                rec.Request.ID,
		ReviewerAttestation:      f.attest(t, "att-del-b", delegateControlledIdentityB, time.Hour),
		Decision:                 db.DecisionApprove,
		ExpectedEffectDigest:     effect.EffectDigest,
		ExpectedTargetGeneration: effect.TargetGeneration,
		ExpectedPolicyRevision:   effect.PolicyRevision,
	}); !errors.Is(err, db.ErrNonIndependentReviewer) || !errors.Is(err, db.ErrReviewExists) {
		t.Fatalf("second identity under same delegate was accepted: %v", err)
	}

	// 4. Even with a different root authority, sharing the same controlling delegate MUST fail!
	if _, err := svc.SubmitReview(context.Background(), HostAttestedReviewOptions{
		Mode:                     db.ApprovalModeHostAttested,
		RequestID:                rec.Request.ID,
		ReviewerAttestation:      f.attest(t, "att-del-c", sharedDelegateDifferentRoot, time.Hour),
		Decision:                 db.DecisionApprove,
		ExpectedEffectDigest:     effect.EffectDigest,
		ExpectedTargetGeneration: effect.TargetGeneration,
		ExpectedPolicyRevision:   effect.PolicyRevision,
	}); !errors.Is(err, db.ErrNonIndependentReviewer) {
		t.Fatalf("shared intermediate delegate with different root was accepted: %v", err)
	}

	// Still pending (only 1 independent approval); dispatch MUST be denied.
	if decision, err := svc.ClaimDecision(context.Background(), HostAttestedClaimOptions{
		Mode:                db.ApprovalModeHostAttested,
		RequestID:           rec.Request.ID,
		DispatchID:          "dispatch-short-quorum",
		EnforcerAttestation: f.attest(t, "att-enf-short", enforcerChain, time.Hour),
		LiveEffect:          effect,
		ExpectedCommandHash: cmdSpec.Hash,
	}); err == nil || decision != nil {
		t.Fatalf("insufficient quorum was dispatched: decision=%+v err=%v", decision, err)
	}

	// 5. Genuinely independent reviewer Carol sharing the SAME neutral session provisioner
	//    MUST NOT be excluded, and completes quorum = 2!
	out2, err := svc.SubmitReview(context.Background(), HostAttestedReviewOptions{
		Mode:                     db.ApprovalModeHostAttested,
		RequestID:                rec.Request.ID,
		ReviewerAttestation:      f.attest(t, "att-carol", independentReviewerCarol, time.Hour),
		Decision:                 db.DecisionApprove,
		ExpectedEffectDigest:     effect.EffectDigest,
		ExpectedTargetGeneration: effect.TargetGeneration,
		ExpectedPolicyRevision:   effect.PolicyRevision,
	})
	if err != nil || out2.Approvals != 2 || !out2.StatusChanged || out2.Record.Request.Status != db.StatusApproved {
		t.Fatalf("independent reviewer sharing neutral provisioner failed: out=%+v err=%v", out2, err)
	}

	// Dispatch succeeds and records both independent reviewer provenance chains.
	decision, err := svc.ClaimDecision(context.Background(), HostAttestedClaimOptions{
		Mode:                db.ApprovalModeHostAttested,
		RequestID:           rec.Request.ID,
		DispatchID:          "dispatch-quorum-ok",
		EnforcerAttestation: f.attest(t, "att-enf-ok", enforcerChain, time.Hour),
		LiveEffect:          effect,
		ExpectedCommandHash: cmdSpec.Hash,
	})
	if err != nil || !decision.Permitted || len(decision.ReviewerPrincipals) != 2 {
		t.Fatalf("quorum dispatch failed: decision=%+v err=%v", decision, err)
	}
	if decision.ReviewerPrincipals[0].LeafPrincipalID != "identity/reviewer-alpha" ||
		decision.ReviewerPrincipals[1].LeafPrincipalID != "session/carol-review-1" {
		t.Fatalf("unexpected reviewer provenance on decision: %+v", decision.ReviewerPrincipals)
	}
}

// Acceptance Test 3 (Deterministic Expiry & Conflict/Objection Semantics):
// Strict expiry (now < expires_at), late objection under all conflict policies,
// and lost-acknowledgement recovery with zero replay of consumed permission.
func TestHostAttested_StrictExpiryAndLateObjections(t *testing.T) {
	proposer := db.PrincipalChain{{ID: "principal/alice", Role: db.PrincipalRoleAuthority}}
	reviewer1 := db.PrincipalChain{{ID: "principal/bob", Role: db.PrincipalRoleAuthority}}
	reviewer2 := db.PrincipalChain{{ID: "principal/carol", Role: db.PrincipalRoleAuthority}}
	enforcer := db.PrincipalChain{{ID: "host/enforcer", Role: db.PrincipalRoleAuthority}}

	t.Run("strict_expiry_now_equals_expires_at_fails", func(t *testing.T) {
		f := newHostTestFixture(t)
		svc := f.newService(t, WithHostApprovalTTL(5*time.Minute))
		targetPath := filepath.Join(f.project, "exp.txt")
		if err := os.WriteFile(targetPath, []byte("exp"), 0600); err != nil {
			t.Fatal(err)
		}
		cmdSpec, effect, _ := buildFileEffect(t, f.project, "rm -f exp.txt", targetPath, "pol-1", "fs.unlink", nil)
		deadline := f.clock().Add(30 * time.Second)

		// Creating with expires_at == now MUST fail.
		if _, err := svc.CreateRequest(context.Background(), HostAttestedRequestOptions{
			Mode:                db.ApprovalModeHostAttested,
			ProjectPath:         f.project,
			Command:             "rm -f exp.txt",
			Cwd:                 f.project,
			MinApprovals:        1,
			Justification:       db.Justification{Reason: "exact boundary"},
			ProposerAttestation: f.attest(t, "p-0", proposer, time.Hour),
			Effect:              effect,
			StrictExpiresAt:     f.clock(),
		}); !errors.Is(err, db.ErrReviewExpired) {
			t.Fatalf("request with expires_at == now succeeded: %v", err)
		}

		rec, err := svc.CreateRequest(context.Background(), HostAttestedRequestOptions{
			Mode:                db.ApprovalModeHostAttested,
			ProjectPath:         f.project,
			Command:             "rm -f exp.txt",
			Cwd:                 f.project,
			MinApprovals:        1,
			Justification:       db.Justification{Reason: "capped by strict deadline"},
			ProposerAttestation: f.attest(t, "p-1", proposer, time.Hour),
			Effect:              effect,
			StrictExpiresAt:     deadline,
		})
		if err != nil {
			t.Fatal(err)
		}
		// Approve 10s after creation: approval TTL (5m) MUST be capped at request strict deadline!
		f.advance(10 * time.Second)
		out, err := svc.SubmitReview(context.Background(), HostAttestedReviewOptions{
			Mode:                db.ApprovalModeHostAttested,
			RequestID:           rec.Request.ID,
			ReviewerAttestation: f.attest(t, "r-1", reviewer1, time.Hour),
			Decision:            db.DecisionApprove,
		})
		if err != nil || out.Record.ApprovalStrictExpiresAt == nil || !out.Record.ApprovalStrictExpiresAt.Equal(deadline) {
			t.Fatalf("approval expiry was not capped at strict deadline: out=%+v err=%v", out, err)
		}

		// Jump to exact boundary now == deadline: strict now < expires_at MUST reject!
		f.setNow(deadline)
		if decision, err := svc.ClaimDecision(context.Background(), HostAttestedClaimOptions{
			Mode:                db.ApprovalModeHostAttested,
			RequestID:           rec.Request.ID,
			DispatchID:          "disp-exact-expiry",
			EnforcerAttestation: f.attest(t, "e-1", enforcer, time.Hour),
			LiveEffect:          effect,
			ExpectedCommandHash: cmdSpec.Hash,
		}); !errors.Is(err, ErrApprovalExpired) || decision != nil {
			t.Fatalf("dispatch at exact expires_at boundary was allowed: decision=%+v err=%v", decision, err)
		}
	})

	for _, tc := range []struct {
		mode       ConflictResolution
		wantStatus db.RequestStatus
		canClaim   bool
	}{
		{ConflictAnyRejectionBlocks, db.StatusRejected, false},
		{ConflictHumanBreaksTie, db.StatusEscalated, false},
		{ConflictFirstWins, db.StatusApproved, true},
	} {
		t.Run("late_objection/"+string(tc.mode), func(t *testing.T) {
			f := newHostTestFixture(t)
			svc := f.newService(t, WithHostConflictResolution(tc.mode))
			targetPath := filepath.Join(f.project, "veto.txt")
			if err := os.WriteFile(targetPath, []byte("veto"), 0600); err != nil {
				t.Fatal(err)
			}
			cmdSpec, effect, _ := buildFileEffect(t, f.project, "rm -f veto.txt", targetPath, "pol-1", "fs.unlink", nil)
			rec, err := svc.CreateRequest(context.Background(), HostAttestedRequestOptions{
				Mode:                db.ApprovalModeHostAttested,
				ProjectPath:         f.project,
				Command:             "rm -f veto.txt",
				Cwd:                 f.project,
				MinApprovals:        1,
				Justification:       db.Justification{Reason: "test late veto"},
				ProposerAttestation: f.attest(t, "p-veto", proposer, time.Hour),
				Effect:              effect,
				StrictExpiresAt:     f.clock().Add(10 * time.Minute),
			})
			if err != nil {
				t.Fatal(err)
			}
			approved, err := svc.SubmitReview(context.Background(), HostAttestedReviewOptions{
				Mode:                db.ApprovalModeHostAttested,
				RequestID:           rec.Request.ID,
				ReviewerAttestation: f.attest(t, "r1-veto", reviewer1, time.Hour),
				Decision:            db.DecisionApprove,
			})
			if err != nil || approved.Record.Request.Status != db.StatusApproved {
				t.Fatalf("initial approval failed: %+v %v", approved, err)
			}
			origExpiry := *approved.Record.ApprovalStrictExpiresAt
			f.advance(5 * time.Second)

			// Independent reviewer submits a late objection BEFORE dispatch commits.
			vetoed, err := svc.SubmitReview(context.Background(), HostAttestedReviewOptions{
				Mode:                db.ApprovalModeHostAttested,
				RequestID:           rec.Request.ID,
				ReviewerAttestation: f.attest(t, "r2-veto", reviewer2, time.Hour),
				Decision:            db.DecisionReject,
				Comments:            "late objection before dispatch",
			})
			if err != nil || vetoed.Record.Request.Status != tc.wantStatus {
				t.Fatalf("late objection status = %v (err=%v), want %s", vetoed, err, tc.wantStatus)
			}
			if vetoed.Record.ApprovalStrictExpiresAt == nil || !vetoed.Record.ApprovalStrictExpiresAt.Equal(origExpiry) {
				t.Fatalf("late objection altered approval expiry: got %v want %v", vetoed.Record.ApprovalStrictExpiresAt, origExpiry)
			}

			decision, err := svc.ClaimDecision(context.Background(), HostAttestedClaimOptions{
				Mode:                db.ApprovalModeHostAttested,
				RequestID:           rec.Request.ID,
				DispatchID:          "disp-after-veto",
				EnforcerAttestation: f.attest(t, "e-veto", enforcer, time.Hour),
				LiveEffect:          effect,
				ExpectedCommandHash: cmdSpec.Hash,
			})
			if tc.canClaim {
				if err != nil || decision == nil || !decision.Permitted {
					t.Fatalf("first_wins claim failed: decision=%+v err=%v", decision, err)
				}
			} else if err == nil || decision != nil {
				t.Fatalf("claim succeeded despite blocking late objection: decision=%+v err=%v", decision, err)
			}
		})
	}
}

// Acceptance Test 3 (Lost-Ack Explicit Recovery & Zero Replay of Consumed Permission):
func TestHostAttested_LostAckExplicitRecoveryAndZeroReplay(t *testing.T) {
	f := newHostTestFixture(t)
	svc := f.newService(t)
	targetPath := filepath.Join(f.project, "single-use.txt")
	if err := os.WriteFile(targetPath, []byte("once"), 0600); err != nil {
		t.Fatal(err)
	}
	cmdSpec, effect, _ := buildFileEffect(t, f.project, "rm -f single-use.txt", targetPath, "pol-1", "fs.unlink", nil)

	proposer := db.PrincipalChain{{ID: "principal/alice", Role: db.PrincipalRoleAuthority}}
	reviewer := db.PrincipalChain{{ID: "principal/bob", Role: db.PrincipalRoleAuthority}}
	enforcer := db.PrincipalChain{{ID: "host/enforcer-1", Role: db.PrincipalRoleAuthority}}
	otherEnforcer := db.PrincipalChain{{ID: "host/enforcer-other", Role: db.PrincipalRoleAuthority}}

	rec, err := svc.CreateRequest(context.Background(), HostAttestedRequestOptions{
		Mode:                db.ApprovalModeHostAttested,
		ProjectPath:         f.project,
		Command:             "rm -f single-use.txt",
		Cwd:                 f.project,
		MinApprovals:        1,
		Justification:       db.Justification{Reason: "single-use lost-ack test"},
		ProposerAttestation: f.attest(t, "p-la", proposer, time.Hour),
		Effect:              effect,
		StrictExpiresAt:     f.clock().Add(10 * time.Minute),
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := svc.SubmitReview(context.Background(), HostAttestedReviewOptions{
		Mode:                db.ApprovalModeHostAttested,
		RequestID:           rec.Request.ID,
		ReviewerAttestation: f.attest(t, "r-la", reviewer, time.Hour),
		Decision:            db.DecisionApprove,
	}); err != nil {
		t.Fatal(err)
	}

	// 1. Single winning claim consumes approval ONCE.
	won, err := svc.ClaimDecision(context.Background(), HostAttestedClaimOptions{
		Mode:                db.ApprovalModeHostAttested,
		RequestID:           rec.Request.ID,
		DispatchID:          "dispatch-unique-1",
		EnforcerAttestation: f.attest(t, "e-la-1", enforcer, time.Hour),
		LiveEffect:          effect,
		ExpectedCommandHash: cmdSpec.Hash,
	})
	if err != nil || !won.Permitted || !won.SingleUse || won.PermitReplayable || won.Recovered {
		t.Fatalf("initial claim returned unexpected decision: %+v err=%v", won, err)
	}

	// 2. Simulate lost acknowledgement of ClaimDecision:
	//    Retrying ClaimDecision (even with the SAME DispatchID) MUST NOT replay permission!
	if replay, err := svc.ClaimDecision(context.Background(), HostAttestedClaimOptions{
		Mode:                db.ApprovalModeHostAttested,
		RequestID:           rec.Request.ID,
		DispatchID:          "dispatch-unique-1",
		EnforcerAttestation: f.attest(t, "e-la-retry", enforcer, time.Hour),
		LiveEffect:          effect,
		ExpectedCommandHash: cmdSpec.Hash,
	}); !errors.Is(err, db.ErrApprovalAlreadyConsumed) || replay != nil {
		t.Fatalf("ClaimDecision replayed consumed permission: %+v err=%v", replay, err)
	}

	// Explicit recovery returns the committed state WITHOUT granting permission to re-execute!
	recoveredClaim, err := svc.RecoverDecision(context.Background(), HostAttestedRecoverOptions{
		Mode:                db.ApprovalModeHostAttested,
		RequestID:           rec.Request.ID,
		DispatchID:          "dispatch-unique-1",
		EnforcerAttestation: f.attest(t, "e-la-rec", enforcer, time.Hour),
	})
	if err != nil {
		t.Fatalf("RecoverDecision failed: %v", err)
	}
	if recoveredClaim.DecisionID != won.DecisionID || recoveredClaim.DecisionDigest != won.DecisionDigest ||
		!recoveredClaim.Recovered || recoveredClaim.Permitted || recoveredClaim.PermitReplayable ||
		recoveredClaim.Status != db.StatusExecuting {
		t.Fatalf("unexpected recovered claim record: %+v", recoveredClaim)
	}
	// Wrong enforcer or wrong dispatch ID cannot recover another caller's decision.
	if _, err := svc.RecoverDecision(context.Background(), HostAttestedRecoverOptions{
		Mode:                db.ApprovalModeHostAttested,
		RequestID:           rec.Request.ID,
		DispatchID:          "dispatch-unique-1",
		EnforcerAttestation: f.attest(t, "e-la-wrong", otherEnforcer, time.Hour),
	}); !errors.Is(err, db.ErrDecisionOwnershipMismatch) {
		t.Fatalf("other enforcer recovered decision: %v", err)
	}
	if _, err := svc.RecoverDecision(context.Background(), HostAttestedRecoverOptions{
		Mode:                db.ApprovalModeHostAttested,
		RequestID:           rec.Request.ID,
		DispatchID:          "dispatch-wrong",
		EnforcerAttestation: f.attest(t, "e-la-wrong-d", enforcer, time.Hour),
	}); !errors.Is(err, db.ErrDecisionOwnershipMismatch) {
		t.Fatalf("wrong dispatch ID recovered decision: %v", err)
	}

	// Late objection after consumption MUST be refused.
	if _, err := svc.SubmitReview(context.Background(), HostAttestedReviewOptions{
		Mode:                db.ApprovalModeHostAttested,
		RequestID:           rec.Request.ID,
		ReviewerAttestation: f.attest(t, "r-late", db.PrincipalChain{{ID: "principal/carol", Role: db.PrincipalRoleAuthority}}, time.Hour),
		Decision:            db.DecisionReject,
	}); !errors.Is(err, db.ErrApprovalAlreadyConsumed) {
		t.Fatalf("late objection was accepted after claim consumed: %v", err)
	}

	// 3. Record terminal outcome once.
	f.advance(2 * time.Second)
	zero := 0
	dur := int64(37)
	committed, err := svc.RecordOutcome(context.Background(), HostAttestedOutcomeOptions{
		Mode:                db.ApprovalModeHostAttested,
		RequestID:           rec.Request.ID,
		DecisionID:          won.DecisionID,
		DispatchID:          "dispatch-unique-1",
		EnforcerAttestation: f.attest(t, "e-la-done", enforcer, time.Hour),
		Status:              db.StatusExecuted,
		ExitCode:            &zero,
		DurationMs:          &dur,
		OutcomeSummary:      "removed single-use.txt once",
	})
	if err != nil || committed.Recovered || committed.Permitted || committed.PermitReplayable ||
		committed.Status != db.StatusExecuted || committed.ResolvedAt == nil {
		t.Fatalf("RecordOutcome failed: %+v err=%v", committed, err)
	}

	// Install terminal-immutability trigger on requests and snapshot journal events
	// to prove idempotent retry after lost acknowledgement performs ZERO writes.
	if _, err := f.database.Exec(`CREATE TRIGGER immutable_terminal_host_req BEFORE UPDATE ON requests
		WHEN OLD.status IN ('executed', 'execution_failed', 'timed_out')
		BEGIN SELECT RAISE(ABORT, 'terminal request cannot be mutated'); END`); err != nil {
		t.Fatal(err)
	}
	journalBefore, err := f.database.ReadRequestEvents(context.Background(), f.project, "", 100)
	if err != nil {
		t.Fatal(err)
	}

	// 4. Simulate lost acknowledgement of RecordOutcome: exact retry recovers the
	//    EXACT original committed result with zero writes and zero extra journal events.
	f.advance(10 * time.Second)
	retried, err := svc.RecordOutcome(context.Background(), HostAttestedOutcomeOptions{
		Mode:                db.ApprovalModeHostAttested,
		RequestID:           rec.Request.ID,
		DecisionID:          won.DecisionID,
		DispatchID:          "dispatch-unique-1",
		EnforcerAttestation: f.attest(t, "e-la-done-retry", enforcer, time.Hour),
		Status:              db.StatusExecuted,
		ExitCode:            &zero,
		DurationMs:          &dur,
		OutcomeSummary:      "removed single-use.txt once",
	})
	if err != nil {
		t.Fatalf("idempotent outcome retry failed: %v", err)
	}
	if !retried.Recovered || retried.Permitted || retried.PermitReplayable ||
		!retried.ResolvedAt.Equal(*committed.ResolvedAt) || retried.DecisionDigest != committed.DecisionDigest {
		t.Fatalf("recovered outcome differed from original: orig=%+v retry=%+v", committed, retried)
	}
	journalAfter, err := f.database.ReadRequestEvents(context.Background(), f.project, "", 100)
	if err != nil || !reflect.DeepEqual(journalBefore, journalAfter) {
		t.Fatalf("idempotent retry emitted journal events: before=%d after=%d err=%v", len(journalBefore.Events), len(journalAfter.Events), err)
	}

	// Conflicting outcome retry MUST fail closed.
	one := 1
	if _, err := svc.RecordOutcome(context.Background(), HostAttestedOutcomeOptions{
		Mode:                db.ApprovalModeHostAttested,
		RequestID:           rec.Request.ID,
		DecisionID:          won.DecisionID,
		DispatchID:          "dispatch-unique-1",
		EnforcerAttestation: f.attest(t, "e-la-conflict", enforcer, time.Hour),
		Status:              db.StatusExecutionFailed,
		ExitCode:            &one,
		DurationMs:          &dur,
		OutcomeSummary:      "different outcome",
	}); !errors.Is(err, db.ErrOutcomeConflict) {
		t.Fatalf("conflicting outcome retry was accepted: %v", err)
	}

	// ClaimDecision after terminal completion STILL fails with ErrApprovalAlreadyConsumed.
	if replay, err := svc.ClaimDecision(context.Background(), HostAttestedClaimOptions{
		Mode:                db.ApprovalModeHostAttested,
		RequestID:           rec.Request.ID,
		DispatchID:          "dispatch-post-terminal",
		EnforcerAttestation: f.attest(t, "e-la-post", enforcer, time.Hour),
		LiveEffect:          effect,
		ExpectedCommandHash: cmdSpec.Hash,
	}); !errors.Is(err, db.ErrApprovalAlreadyConsumed) || replay != nil {
		t.Fatalf("post-terminal ClaimDecision replayed permission: %+v err=%v", replay, err)
	}
}

// Acceptance Test 3 (Concurrency Races under -race):
// Race expiry, a later objection, and repeated/concurrent execution against the
// final approval across independent DB connections. Require a single attributable
// decision, an explicit recoverable result, and ZERO replay of consumed permission.
func TestHostAttested_RaceExpiryObjectionAndConcurrentClaims(t *testing.T) {
	proposer := db.PrincipalChain{{ID: "principal/alice", Role: db.PrincipalRoleAuthority}}
	reviewer1 := db.PrincipalChain{{ID: "principal/bob", Role: db.PrincipalRoleAuthority}}
	reviewer2 := db.PrincipalChain{{ID: "principal/carol", Role: db.PrincipalRoleAuthority}}
	enforcer := db.PrincipalChain{{ID: "host/enforcer", Role: db.PrincipalRoleAuthority}}

	t.Run("concurrent_repeated_claims_single_winner_and_concurrent_outcome_recovery", func(t *testing.T) {
		f := newHostTestFixture(t)
		db2, err := db.Open(f.dbPath)
		if err != nil {
			t.Fatal(err)
		}
		defer db2.Close()

		svc1, err := NewHostAttestedService(f.database, f.verifier, WithHostClock(f.clock))
		if err != nil {
			t.Fatal(err)
		}
		svc2, err := NewHostAttestedService(db2, f.verifier, WithHostClock(f.clock))
		if err != nil {
			t.Fatal(err)
		}
		services := []*HostAttestedService{svc1, svc2}

		targetPath := filepath.Join(f.project, "race-claim.txt")
		if err := os.WriteFile(targetPath, []byte("race"), 0600); err != nil {
			t.Fatal(err)
		}
		now := time.Now().UTC()
		f.setNow(now)
		cmdSpec, effect, _ := buildFileEffect(t, f.project, "rm -f race-claim.txt", targetPath, "pol-race", "fs.unlink", nil)
		rec, err := svc1.CreateRequest(context.Background(), HostAttestedRequestOptions{
			Mode:                db.ApprovalModeHostAttested,
			ProjectPath:         f.project,
			Command:             "rm -f race-claim.txt",
			Cwd:                 f.project,
			MinApprovals:        1,
			Justification:       db.Justification{Reason: "concurrent claim race"},
			ProposerAttestation: f.attest(t, "p-rc", proposer, time.Hour),
			Effect:              effect,
			StrictExpiresAt:     now.Add(5 * time.Minute),
		})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := svc1.SubmitReview(context.Background(), HostAttestedReviewOptions{
			Mode:                db.ApprovalModeHostAttested,
			RequestID:           rec.Request.ID,
			ReviewerAttestation: f.attest(t, "r-rc", reviewer1, time.Hour),
			Decision:            db.DecisionApprove,
		}); err != nil {
			t.Fatal(err)
		}

		const workers = 16
		start := make(chan struct{})
		type claimOutcome struct {
			decision *db.HostApprovalDecision
			err      error
		}
		results := make(chan claimOutcome, workers)
		var effectsRun atomic.Int64
		var wg sync.WaitGroup
		for i := 0; i < workers; i++ {
			wg.Add(1)
			// Intentionally mix duplicate and distinct dispatch IDs.
			dispatchID := fmt.Sprintf("dispatch-%d", i%4)
			att := f.attest(t, fmt.Sprintf("e-rc-%d", i), enforcer, time.Hour)
			svc := services[i%2]
			go func(svc *HostAttestedService, dispatchID string, att db.HostPrincipalAttestation) {
				defer wg.Done()
				<-start
				d, err := svc.ClaimDecision(context.Background(), HostAttestedClaimOptions{
					Mode:                db.ApprovalModeHostAttested,
					RequestID:           rec.Request.ID,
					DispatchID:          dispatchID,
					EnforcerAttestation: att,
					LiveEffect:          effect,
					ExpectedCommandHash: cmdSpec.Hash,
				})
				if err == nil && d != nil && d.Permitted {
					effectsRun.Add(1)
				}
				results <- claimOutcome{d, err}
			}(svc, dispatchID, att)
		}
		close(start)
		wg.Wait()
		close(results)

		var winner *db.HostApprovalDecision
		wins := 0
		for res := range results {
			if res.err == nil {
				wins++
				winner = res.decision
			} else if !errors.Is(res.err, db.ErrApprovalAlreadyConsumed) {
				t.Errorf("unexpected claim loser error: %v", res.err)
			}
		}
		if wins != 1 || effectsRun.Load() != 1 || winner == nil {
			t.Fatalf("expected exactly 1 winning claim and 1 effect, got wins=%d effects=%d", wins, effectsRun.Load())
		}

		// Concurrent identical RecordOutcome calls across two DB connections converge on one receipt.
		zero := 0
		dur := int64(19)
		recStart := make(chan struct{})
		recResults := make(chan claimOutcome, 4)
		for i := 0; i < 4; i++ {
			wg.Add(1)
			att := f.attest(t, fmt.Sprintf("e-done-%d", i), enforcer, time.Hour)
			svc := services[i%2]
			go func(svc *HostAttestedService, att db.HostPrincipalAttestation) {
				defer wg.Done()
				<-recStart
				d, err := svc.RecordOutcome(context.Background(), HostAttestedOutcomeOptions{
					Mode:                db.ApprovalModeHostAttested,
					RequestID:           rec.Request.ID,
					DecisionID:          winner.DecisionID,
					DispatchID:          winner.DispatchID,
					EnforcerAttestation: att,
					Status:              db.StatusExecuted,
					ExitCode:            &zero,
					DurationMs:          &dur,
					OutcomeSummary:      "single effect committed",
				})
				recResults <- claimOutcome{d, err}
			}(svc, att)
		}
		close(recStart)
		wg.Wait()
		close(recResults)

		var canonicalResolved time.Time
		freshCount, recoveredCount := 0, 0
		for res := range recResults {
			if res.err != nil {
				t.Fatalf("concurrent identical RecordOutcome failed: %v", res.err)
			}
			if res.decision.Permitted || res.decision.PermitReplayable || res.decision.ResolvedAt == nil {
				t.Fatalf("outcome receipt must never be replayable: %+v", res.decision)
			}
			if canonicalResolved.IsZero() {
				canonicalResolved = *res.decision.ResolvedAt
			} else if !canonicalResolved.Equal(*res.decision.ResolvedAt) {
				t.Fatalf("concurrent outcome recovery produced distinct timestamps: %v vs %v", canonicalResolved, *res.decision.ResolvedAt)
			}
			if res.decision.Recovered {
				recoveredCount++
			} else {
				freshCount++
			}
		}
		if freshCount != 1 || recoveredCount != 3 {
			t.Fatalf("expected 1 fresh commit + 3 recovered receipts, got fresh=%d recovered=%d", freshCount, recoveredCount)
		}
	})

	t.Run("race_late_objection_and_expiry_against_concurrent_claims", func(t *testing.T) {
		f := newHostTestFixture(t)
		db2, err := db.Open(f.dbPath)
		if err != nil {
			t.Fatal(err)
		}
		defer db2.Close()

		svc1, err := NewHostAttestedService(f.database, f.verifier, WithHostClock(f.clock))
		if err != nil {
			t.Fatal(err)
		}
		svc2, err := NewHostAttestedService(db2, f.verifier, WithHostClock(f.clock))
		if err != nil {
			t.Fatal(err)
		}

		targetPath := filepath.Join(f.project, "race-veto.txt")
		if err := os.WriteFile(targetPath, []byte("race-veto"), 0600); err != nil {
			t.Fatal(err)
		}

		for round := 0; round < 10; round++ {
			now := f.advance(time.Minute)
			cmdSpec, effect, _ := buildFileEffect(t, f.project, "rm -f race-veto.txt", targetPath, "pol-race", "fs.unlink", nil)
			// Alternate tight expiry races (driven concurrently by an expiry
			// advancer goroutine after setup completes) with generous windows
			// so expiry, objection, and claim races execute without setup flakes.
			window := 5 * time.Second
			raceExpiry := round%2 == 1
			rec, err := svc1.CreateRequest(context.Background(), HostAttestedRequestOptions{
				Mode:                db.ApprovalModeHostAttested,
				ProjectPath:         f.project,
				Command:             "rm -f race-veto.txt",
				Cwd:                 f.project,
				MinApprovals:        1,
				Justification:       db.Justification{Reason: fmt.Sprintf("race round %d", round)},
				ProposerAttestation: f.attest(t, fmt.Sprintf("p-rnd-%d", round), proposer, time.Hour),
				Effect:              effect,
				StrictExpiresAt:     now.Add(window),
			})
			if err != nil {
				t.Fatal(err)
			}
			if _, err := svc1.SubmitReview(context.Background(), HostAttestedReviewOptions{
				Mode:                db.ApprovalModeHostAttested,
				RequestID:           rec.Request.ID,
				ReviewerAttestation: f.attest(t, fmt.Sprintf("r1-rnd-%d", round), reviewer1, time.Hour),
				Decision:            db.DecisionApprove,
			}); err != nil {
				t.Fatal(err)
			}

			start := make(chan struct{})
			var claimWins atomic.Int64
			var objectionWon atomic.Bool
			var winningDecisionMu sync.Mutex
			var winningDecision *db.HostApprovalDecision
			unexpectedErrs := make(chan error, 8)
			var wg sync.WaitGroup

			if raceExpiry {
				// Advance the shared host clock past strict expiry concurrently
				// with the contending objection and execution claim goroutines.
				wg.Add(1)
				go func() {
					defer wg.Done()
					<-start
					f.advance(window + time.Millisecond)
				}()
			}

			// Contending late objection.
			wg.Add(1)
			vetoAtt := f.attest(t, fmt.Sprintf("r2-rnd-%d", round), reviewer2, time.Hour)
			go func() {
				defer wg.Done()
				<-start
				out, err := svc2.SubmitReview(context.Background(), HostAttestedReviewOptions{
					Mode:                db.ApprovalModeHostAttested,
					RequestID:           rec.Request.ID,
					ReviewerAttestation: vetoAtt,
					Decision:            db.DecisionReject,
					Comments:            "racing objection",
				})
				if err == nil && out.Record.Request.Status == db.StatusRejected {
					objectionWon.Store(true)
				} else if err != nil &&
					!errors.Is(err, db.ErrApprovalAlreadyConsumed) &&
					!errors.Is(err, db.ErrReviewNotPending) &&
					!errors.Is(err, ErrApprovalExpired) &&
					!strings.Contains(err.Error(), "request has expired") {
					unexpectedErrs <- fmt.Errorf("round %d objection unexpected err: %w", round, err)
				}
			}()

			// Contending concurrent execution claims across both connections.
			for c := 0; c < 6; c++ {
				wg.Add(1)
				claimSvc := svc1
				if c%2 == 1 {
					claimSvc = svc2
				}
				enfAtt := f.attest(t, fmt.Sprintf("e-rnd-%d-%d", round, c), enforcer, time.Hour)
				dispID := fmt.Sprintf("disp-rnd-%d-%d", round, c)
				go func(claimSvc *HostAttestedService, enfAtt db.HostPrincipalAttestation, dispID string) {
					defer wg.Done()
					<-start
					d, err := claimSvc.ClaimDecision(context.Background(), HostAttestedClaimOptions{
						Mode:                db.ApprovalModeHostAttested,
						RequestID:           rec.Request.ID,
						DispatchID:          dispID,
						EnforcerAttestation: enfAtt,
						LiveEffect:          effect,
						ExpectedCommandHash: cmdSpec.Hash,
					})
					if err == nil && d != nil && d.Permitted {
						claimWins.Add(1)
						winningDecisionMu.Lock()
						winningDecision = d
						winningDecisionMu.Unlock()
					} else if err != nil &&
						!errors.Is(err, db.ErrApprovalAlreadyConsumed) &&
						!errors.Is(err, ErrApprovalExpired) &&
						!errors.Is(err, db.ErrInvalidTransition) {
						unexpectedErrs <- fmt.Errorf("round %d claim unexpected err: %w", round, err)
					}
				}(claimSvc, enfAtt, dispID)
			}

			close(start)
			wg.Wait()
			close(unexpectedErrs)
			for uerr := range unexpectedErrs {
				t.Fatal(uerr)
			}

			wins := claimWins.Load()
			if wins > 1 {
				t.Fatalf("round %d: multiple claims won: %d", round, wins)
			}
			if wins == 1 && objectionWon.Load() {
				t.Fatalf("round %d: BOTH late objection AND execution claim won!", round)
			}
			finalRec, err := svc1.GetRequest(rec.Request.ID)
			if err != nil {
				t.Fatal(err)
			}
			if wins == 1 {
				if finalRec.Request.Status != db.StatusExecuting {
					t.Fatalf("round %d: winning claim did not leave status executing: %s", round, finalRec.Request.Status)
				}
				if !winningDecision.DecidedAt.Before(winningDecision.ExpiresAt) {
					t.Fatalf("round %d: claim committed at/after strict expiry: decided=%v expires=%v",
						round, winningDecision.DecidedAt, winningDecision.ExpiresAt)
				}
				// Verify replay after race winner is impossible.
				if _, err := svc2.ClaimDecision(context.Background(), HostAttestedClaimOptions{
					Mode:                db.ApprovalModeHostAttested,
					RequestID:           rec.Request.ID,
					DispatchID:          "replay-after-race",
					EnforcerAttestation: f.attest(t, fmt.Sprintf("e-rep-%d", round), enforcer, time.Hour),
					LiveEffect:          effect,
					ExpectedCommandHash: cmdSpec.Hash,
				}); !errors.Is(err, db.ErrApprovalAlreadyConsumed) {
					t.Fatalf("round %d: post-race replay succeeded: %v", round, err)
				}
			} else if objectionWon.Load() {
				if finalRec.Request.Status != db.StatusRejected {
					t.Fatalf("round %d: winning objection did not leave status rejected: %s", round, finalRec.Request.Status)
				}
			}
		}
	})
}

// Acceptance Test 4:
// Verify ordinary advisory same-host workflows remain clearly distinguished and
// backward-compatible, and host-attested mandatory approvals can never be
// silently downgraded to advisory mode.
func TestHostAttested_AdvisorySameHostDistinguishedAndNoSilentDowngrade(t *testing.T) {
	f := newHostTestFixture(t, "host/sessiond")
	// Write a same_host project config for the ordinary advisory workflow.
	cfgPath := filepath.Join(f.project, ".slb", "config.toml")
	if err := config.WriteValue(cfgPath, "general.approval_policy", "same_host"); err != nil {
		t.Fatal(err)
	}
	// Untrusted local config MUST STILL refuse host_attested.
	badCfg := config.DefaultConfig()
	badCfg.General.ApprovalPolicy = string(db.ApprovalPolicyHostAttested)
	if err := config.Validate(badCfg); err == nil {
		t.Fatal("local config.Validate unexpectedly permitted host_attested")
	}

	// 1. Run a complete ordinary advisory same-host workflow end-to-end.
	reqSess := &db.Session{AgentName: "AdvisoryAuthor", Program: "claude-code", Model: "opus", ProjectPath: f.project}
	revSess := &db.Session{AgentName: "AdvisoryPeer", Program: "codex-cli", Model: "codex", ProjectPath: f.project}
	for _, s := range []*db.Session{reqSess, revSess} {
		if err := f.database.CreateSession(s); err != nil {
			t.Fatal(err)
		}
	}
	rcCfg := DefaultRequestCreatorConfig()
	rcCfg.ApprovalPolicy = db.ApprovalPolicySameHost
	rcCfg.EnableDryRun = false
	rcCfg.AgentMailEnabled = false
	creator := NewRequestCreator(f.database, NewRateLimiter(f.database, DefaultRateLimitConfig()), GetDefaultEngine(), rcCfg)
	created, err := creator.CreateRequest(CreateRequestOptions{
		SessionID:     reqSess.ID,
		Command:       "echo advisory-same-host-ok",
		Cwd:           f.project,
		ProjectPath:   f.project,
		Justification: Justification{Reason: "ordinary advisory same-host review"},
	})
	if err != nil || created.Request == nil {
		t.Fatalf("advisory same-host request creation failed: %+v %v", created, err)
	}
	if created.Request.ApprovalPolicy != db.ApprovalPolicySameHost ||
		created.Request.ApprovalPolicy.Mode() != db.ApprovalModeAdvisorySameHost {
		t.Fatalf("advisory request missing explicit mode marker: policy=%q mode=%q",
			created.Request.ApprovalPolicy, created.Request.ApprovalPolicy.Mode())
	}

	reviewSvc := NewReviewService(f.database, ReviewConfig{
		ApprovalPolicy:     db.ApprovalPolicySameHost,
		ConfigPath:         cfgPath,
		ConflictResolution: ConflictAnyRejectionBlocks,
		ApprovalTTL:        10 * time.Minute,
	})
	revRes, err := reviewSvc.SubmitReview(ReviewOptions{
		SessionID:  revSess.ID,
		SessionKey: revSess.SessionKey,
		RequestID:  created.Request.ID,
		Decision:   db.DecisionApprove,
		Comments:   "advisory check ok",
	})
	if err != nil || revRes.Review.Assurance != db.AssuranceSameHost || revRes.RequestStatus != db.StatusApproved {
		t.Fatalf("advisory same-host review failed: %+v %v", revRes, err)
	}

	engine, err := LoadCommandPolicy(f.database, config.LoadOptions{ProjectDir: f.project, ConfigPath: cfgPath})
	if err != nil {
		t.Fatal(err)
	}
	executor := NewExecutor(f.database, engine)
	execRes, err := executor.ExecuteApprovedRequest(context.Background(), ExecuteOptions{
		RequestID:      created.Request.ID,
		SessionID:      reqSess.ID,
		LogDir:         filepath.Join(f.project, ".slb", "logs"),
		SuppressOutput: true,
	})
	if err != nil || execRes.ExitCode != 0 || execRes.Request.Execution == nil ||
		execRes.Request.Execution.Assurance != db.AssuranceSameHost ||
		execRes.Request.Execution.ApprovalPolicy != db.ApprovalPolicySameHost {
		t.Fatalf("advisory same-host execution failed or mislabeled: %+v %v", execRes, err)
	}

	// 2. Run a host-attested request in the SAME project DB and verify strict mode separation.
	hostSvc := f.newService(t)
	targetPath := filepath.Join(f.project, "mandatory.txt")
	if err := os.WriteFile(targetPath, []byte("mandatory"), 0600); err != nil {
		t.Fatal(err)
	}
	_, effect, _ := buildFileEffect(t, f.project, "rm -f mandatory.txt", targetPath, "pol-strict-1", "fs.unlink", nil)
	proposer := db.PrincipalChain{{ID: "host/sessiond", Role: db.PrincipalRoleNeutralProvisioner}, {ID: "principal/alice", Role: db.PrincipalRoleAuthority}}
	reviewer := db.PrincipalChain{{ID: "host/sessiond", Role: db.PrincipalRoleNeutralProvisioner}, {ID: "principal/bob", Role: db.PrincipalRoleAuthority}}
	enforcer := db.PrincipalChain{{ID: "host/enforcer", Role: db.PrincipalRoleAuthority}}

	// Attempting to opt in with advisory mode or empty mode MUST fail closed.
	for _, badMode := range []db.ApprovalMode{"", db.ApprovalModeAdvisorySameHost, db.ApprovalModeUnattestedLocal} {
		if _, err := hostSvc.CreateRequest(context.Background(), HostAttestedRequestOptions{
			Mode:                badMode,
			ProjectPath:         f.project,
			Command:             "rm -f mandatory.txt",
			Cwd:                 f.project,
			MinApprovals:        1,
			Justification:       db.Justification{Reason: "must not downgrade"},
			ProposerAttestation: f.attest(t, "p-bad-"+string(badMode), proposer, time.Hour),
			Effect:              effect,
			StrictExpiresAt:     f.clock().Add(10 * time.Minute),
		}); err == nil {
			t.Fatalf("HostAttestedService accepted mode %q", badMode)
		}
	}

	// Attempting to submit host-attested review against the advisory same-host request MUST fail.
	if _, err := hostSvc.SubmitReview(context.Background(), HostAttestedReviewOptions{
		Mode:                db.ApprovalModeHostAttested,
		RequestID:           created.Request.ID,
		ReviewerAttestation: f.attest(t, "r-cross-mode", reviewer, time.Hour),
		Decision:            db.DecisionApprove,
	}); !errors.Is(err, db.ErrModeDowngradeForbidden) {
		t.Fatalf("host-attested service accepted advisory same_host request: %v", err)
	}

	// Create and approve a real host-attested mandatory request.
	hostRec, err := hostSvc.CreateRequest(context.Background(), HostAttestedRequestOptions{
		Mode:                db.ApprovalModeHostAttested,
		ProjectPath:         f.project,
		Command:             "rm -f mandatory.txt",
		Cwd:                 f.project,
		MinApprovals:        1,
		Justification:       db.Justification{Reason: "mandatory host-attested delete"},
		ProposerAttestation: f.attest(t, "p-mand", proposer, time.Hour),
		Effect:              effect,
		StrictExpiresAt:     f.clock().Add(10 * time.Minute),
	})
	if err != nil {
		t.Fatal(err)
	}
	if hostRec.Mode != db.ApprovalModeHostAttested ||
		hostRec.Request.ApprovalPolicy != db.ApprovalPolicyHostAttested ||
		hostRec.Request.ApprovalPolicy.Mode() != db.ApprovalModeHostAttested {
		t.Fatalf("host-attested request missing explicit mode marker: %+v", hostRec)
	}

	// Legacy RequestCreator, ReviewService, CanReview, Executor, CanExecute MUST ALL fail closed
	// on host_attested requests (zero silent downgrade to advisory!).
	hostCfg := DefaultRequestCreatorConfig()
	hostCfg.ApprovalPolicy = db.ApprovalPolicyHostAttested
	hostCfg.EnableDryRun = false
	hostCfg.AgentMailEnabled = false
	if _, err := NewRequestCreator(f.database, NewRateLimiter(f.database, DefaultRateLimitConfig()), GetDefaultEngine(), hostCfg).CreateRequest(CreateRequestOptions{
		SessionID: reqSess.ID, Command: "rm -f mandatory.txt", Cwd: f.project, ProjectPath: f.project,
		Justification: Justification{Reason: "unattested attempt"},
	}); !errors.Is(err, db.ErrHostAttestationRequired) {
		t.Fatalf("legacy RequestCreator created host_attested request: %v", err)
	}
	if ok, reason := reviewSvc.CanReview(revSess.ID, hostRec.Request.ID, db.DecisionApprove); ok || !strings.Contains(reason, "host-attested") {
		t.Fatalf("advisory CanReview permitted host_attested request: ok=%v reason=%q", ok, reason)
	}
	if _, err := reviewSvc.SubmitReview(ReviewOptions{
		SessionID: revSess.ID, SessionKey: revSess.SessionKey, RequestID: hostRec.Request.ID, Decision: db.DecisionApprove,
	}); !errors.Is(err, db.ErrHostAttestationRequired) {
		t.Fatalf("advisory ReviewService approved host_attested request: %v", err)
	}

	// Approve properly via host-attested service.
	if _, err := hostSvc.SubmitReview(context.Background(), HostAttestedReviewOptions{
		Mode:                db.ApprovalModeHostAttested,
		RequestID:           hostRec.Request.ID,
		ReviewerAttestation: f.attest(t, "r-mand", reviewer, time.Hour),
		Decision:            db.DecisionApprove,
	}); err != nil {
		t.Fatal(err)
	}

	// Legacy Executor and CanExecute MUST STILL refuse the approved host_attested request!
	if ok, reason := executor.CanExecute(hostRec.Request.ID); ok || !strings.Contains(reason, "host-attested") {
		t.Fatalf("local Executor.CanExecute permitted host_attested request: ok=%v reason=%q", ok, reason)
	}
	if _, err := executor.ExecuteApprovedRequest(context.Background(), ExecuteOptions{
		RequestID: hostRec.Request.ID, SessionID: reqSess.ID, LogDir: filepath.Join(f.project, ".slb", "logs"),
	}); !errors.Is(err, db.ErrHostAttestationRequired) || !errors.Is(err, db.ErrModeDowngradeForbidden) {
		t.Fatalf("local Executor executed host_attested request: %v", err)
	}

	// Host-attested ClaimDecision succeeds with distinct mode & assurance.
	decision, err := hostSvc.ClaimDecision(context.Background(), HostAttestedClaimOptions{
		Mode:                db.ApprovalModeHostAttested,
		RequestID:           hostRec.Request.ID,
		DispatchID:          "dispatch-mand-1",
		EnforcerAttestation: f.attest(t, "e-mand", enforcer, time.Hour),
		LiveEffect:          effect,
	})
	if err != nil || !decision.Permitted || decision.Mode != db.ApprovalModeHostAttested ||
		decision.ApprovalPolicy != db.ApprovalPolicyHostAttested || decision.Assurance != db.AssuranceHostAttested {
		t.Fatalf("host-attested ClaimDecision returned wrong metadata: %+v err=%v", decision, err)
	}

	// Request journal preserves distinct policy and assurance labels for both workflows.
	page, err := f.database.ReadRequestEvents(context.Background(), f.project, "", 200)
	if err != nil {
		t.Fatal(err)
	}
	sawAdvisoryExec, sawHostExec := false, false
	for _, ev := range page.Events {
		if ev.RequestID == created.Request.ID && ev.State.ExecutionAssurance == db.AssuranceSameHost && ev.State.ApprovalPolicy == db.ApprovalPolicySameHost {
			sawAdvisoryExec = true
		}
		if ev.RequestID == hostRec.Request.ID && ev.State.ExecutionAssurance == db.AssuranceHostAttested && ev.State.ApprovalPolicy == db.ApprovalPolicyHostAttested {
			sawHostExec = true
		}
	}
	if !sawAdvisoryExec || !sawHostExec {
		t.Fatalf("journal failed to distinguish advisory same_host and host_attested executions: advisory=%v host=%v", sawAdvisoryExec, sawHostExec)
	}
}
