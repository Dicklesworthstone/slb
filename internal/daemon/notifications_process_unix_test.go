//go:build unix

package daemon

import (
	"context"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

const notifierHolderMarker = "SLB_TEST_NOTIFIER_HOLDER_MARKER"

// A notification helper that exited 0 has delivered its alert, even when a
// process it started outside its process group still holds its output open.
// Read through os/exec's WaitDelay that was "exec: WaitDelay expired before
// I/O complete", and the alert was sent again.
func TestRunNoOutputIgnoresHolderOutsideProcessGroup(t *testing.T) {
	directory := t.TempDir()
	marker := filepath.Join(directory, "holder")
	helper := filepath.Join(directory, "notifier")
	script := `#!/bin/sh
"$SLB_TEST_HELPER" -test.run='^TestNotifierHolderOutsideGroupHelper$' &
i=0
while [ ! -s "$` + notifierHolderMarker + `" ] && [ $i -lt 1200 ]; do sleep 0.05; i=$((i+1)); done
exit 0
`
	if err := os.WriteFile(helper, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("SLB_TEST_HELPER", os.Args[0])
	t.Setenv(notifierHolderMarker, marker)

	// The holder is this test binary, which can take longer than a real
	// helper's five seconds to start on a busy host.
	err := runNoOutputWithin(context.Background(), time.Minute, helper)

	content, readErr := os.ReadFile(marker)
	if readErr != nil {
		t.Fatalf("holder never started: %v (helper: %v)", readErr, err)
	}
	if pid, convErr := strconv.Atoi(strings.TrimSpace(string(content))); convErr == nil && pid > 0 {
		// The holder sleeps far longer than this test needs; it is ours to stop.
		defer func() { _ = syscall.Kill(pid, syscall.SIGKILL) }()
	}
	if err != nil {
		t.Fatalf("a helper that exited 0 was reported failed: %v", err)
	}
}

// TestNotifierHolderOutsideGroupHelper is the holder process for the test
// above: it leaves the helper's process group, records its PID, and keeps its
// inherited copy of the helper's output open.
func TestNotifierHolderOutsideGroupHelper(t *testing.T) {
	marker := os.Getenv(notifierHolderMarker)
	if marker == "" {
		t.Skip("helper process for TestRunNoOutputIgnoresHolderOutsideProcessGroup")
	}
	if err := syscall.Setpgid(0, 0); err != nil {
		os.Exit(2)
	}
	if err := os.WriteFile(marker, []byte(strconv.Itoa(os.Getpid())), 0600); err != nil {
		os.Exit(3)
	}
	time.Sleep(time.Minute)
	os.Exit(0)
}
