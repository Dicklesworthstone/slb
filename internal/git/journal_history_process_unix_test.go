//go:build unix

package git

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

const historyGitHolderMarker = "SLB_TEST_HISTORY_GIT_HOLDER_MARKER"

// A process outside Git's process group that still holds Git's output, as a
// child this program is forking at the same moment does until its exec,
// neither fails nor delays a Git command that has finished.
func TestRunHistoryGitProcessIgnoresHolderOutsideGitGroup(t *testing.T) {
	marker := filepath.Join(t.TempDir(), "holder")
	program := filepath.Join(t.TempDir(), "git-fixture")
	script := "#!/bin/sh\n" +
		"\"$SLB_TEST_HELPER\" -test.run='^TestHistoryGitPipeHolderHelper$' &\n" +
		"i=0\n" +
		"while [ ! -s \"$" + historyGitHolderMarker + "\" ] && [ $i -lt 1200 ]; do sleep 0.05; i=$((i+1)); done\n" +
		"printf done\n"
	if err := os.WriteFile(program, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	command := exec.CommandContext(ctx, program)
	command.Env = append(os.Environ(), "SLB_TEST_HELPER="+os.Args[0], historyGitHolderMarker+"="+marker)
	configureHistoryGitProcess(command)
	var stdout, stderr bytes.Buffer
	heldOpen, err := runHistoryGitProcess(ctx, command, nil, &stdout, &stderr)
	returned := time.Now()

	content, readErr := os.ReadFile(marker)
	if readErr != nil {
		t.Fatalf("holder never started: %v (stderr %q)", readErr, stderr.String())
	}
	if pid, convErr := strconv.Atoi(strings.TrimSpace(string(content))); convErr == nil && pid > 0 {
		// The holder sleeps far longer than this test needs; it is ours to stop.
		defer func() { _ = syscall.Kill(pid, syscall.SIGKILL) }()
	}
	info, statErr := os.Stat(marker)
	if statErr != nil {
		t.Fatal(statErr)
	}
	if err != nil || heldOpen || stdout.String() != "done" {
		t.Fatalf("holder outside Git's group failed the command: held open %v, %v, stdout %q", heldOpen, err, stdout.String())
	}
	if waited := returned.Sub(info.ModTime()); waited > 15*time.Second {
		t.Fatalf("command waited %v for a process outside Git's group", waited)
	}
}

// TestHistoryGitPipeHolderHelper is the holder process for the test above: it
// leaves Git's process group, records its PID, and keeps its inherited copy of
// Git's output open.
func TestHistoryGitPipeHolderHelper(t *testing.T) {
	marker := os.Getenv(historyGitHolderMarker)
	if marker == "" {
		t.Skip("helper process for TestRunHistoryGitProcessIgnoresHolderOutsideGitGroup")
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
