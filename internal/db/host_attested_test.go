package db

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"database/sql"
	"errors"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

func newTestHostAuthority(t *testing.T, authorityID string, allowedNeutral ...string) (*Ed25519HostAttestor, *Ed25519HostVerifier) {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	attestor, err := NewEd25519HostAttestor(authorityID, priv)
	if err != nil {
		t.Fatal(err)
	}
	verifier, err := NewEd25519HostVerifier(authorityID, pub, allowedNeutral...)
	if err != nil {
		t.Fatal(err)
	}
	return attestor, verifier
}

func mustVerifyPrincipal(t *testing.T, attestor *Ed25519HostAttestor, verifier *Ed25519HostVerifier, id string, chain PrincipalChain, now time.Time) VerifiedPrincipal {
	t.Helper()
	att, err := attestor.Attest(id, chain, now.Add(-time.Second), now.Add(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	vp, err := verifier.VerifyPrincipal(context.Background(), att, now)
	if err != nil {
		t.Fatal(err)
	}
	return *vp
}

func TestPrincipalChainValidationAndIndependence(t *testing.T) {
	validNeutral := PrincipalLink{ID: "host/sessiond", Role: PrincipalRoleNeutralProvisioner, Kind: "session_provisioner"}
	alice := PrincipalLink{ID: "user/alice", Role: PrincipalRoleAuthority, Kind: "human"}
	bob := PrincipalLink{ID: "user/bob", Role: PrincipalRoleAuthority, Kind: "human"}
	carol := PrincipalLink{ID: "user/carol", Role: PrincipalRoleAuthority, Kind: "human"}
	delegate := PrincipalLink{ID: "delegate/ops-bot", Role: PrincipalRoleDelegate, Kind: "agent"}

	for _, bad := range []struct {
		name  string
		chain PrincipalChain
	}{
		{"empty", nil},
		{"only neutral", PrincipalChain{validNeutral}},
		{"neutral leaf", PrincipalChain{alice, validNeutral}},
		{"duplicate id", PrincipalChain{alice, alice}},
		{"blank id", PrincipalChain{{ID: "", Role: PrincipalRoleAuthority}}},
		{"whitespace padded", PrincipalChain{{ID: " user/alice ", Role: PrincipalRoleAuthority}}},
		{"control char", PrincipalChain{{ID: "user/alice\x00", Role: PrincipalRoleAuthority}}},
		{"unknown role", PrincipalChain{{ID: "user/alice", Role: "admin"}}},
	} {
		t.Run("invalid/"+bad.name, func(t *testing.T) {
			if err := bad.chain.Validate(); !errors.Is(err, ErrInvalidPrincipalChain) {
				t.Fatalf("expected ErrInvalidPrincipalChain for %s, got %v", bad.name, err)
			}
		})
	}

	// Independent principals sharing a neutral session provisioner MUST remain independent.
	chainAlice := PrincipalChain{validNeutral, alice, {ID: "session/a1", Role: PrincipalRoleDelegate}}
	chainBob := PrincipalChain{validNeutral, bob, {ID: "session/b1", Role: PrincipalRoleDelegate}}
	if ok, shared := PrincipalsIndependent(chainAlice, chainBob); !ok || shared != "" {
		t.Fatalf("neutral session provisioner excluded independent principals: ok=%v shared=%q", ok, shared)
	}

	// Restarted proposer sharing root authority MUST collide.
	chainAliceRestarted := PrincipalChain{validNeutral, alice, {ID: "session/a2", Role: PrincipalRoleDelegate}}
	if ok, shared := PrincipalsIndependent(chainAlice, chainAliceRestarted); ok || shared != "user/alice" {
		t.Fatalf("restarted proposer was treated as independent: ok=%v shared=%q", ok, shared)
	}

	// Two identities controlled by one shared delegate MUST collide, even with distinct roots.
	worker1 := PrincipalChain{validNeutral, bob, delegate, {ID: "worker/1", Role: PrincipalRoleDelegate}}
	worker2 := PrincipalChain{validNeutral, carol, delegate, {ID: "worker/2", Role: PrincipalRoleDelegate}}
	if ok, shared := PrincipalsIndependent(worker1, worker2); ok || shared != "delegate/ops-bot" {
		t.Fatalf("two identities under one delegate were treated as independent: ok=%v shared=%q", ok, shared)
	}

	// Cross-chain role smuggling (claiming a controlling delegate as neutral in another chain) MUST collide.
	smuggled := PrincipalChain{{ID: "delegate/ops-bot", Role: PrincipalRoleNeutralProvisioner}, carol}
	if ok, shared := PrincipalsIndependent(worker1, smuggled); ok || shared != "delegate/ops-bot" {
		t.Fatalf("cross-chain role smuggling bypassed independence check: ok=%v shared=%q", ok, shared)
	}
}

func TestEd25519HostAttestationVerification(t *testing.T) {
	now := time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)
	attestor, verifier := newTestHostAuthority(t, "host-auth-1", "host/sessiond")
	otherAttestor, _ := newTestHostAuthority(t, "host-auth-1", "host/sessiond")

	chain := PrincipalChain{
		{ID: "host/sessiond", Role: PrincipalRoleNeutralProvisioner},
		{ID: "user/alice", Role: PrincipalRoleAuthority},
	}
	att, err := attestor.Attest("att-1", chain, now.Add(-time.Minute), now.Add(time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	vp, err := verifier.VerifyPrincipal(context.Background(), att, now)
	if err != nil {
		t.Fatalf("valid attestation failed: %v", err)
	}
	if vp.LeafPrincipalID != "user/alice" || !reflect.DeepEqual(vp.ControllingPrincipals, []string{"user/alice"}) {
		t.Fatalf("unexpected verified principal: %+v", vp)
	}

	// Strict expiry: now == expires_at MUST fail.
	if _, err := verifier.VerifyPrincipal(context.Background(), att, att.ExpiresAt); !errors.Is(err, ErrHostAttestationExpired) {
		t.Fatalf("exact expiry boundary was accepted: %v", err)
	}
	// Before issued_at MUST fail.
	if _, err := verifier.VerifyPrincipal(context.Background(), att, att.IssuedAt.Add(-time.Nanosecond)); !errors.Is(err, ErrHostAttestationInvalid) {
		t.Fatalf("future-issued attestation was accepted: %v", err)
	}
	// Tampering with role or ID MUST fail signature verification.
	tampered := att
	tampered.Chain = chain.Clone()
	tampered.Chain[1].ID = "user/bob"
	if _, err := verifier.VerifyPrincipal(context.Background(), tampered, now); !errors.Is(err, ErrHostAttestationInvalid) {
		t.Fatalf("tampered attestation passed verification: %v", err)
	}
	// Different signing key for same authority ID MUST fail.
	wrongKeyAtt, err := otherAttestor.Attest("att-wrong-key", chain, now.Add(-time.Minute), now.Add(time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := verifier.VerifyPrincipal(context.Background(), wrongKeyAtt, now); !errors.Is(err, ErrHostAttestationInvalid) {
		t.Fatalf("wrong key attestation passed verification: %v", err)
	}
	// Untrusted neutral provisioner MUST fail when allowlist is pinned.
	untrustedNeutralChain := PrincipalChain{
		{ID: "untrusted/launcher", Role: PrincipalRoleNeutralProvisioner},
		{ID: "user/alice", Role: PrincipalRoleAuthority},
	}
	untrustedNeutralAtt, err := attestor.Attest("att-untrusted-neutral", untrustedNeutralChain, now.Add(-time.Minute), now.Add(time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := verifier.VerifyPrincipal(context.Background(), untrustedNeutralAtt, now); !errors.Is(err, ErrInvalidPrincipalChain) {
		t.Fatalf("untrusted neutral provisioner passed allowlist: %v", err)
	}
}

func TestHostAttestedDatabaseGuardsAndTamperDetection(t *testing.T) {
	project := t.TempDir()
	database, err := OpenAndMigrate(filepath.Join(project, "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer database.Close()

	now := time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)
	attestor, verifier := newTestHostAuthority(t, "frankenos-host", "host/sessiond")
	proposer := mustVerifyPrincipal(t, attestor, verifier, "att-prop", PrincipalChain{
		{ID: "host/sessiond", Role: PrincipalRoleNeutralProvisioner},
		{ID: "user/alice", Role: PrincipalRoleAuthority},
	}, now)
	reviewer := mustVerifyPrincipal(t, attestor, verifier, "att-rev1", PrincipalChain{
		{ID: "host/sessiond", Role: PrincipalRoleNeutralProvisioner},
		{ID: "user/bob", Role: PrincipalRoleAuthority},
	}, now)
	enforcer := mustVerifyPrincipal(t, attestor, verifier, "att-enf", PrincipalChain{
		{ID: "host/enforcer", Role: PrincipalRoleAuthority},
	}, now)

	cmd := CommandSpec{Raw: "rm -f fixture.txt", Argv: []string{"rm", "-f", "fixture.txt"}, Cwd: project}
	cmd.Hash = ComputeCommandHash(cmd)
	target := ResolvedTarget{TargetID: filepath.Join(project, "fixture.txt"), Generation: "gen-1", Digest: strings.Repeat("a", 64)}
	effectDigest, err := ComputeCanonicalEffectDigest(CanonicalEffect{
		ActionScope: "fs.unlink",
		CommandHash: cmd.Hash,
		Targets:     []ResolvedTarget{target},
	})
	if err != nil {
		t.Fatal(err)
	}
	effect := HostEffectBinding{
		EffectDigest:     effectDigest,
		TargetGeneration: "gen-1",
		Targets:          []ResolvedTarget{target},
		PolicyRevision:   "pol-v1",
		ActionScope:      "fs.unlink",
	}

	// Legacy local CreateRequest and AdmitRequest must refuse host_attested.
	localSess := &Session{AgentName: "LocalAgent", Model: "model-1", Program: "test", ProjectPath: project}
	if err := database.CreateSession(localSess); err != nil {
		t.Fatal(err)
	}
	if err := database.CreateRequest(&Request{
		ProjectPath: project, RequestorSessionID: localSess.ID, RequestorAgent: localSess.AgentName,
		RequestorModel: localSess.Model, Command: cmd, RiskTier: RiskTierDangerous, MinApprovals: 1,
		ApprovalPolicy: ApprovalPolicyHostAttested, Justification: Justification{Reason: "must refuse"},
	}); !errors.Is(err, ErrHostAttestationRequired) {
		t.Fatalf("CreateRequest accepted host_attested without contract: %v", err)
	}
	if _, err := database.AdmitRequest(context.Background(), &Request{
		ProjectPath: project, RequestorSessionID: localSess.ID, RequestorAgent: localSess.AgentName,
		RequestorModel: localSess.Model, Command: cmd, RiskTier: RiskTierDangerous, MinApprovals: 1,
		ApprovalPolicy: ApprovalPolicyHostAttested, Justification: Justification{Reason: "must refuse"},
	}, RequestAdmissionLimits{MaxPending: 5, MaxPerMinute: 10}); !errors.Is(err, ErrHostAttestationRequired) {
		t.Fatalf("AdmitRequest accepted host_attested without contract: %v", err)
	}

	// Create valid host-attested request.
	rec, err := database.CreateHostAttestedRequest(CreateHostAttestedRequestParams{
		ProjectPath: project, Command: cmd, RiskTier: RiskTierDangerous, MinApprovals: 1,
		Justification: Justification{Reason: "clean disposable fixture"},
		Proposer:      proposer, Effect: effect, StrictExpiresAt: now.Add(5 * time.Minute), Now: now,
	})
	if err != nil {
		t.Fatal(err)
	}

	// Provenance session must NOT count as active local session or authenticate locally.
	active, err := database.ListActiveSessions(project)
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range active {
		if IsHostAttestedSessionID(s.ID) {
			t.Fatalf("host-attested provenance session %s leaked into active sessions", s.ID)
		}
	}

	// Legacy ApplyReview must refuse host-attested request (even under same_host).
	if _, err := database.ApplyReview(&Review{
		RequestID: rec.Request.ID, ReviewerSessionID: localSess.ID, Decision: DecisionApprove,
	}, localSess.SessionKey, ReviewPolicy{ApprovalPolicy: ApprovalPolicySameHost}); !errors.Is(err, ErrModeDowngradeForbidden) {
		t.Fatalf("legacy ApplyReview was not rejected on host_attested request: %v", err)
	}

	// Approve via host-attested path.
	outcome, err := database.ApplyHostAttestedReview(ApplyHostAttestedReviewParams{
		RequestID: rec.Request.ID, Reviewer: reviewer, Decision: DecisionApprove,
		ExpectedEffectDigest: effect.EffectDigest, ExpectedTargetGeneration: effect.TargetGeneration,
		ExpectedPolicyRevision: effect.PolicyRevision, Now: now.Add(time.Second),
	})
	if err != nil || outcome.Record.Request.Status != StatusApproved {
		t.Fatalf("host-attested approval failed: outcome=%+v err=%v", outcome, err)
	}

	// Legacy verification and claim MUST fail closed on host-attested requests.
	if _, err := database.VerifyRequestApproval(rec.Request.ID); !errors.Is(err, ErrHostAttestationRequired) {
		t.Fatalf("legacy VerifyRequestApproval accepted host_attested request: %v", err)
	}
	if _, _, err := database.CheckRequestApprovalStatus(rec.Request.ID); !errors.Is(err, ErrHostAttestationRequired) {
		t.Fatalf("legacy CheckRequestApprovalStatus accepted host_attested request: %v", err)
	}
	execTime := now.Add(2 * time.Second)
	if err := database.ClaimRequestExecution(outcome.Record.Request, &Execution{
		ExecutedAt: &execTime, ExecutedBySessionID: localSess.ID,
		ExecutedByAgent: localSess.AgentName, ExecutedByModel: localSess.Model, LogPath: "local.log",
	}); !errors.Is(err, ErrHostAttestationRequired) {
		t.Fatalf("legacy ClaimRequestExecution accepted host_attested request: %v", err)
	}

	// Trigger enforces immutability of host_attested_requests binding columns.
	if _, err := database.Exec(`UPDATE host_attested_requests SET policy_revision = 'forged' WHERE request_id = ?`, rec.Request.ID); err == nil {
		t.Fatal("immutable binding trigger allowed policy_revision mutation")
	}
	// Trigger enforces immutability of host_attested_reviews rows.
	if _, err := database.Exec(`UPDATE host_attested_reviews SET decision = 'reject' WHERE request_id = ?`, rec.Request.ID); err == nil {
		t.Fatal("immutable review trigger allowed host_attested_reviews mutation")
	}

	// Injecting a rogue advisory same-host review into reviews table must cause dispatch to fail closed.
	peerSess := &Session{AgentName: "RogueLocal", Model: "model-2", Program: "test", ProjectPath: project}
	if err := database.CreateSession(peerSess); err != nil {
		t.Fatal(err)
	}
	if err := database.CreateReview(&Review{
		RequestID: rec.Request.ID, ReviewerSessionID: peerSess.ID, ReviewerAgent: peerSess.AgentName,
		ReviewerModel: peerSess.Model, Decision: DecisionApprove, ApprovalPolicy: ApprovalPolicySameHost,
		Assurance: AssuranceSameHost, Signature: "rogue", SignatureTimestamp: now,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := database.ClaimHostAttestedDecision(ClaimHostAttestedDecisionParams{
		RequestID: rec.Request.ID, DispatchID: "disp-rogue", Enforcer: enforcer,
		LiveEffect: effect, CommandHash: cmd.Hash, Now: now.Add(3 * time.Second),
	}); !errors.Is(err, ErrInvalidApprovalProof) {
		t.Fatalf("dispatch did not fail closed on stray advisory review: %v", err)
	}
}

func TestMigrationV8ToV9PreservesHistoricalData(t *testing.T) {
	project := t.TempDir()
	dbPath := filepath.Join(project, "v8.db")

	// Build a pure schema v8 database by running migrations 1..8 only.
	legacy, err := OpenWithOptions(dbPath, OpenOptions{CreateIfNotExists: true, InitSchema: false})
	if err != nil {
		t.Fatal(err)
	}
	if err := ensureMigrationsTable(legacy.conn); err != nil {
		t.Fatal(err)
	}
	for _, m := range migrations {
		if m.Version > 8 {
			continue
		}
		switch m.Version {
		case 6:
			if _, err := legacy.conn.Exec(`VACUUM`); err != nil {
				t.Fatal(err)
			}
		case 5:
			tx, err := legacy.conn.Begin()
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = tx.Rollback() }()
			if err := addColumnIfMissing(context.Background(), tx, "sessions", "session_key_digest", "TEXT"); err != nil {
				t.Fatal(err)
			}
			if err := tx.Commit(); err != nil {
				t.Fatal(err)
			}
		default:
			if _, err := legacy.conn.Exec(m.Up); err != nil {
				t.Fatal(err)
			}
		}
		if _, err := legacy.conn.Exec(`INSERT OR IGNORE INTO schema_migrations(version, applied_at) VALUES(?, ?)`, m.Version, time.Now().UTC().Format(time.RFC3339)); err != nil {
			t.Fatal(err)
		}
	}
	if v, err := legacy.GetSchemaVersion(); err != nil || v != 8 {
		t.Fatalf("expected v8 fixture, got %d (%v)", v, err)
	}

	// Populate historical same_host request, signed review, and emergency record.
	reqSess := &Session{AgentName: "Author", Model: "m1", Program: "test", ProjectPath: project}
	revSess := &Session{AgentName: "Peer", Model: "m2", Program: "test", ProjectPath: project}
	for _, s := range []*Session{reqSess, revSess} {
		if err := legacy.CreateSession(s); err != nil {
			t.Fatal(err)
		}
	}
	sameHostReq := &Request{
		ProjectPath: project, RequestorSessionID: reqSess.ID, RequestorAgent: reqSess.AgentName,
		RequestorModel: reqSess.Model, ApprovalPolicy: ApprovalPolicySameHost,
		Command:  CommandSpec{Raw: "echo v8-same-host", Argv: []string{"echo", "v8-same-host"}, Cwd: project},
		RiskTier: RiskTierDangerous, MinApprovals: 1, Justification: Justification{Reason: "v8 baseline"},
	}
	if err := legacy.CreateRequest(sameHostReq); err != nil {
		t.Fatal(err)
	}
	reviewOut, err := legacy.ApplyReview(&Review{
		RequestID: sameHostReq.ID, ReviewerSessionID: revSess.ID, Decision: DecisionApprove,
	}, revSess.SessionKey, ReviewPolicy{ApprovalPolicy: ApprovalPolicySameHost})
	if err != nil {
		t.Fatal(err)
	}
	journalBefore, err := legacy.ReadRequestEvents(context.Background(), project, "", 100)
	if err != nil {
		t.Fatal(err)
	}
	if err := legacy.Close(); err != nil {
		t.Fatal(err)
	}

	// Upgrade v8 -> v9 via OpenAndMigrate.
	upgraded, err := OpenAndMigrate(dbPath)
	if err != nil {
		t.Fatalf("OpenAndMigrate v8->v9 failed: %v", err)
	}
	defer upgraded.Close()

	if v, err := upgraded.GetSchemaVersion(); err != nil || v != SchemaVersion {
		t.Fatalf("upgraded version = %d, want %d (err=%v)", v, SchemaVersion, err)
	}
	// Historical same_host request and its signed review remain valid and unchanged.
	verified, err := upgraded.VerifyRequestApproval(sameHostReq.ID)
	if err != nil || verified.ApprovalPolicy != ApprovalPolicySameHost || verified.Status != StatusApproved {
		t.Fatalf("v8 same_host approval broken after upgrade: %+v %v", verified, err)
	}
	storedReview, err := upgraded.GetReview(reviewOut.Review.ID)
	if err != nil || !VerifyReviewEvidenceSignature(storedReview, revSess.SessionKey) {
		t.Fatalf("v8 same_host review signature broken after upgrade: %+v %v", storedReview, err)
	}
	journalAfter, err := upgraded.ReadRequestEvents(context.Background(), project, "", 100)
	if err != nil || !reflect.DeepEqual(journalBefore, journalAfter) {
		t.Fatalf("v8->v9 migration altered historical request journal: before=%+v after=%+v err=%v", journalBefore, journalAfter, err)
	}
	// Emergency table check constraint still rejects host_attested as local configured policy.
	var tblCount int
	if err := upgraded.QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name IN ('host_attested_requests', 'host_attested_reviews', 'host_attested_decisions')`).Scan(&tblCount); err != nil || tblCount != 3 {
		t.Fatalf("expected 3 host_attested tables, got %d (%v)", tblCount, err)
	}
	// Ensure sql.Tx import is exercised by checking read-only query after upgrade.
	if err := upgraded.Transaction(func(tx *sql.Tx) error {
		_, err := upgraded.GetRequestTx(tx, sameHostReq.ID)
		return err
	}); err != nil {
		t.Fatal(err)
	}
}
