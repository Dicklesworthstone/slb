package core

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/Dicklesworthstone/slb/internal/db"
	"github.com/Dicklesworthstone/slb/internal/testutil"
)

func cautionAdmissionCreator(t *testing.T, rollbackCapture bool) (*RequestCreator, *db.DB, *db.Session, string) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("POSIX shell commands")
	}
	project := filepath.Join(t.TempDir(), "project")
	if err := os.MkdirAll(project, 0o755); err != nil {
		t.Fatal(err)
	}
	database := testutil.NewTestDB(t)
	session := testutil.MakeSession(t, database, testutil.SessionWithProject(project))
	options := DefaultRequestCreatorConfig()
	options.EnableDryRun = false
	options.AgentMailEnabled = false
	options.RollbackCapture = rollbackCapture
	return NewRequestCreator(database, nil, nil, options), database, session, project
}

func countRequests(t *testing.T, database *db.DB) int {
	t.Helper()
	var n int
	if err := database.QueryRow(`SELECT COUNT(*) FROM requests`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// A CAUTION command the CAUTION timer never approves (a segment no rule
// matches, an opaque part) gets the unmatched-command escalation, as a wholly
// unmatched command does, instead of CAUTION's quorum of zero (GH #37).
func TestCreateRequest_CautionTheTimerNeverApprovesNeedsAReview(t *testing.T) {
	creator, _, session, project := cautionAdmissionCreator(t, false)
	dangerous := creator.patternEngine.RequiredApprovals(RiskTierDangerous, -1)
	if dangerous < 1 {
		t.Fatalf("dangerous quorum %d: the test needs at least one review", dangerous)
	}
	// Both are the reporter's: a `cd` segment, and the `id -u` substitution.
	for _, command := range []string{"cd /tmp && rm gone.txt", "rm $(id -u).txt"} {
		spec := CommandSpec{Raw: command, Cwd: project, Shell: true}
		classified := creator.patternEngine.ClassifyCommandSpec(spec)
		if classified.Tier != RiskTierCaution || !classified.HasUnmatchedSegment {
			t.Fatalf("%q: classification %+v is not the reported CAUTION case", command, classified)
		}
		result, err := creator.CreateRequest(CreateRequestOptions{
			SessionID: session.ID, Command: command, Cwd: project, Shell: true,
			Justification: Justification{Reason: "fixture; never executed"},
		})
		if err != nil || result.Request == nil {
			t.Fatalf("%q: create request: %+v %v", command, result, err)
		}
		request := result.Request
		if request.RiskTier != RiskTierDangerous || request.MinApprovals != dangerous {
			t.Errorf("%q: stored tier %s with %d approvals, want dangerous with %d",
				command, request.RiskTier, request.MinApprovals, dangerous)
		}
		if result.Classification.MatchedPattern != "unmatched_default_escalation" {
			t.Errorf("%q: matched pattern %q, want unmatched_default_escalation", command, result.Classification.MatchedPattern)
		}
	}
}

// A CAUTION command the timer does approve keeps CAUTION and zero approvals.
func TestCreateRequest_CautionTheTimerApprovesKeepsItsQuorum(t *testing.T) {
	creator, _, session, project := cautionAdmissionCreator(t, false)
	for _, command := range []string{"rm a.txt && rm b.txt", "rm a.txt"} {
		result, err := creator.CreateRequest(CreateRequestOptions{
			SessionID: session.ID, Command: command, Cwd: project, Shell: true,
			Justification: Justification{Reason: "fixture; never executed"},
		})
		if err != nil || result.Request == nil {
			t.Fatalf("%q: create request: %+v %v", command, result, err)
		}
		if c := result.Classification; c.HasUnmatchedSegment || c.Opaque || c.ParseError {
			t.Fatalf("%q: classification %+v is not a plain CAUTION command", command, c)
		}
		if result.Request.RiskTier != RiskTierCaution || result.Request.MinApprovals != 0 {
			t.Errorf("%q: stored tier %s with %d approvals, want caution with 0",
				command, result.Request.RiskTier, result.Request.MinApprovals)
		}
	}
}

// With rollback capture on, a shell command capture refuses is refused at
// admission with capture's reason, before any request exists (GH #38).
func TestCreateRequest_RollbackCaptureRefusesWhatItCannotCaptureAtAdmission(t *testing.T) {
	creator, database, session, project := cautionAdmissionCreator(t, true)
	for _, command := range []string{"printf x > new.txt", "rm a.txt && rm b.txt", "cd /tmp && rm gone.txt"} {
		result, err := creator.CreateRequest(CreateRequestOptions{
			SessionID: session.ID, Command: command, Cwd: project, Shell: true,
			Justification: Justification{Reason: "fixture; never executed"},
		})
		if !errors.Is(err, ErrRollbackCaptureUnsupported) || result != nil {
			t.Fatalf("%q: got %+v %v, want ErrRollbackCaptureUnsupported", command, result, err)
		}
		if !strings.Contains(err.Error(), "single literal command") ||
			!strings.Contains(err.Error(), "general.enable_rollback_capture = false") {
			t.Errorf("%q: error %q does not give capture's reason and the setting", command, err)
		}
	}
	if n := countRequests(t, database); n != 0 {
		t.Fatalf("%d requests stored, want none", n)
	}

	// One literal command, argv without a shell, and a SAFE compound command
	// (which runs without capture) are admitted as before.
	for _, tc := range []struct {
		command string
		shell   bool
		skipped bool
	}{
		{"rm a.txt", true, false},
		{"rm a.txt", false, false},
		{"rm a.log && git stash", true, true},
	} {
		result, err := creator.CreateRequest(CreateRequestOptions{
			SessionID: session.ID, Command: tc.command, Cwd: project, Shell: tc.shell,
			Justification: Justification{Reason: "fixture; never executed"},
		})
		if err != nil || result == nil || result.Skipped != tc.skipped || (result.Request == nil) != tc.skipped {
			t.Fatalf("%q (shell %t): got %+v %v", tc.command, tc.shell, result, err)
		}
	}
}

// With rollback capture off nothing changes at admission.
func TestCreateRequest_WithoutRollbackCaptureCompoundCommandsAreAdmitted(t *testing.T) {
	creator, database, session, project := cautionAdmissionCreator(t, false)
	for _, command := range []string{"printf x > new.txt", "rm a.txt && rm b.txt"} {
		result, err := creator.CreateRequest(CreateRequestOptions{
			SessionID: session.ID, Command: command, Cwd: project, Shell: true,
			Justification: Justification{Reason: "fixture; never executed"},
		})
		if err != nil || result.Request == nil {
			t.Fatalf("%q: create request: %+v %v", command, result, err)
		}
	}
	if n := countRequests(t, database); n != 2 {
		t.Fatalf("%d requests stored, want 2", n)
	}
}
