//go:build unix

package execpipe

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

const holderMarker = "SLB_TEST_EXECPIPE_HOLDER_MARKER"

func groupCommand(ctx context.Context, script string, args ...string) *exec.Cmd {
	command := exec.CommandContext(ctx, "/bin/sh", append([]string{"-c", script, "sh"}, args...)...)
	command.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	return command
}

// lateWriter stands in for a reader this process schedules late: its first
// write returns only after delay. It has no ReadFrom, so a copy cannot bypass
// that delay.
type lateWriter struct {
	delay  time.Duration
	once   sync.Once
	buffer bytes.Buffer
}

func (w *lateWriter) Write(data []byte) (int, error) {
	w.once.Do(func() { time.Sleep(w.delay) })
	return w.buffer.Write(data)
}

func (w *lateWriter) String() string { return w.buffer.String() }

// A finished command keeps all of its output and succeeds however late this
// process gets to read it; os/exec with a WaitDelay shorter than that gap
// failed it with ErrWaitDelay.
func TestRunKeepsOutputForLateReader(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	command := groupCommand(ctx, `printf 'tree %s\n' "$(cat)"; printf warning >&2`)
	stdout := &lateWriter{delay: 1500 * time.Millisecond}
	var stderr bytes.Buffer
	if err := Run(ctx, command, []byte("abc"), stdout, &stderr); err != nil {
		t.Fatalf("late reader failed a finished command: %v", err)
	}
	if stdout.String() != "tree abc\n" || stderr.String() != "warning" {
		t.Fatalf("output lost: stdout %q, stderr %q", stdout.String(), stderr.String())
	}
}

func TestRunReturnsExitStatusWithOutput(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	var stdout, stderr bytes.Buffer
	err := Run(ctx, groupCommand(ctx, `printf out; printf err >&2; exit 7`), nil, &stdout, &stderr)
	var exitErr *exec.ExitError
	if !errors.As(err, &exitErr) || exitErr.ExitCode() != 7 {
		t.Fatalf("exit status lost: %v", err)
	}
	if stdout.String() != "out" || stderr.String() != "err" {
		t.Fatalf("output lost: stdout %q, stderr %q", stdout.String(), stderr.String())
	}
}

// A process the command left running with its output open is reported at once,
// with the output written before the command exited, instead of being waited
// for.
func TestRunReportsDescendantHoldingOutput(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	command := groupCommand(ctx, `printf before; sleep 30 &`)
	var stdout bytes.Buffer
	started := time.Now()
	err := Run(ctx, command, nil, &stdout, io.Discard)
	elapsed := time.Since(started)
	// The sleep is in the command's group, which this test started.
	_ = syscall.Kill(-command.Process.Pid, syscall.SIGKILL)
	if !errors.Is(err, exec.ErrWaitDelay) {
		t.Fatalf("descendant holding the output was not reported: %v", err)
	}
	if stdout.String() != "before" {
		t.Fatalf("output lost: %q", stdout.String())
	}
	if elapsed > 15*time.Second {
		t.Fatalf("waited %v for the descendant", elapsed)
	}
}

var errSink = errors.New("sink refused output")

type failingWriter struct{}

func (failingWriter) Write([]byte) (int, error) { return 0, errSink }

// An output sink that fails (a size budget, say) fails the command and stops
// it from writing more, rather than being ignored or leaving the command
// blocked on a full pipe.
func TestRunReportsSinkWriteError(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	command := groupCommand(ctx, `dd if=/dev/zero bs=65536 count=64 2>/dev/null`)
	started := time.Now()
	err := Run(ctx, command, nil, failingWriter{}, io.Discard)
	if !errors.Is(err, errSink) {
		t.Fatalf("sink error lost: %v", err)
	}
	if elapsed := time.Since(started); elapsed > 15*time.Second {
		t.Fatalf("command was left writing to a pipe nobody read for %v", elapsed)
	}
}

// A command that would not lead its own process group is refused before it
// starts.
func TestRunRequiresOwnProcessGroup(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	for name, attr := range map[string]*syscall.SysProcAttr{
		"none":         nil,
		"shared group": {Setpgid: true, Pgid: syscall.Getpgrp()},
	} {
		marker := filepath.Join(t.TempDir(), "ran")
		command := exec.CommandContext(ctx, "/bin/sh", "-c", `: > "$1"`, "sh", marker)
		command.SysProcAttr = attr
		if err := Run(ctx, command, nil, io.Discard, io.Discard); !errors.Is(err, errNoProcessGroup) {
			t.Fatalf("%s: not refused: %v", name, err)
		}
		if _, err := os.Stat(marker); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("%s: command ran: %v", name, err)
		}
	}
}

// A process outside the command's process group that still holds its output,
// as a child this program is forking at the same moment does until its exec,
// neither fails nor delays a command that has finished.
func TestRunIgnoresHolderOutsideProcessGroup(t *testing.T) {
	marker := filepath.Join(t.TempDir(), "holder")
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	command := groupCommand(ctx, `"$SLB_TEST_HELPER" -test.run='^TestHolderOutsideGroupHelper$' &
i=0
while [ ! -s "$`+holderMarker+`" ] && [ $i -lt 1200 ]; do sleep 0.05; i=$((i+1)); done
printf done`)
	command.Env = append(os.Environ(), "SLB_TEST_HELPER="+os.Args[0], holderMarker+"="+marker)
	var stdout, stderr bytes.Buffer
	err := Run(ctx, command, nil, &stdout, &stderr)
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
	if err != nil || stdout.String() != "done" {
		t.Fatalf("holder outside the group failed the command: %v, stdout %q", err, stdout.String())
	}
	if waited := returned.Sub(info.ModTime()); waited > 15*time.Second {
		t.Fatalf("command waited %v for a process outside its group", waited)
	}
}

// TestHolderOutsideGroupHelper is the holder process for the test above: it
// leaves the command's process group, records its PID, and keeps its
// inherited copy of the command's output open.
func TestHolderOutsideGroupHelper(t *testing.T) {
	marker := os.Getenv(holderMarker)
	if marker == "" {
		t.Skip("helper process for TestRunIgnoresHolderOutsideProcessGroup")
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

// serialWriter records whether two of its writes ever ran at once.
type serialWriter struct {
	mu      sync.Mutex
	active  int
	overlap bool
	buffer  bytes.Buffer
}

func (w *serialWriter) Write(data []byte) (int, error) {
	w.mu.Lock()
	w.active++
	w.overlap = w.overlap || w.active > 1
	w.mu.Unlock()
	time.Sleep(5 * time.Millisecond)
	w.mu.Lock()
	defer w.mu.Unlock()
	w.active--
	return w.buffer.Write(data)
}

// One writer for stdout and stderr gets the output in the order the command
// wrote it, one write at a time, as os/exec gives it.
func TestRunSharesOnePipeForOneWriter(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	command := groupCommand(ctx, `for i in 1 2 3 4 5 6 7 8; do echo "out$i"; echo "err$i" >&2; done`)
	output := &serialWriter{}
	if err := Run(ctx, command, nil, output, output); err != nil {
		t.Fatal(err)
	}
	var want strings.Builder
	for i := 1; i <= 8; i++ {
		want.WriteString("out" + strconv.Itoa(i) + "\nerr" + strconv.Itoa(i) + "\n")
	}
	if output.buffer.String() != want.String() || output.overlap {
		t.Fatalf("output %q (overlapping writes: %v), want %q", output.buffer.String(), output.overlap, want.String())
	}
}

// writerFunc cannot be compared: == between two of them panics at run time.
type writerFunc func([]byte) (int, error)

func (write writerFunc) Write(data []byte) (int, error) { return write(data) }

// Writers that cannot be compared are different writers, as os/exec treats
// them, so each keeps its own output.
func TestRunTreatsUncomparableWritersAsDifferent(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	command := groupCommand(ctx, `printf out; printf err >&2`)
	var stdout, stderr bytes.Buffer
	err := Run(ctx, command, nil, writerFunc(stdout.Write), writerFunc(stderr.Write))
	if err != nil || stdout.String() != "out" || stderr.String() != "err" {
		t.Fatalf("err %v, stdout %q, stderr %q", err, stdout.String(), stderr.String())
	}
}

func foregroundCommand(ctx context.Context, script string) *exec.Cmd {
	return exec.CommandContext(ctx, "/bin/sh", "-c", script)
}

// A command in this process's group also keeps its output and success when
// it is read later than its WaitDelay.
func TestStartForegroundKeepsOutputForLateReader(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	command := foregroundCommand(ctx, `printf 'tree %s\n' "$(cat)"; printf warning >&2`)
	command.WaitDelay = 200 * time.Millisecond
	stdout := &lateWriter{delay: 1500 * time.Millisecond}
	var stderr bytes.Buffer
	process, err := StartForeground(ctx, command, []byte("abc"), stdout, &stderr)
	if err != nil {
		t.Fatal(err)
	}
	if err := process.Wait(); err != nil {
		t.Fatalf("late reader failed a finished command: %v", err)
	}
	if stdout.String() != "tree abc\n" || stderr.String() != "warning" {
		t.Fatalf("output lost: stdout %q, stderr %q", stdout.String(), stderr.String())
	}
}

// Output a descendant still writes after the command exits is read while it
// arrives within WaitDelay, as os/exec reads it.
func TestStartForegroundReadsHeldOutputWithinWaitDelay(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	command := foregroundCommand(ctx, `printf before; (sleep 0.3; printf after) &`)
	command.WaitDelay = 20 * time.Second
	var stdout, stderr bytes.Buffer
	process, err := StartForeground(ctx, command, nil, &stdout, &stderr)
	if err != nil {
		t.Fatal(err)
	}
	if err := process.Wait(); err != nil || stdout.String() != "beforeafter" {
		t.Fatalf("held output within WaitDelay: %v, stdout %q", err, stdout.String())
	}
}

// Output held open past WaitDelay is reported as ErrWaitDelay once the delay
// ends, with everything the command wrote before it exited.
func TestStartForegroundReportsOutputHeldPastWaitDelay(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	command := foregroundCommand(ctx, `printf before; (sleep 5; printf late) &`)
	command.WaitDelay = 300 * time.Millisecond
	var stdout, stderr bytes.Buffer
	started := time.Now()
	process, err := StartForeground(ctx, command, nil, &stdout, &stderr)
	if err != nil {
		t.Fatal(err)
	}
	err = process.Wait()
	if !errors.Is(err, exec.ErrWaitDelay) || stdout.String() != "before" {
		t.Fatalf("held output past WaitDelay: %v, stdout %q", err, stdout.String())
	}
	if elapsed := time.Since(started); elapsed > 4*time.Second {
		t.Fatalf("waited %s for output held past a 300ms WaitDelay", elapsed)
	}
}

// With no WaitDelay, output held after the command exits is read to end of
// file, even once ctx is done, as os/exec reads it.
func TestStartForegroundWithoutWaitDelayReadsToEndOfFile(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	command := exec.Command("/bin/sh", "-c", `printf before; (sleep 0.3; printf after) &`)
	var stdout, stderr bytes.Buffer
	process, err := StartForeground(ctx, command, nil, &stdout, &stderr)
	if err != nil {
		t.Fatal(err)
	}
	if err := process.Wait(); err != nil || stdout.String() != "beforeafter" {
		t.Fatalf("held output without WaitDelay: %v, stdout %q", err, stdout.String())
	}
}
