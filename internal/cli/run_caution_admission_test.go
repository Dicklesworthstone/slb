package cli

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/Dicklesworthstone/slb/internal/config"
	"github.com/Dicklesworthstone/slb/internal/core"
	"github.com/Dicklesworthstone/slb/internal/db"
	"github.com/Dicklesworthstone/slb/internal/testutil"
)

func TestToRequestCreatorConfig_RollbackCapture(t *testing.T) {
	cfg := config.DefaultConfig()
	if !cfg.General.EnableRollbackCapture || !toRequestCreatorConfig(cfg).RollbackCapture {
		t.Fatal("the default configuration captures rollback state; admission must know")
	}
	cfg.General.EnableRollbackCapture = false
	if toRequestCreatorConfig(cfg).RollbackCapture {
		t.Fatal("rollback capture disabled, but admission would refuse for it")
	}
}

func runCautionAdmission(t *testing.T, projectConfig string, args ...string) (map[string]any, error, time.Duration) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("POSIX shell commands")
	}
	t.Setenv("HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	h := testutil.NewHarness(t)
	resetRunFlags()
	t.Cleanup(resetRunFlags)
	if projectConfig != "" {
		if err := os.WriteFile(filepath.Join(h.SLBDir, "config.toml"), []byte(projectConfig), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	sess := testutil.MakeSession(t, h.DB, testutil.WithProject(h.ProjectDir), testutil.WithAgent("TestAgent"))
	started := time.Now()
	stdout, err := executeCommandCapture(t, newTestRunCmd(h.DBPath),
		append([]string{"run"}, append(args, "-s", sess.ID, "-C", h.ProjectDir, "--reason", "test", "-j")...)...)
	elapsed := time.Since(started)
	var result map[string]any
	if jsonErr := json.Unmarshal([]byte(stdout), &result); jsonErr != nil {
		t.Fatalf("parse JSON: %v\nstdout: %s\nerr: %v", jsonErr, stdout, err)
	}
	var n int
	if scanErr := h.DB.QueryRow(`SELECT COUNT(*) FROM requests`).Scan(&n); scanErr != nil {
		t.Fatal(scanErr)
	}
	result["stored_requests"] = n
	return result, err, elapsed
}

// GH #38: with the default configuration `slb run "printf x > new.txt"` waited
// out the CAUTION delay, was approved, then failed at rollback capture. It is
// now refused at admission with capture's reason, and no request is stored.
func TestRunCommand_RollbackCaptureRefusesAtAdmission(t *testing.T) {
	result, err, elapsed := runCautionAdmission(t, "", "printf x > new.txt", "--timeout", "60")
	if !errors.Is(err, core.ErrRollbackCaptureUnsupported) {
		t.Fatalf("got error %v, want ErrRollbackCaptureUnsupported (result %+v)", err, result)
	}
	if result["code"] != "rollback_capture_unsupported" || result["created"] != false || result["stored_requests"] != 0 {
		t.Fatalf("admission response %+v", result)
	}
	if elapsed > 20*time.Second {
		t.Fatalf("refusal took %s: it must not wait out the CAUTION delay", elapsed)
	}
}

// GH #37: with rollback capture off, `cd /tmp && rm gone.txt` was stored as
// CAUTION with min_approvals 0 and then never auto-approved. It now asks for
// the dangerous quorum, as a wholly unmatched command does.
func TestRunCommand_CautionWithUnmatchedSegmentAsksForAReview(t *testing.T) {
	result, err, _ := runCautionAdmission(t, "[general]\nenable_rollback_capture = false\n",
		"cd /tmp && rm gone.txt", "--yield")
	if err != nil {
		t.Fatalf("run: %v (result %+v)", err, result)
	}
	approvals, _ := result["min_approvals"].(float64)
	if result["status"] != "pending" || result["tier"] != string(db.RiskTierDangerous) || approvals < 1 ||
		result["stored_requests"] != 1 {
		t.Fatalf("admission response %+v: want a pending dangerous request asking for a review", result)
	}
}
