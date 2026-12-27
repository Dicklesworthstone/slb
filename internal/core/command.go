// Package core implements command execution and hash computation.
package core

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"strings"
	"time"

	"github.com/Dicklesworthstone/slb/internal/db"
	"github.com/Dicklesworthstone/slb/internal/execpipe"
	"golang.org/x/term"
)

// CommandResult holds the result of running a command.
type CommandResult struct {
	// ExitCode is the command's exit code (-1 when terminated by a signal).
	ExitCode int
	// Output is bounded combined stdout/stderr, with an explicit truncation
	// notice when needed. The execution log and live stream remain complete.
	Output string
	// Duration is the execution time.
	Duration time.Duration
}

// ConfigureNoninteractiveCommandCancellation gives CommandContext callers the
// same ordinary process-group cancellation as command execution on Unix, and
// direct-child cancellation elsewhere. Call the returned cleanup on failure.
// This manages process lifetimes; it does not contain deliberate group escapes.
func ConfigureNoninteractiveCommandCancellation(cmd *exec.Cmd) func() error {
	return configureCommandCancellation(cmd, false)
}

// RunCommand executes a command and captures output to both terminal and log file.
// The command runs in the current shell environment, inheriting all env vars.
// Once a process starts, its result is returned even on cancellation or I/O error.
// A non-zero child exit status is not itself a Go error.
func RunCommand(ctx context.Context, spec *db.CommandSpec, logPath string, stream io.Writer) (*CommandResult, error) {
	return runCommand(ctx, spec, logPath, stream, nil)
}

// RunCommandWithStartObserver runs the same command lifecycle as RunCommand,
// while allowing a durable supervisor to record the actual child PID. The
// observer runs after process start; its failure cancels and reaps the child,
// but cannot undo side effects already performed before that failure.
func RunCommandWithStartObserver(ctx context.Context, spec *db.CommandSpec, logPath string, stream io.Writer, onStarted func(int) error) (*CommandResult, error) {
	if onStarted == nil {
		return nil, errors.New("command startup observer is required")
	}
	return runCommand(ctx, spec, logPath, stream, onStarted)
}

// onStarted is for a supervising caller, after os/exec successfully starts the
// command. A failed acknowledgment cancels and reaps the command; it cannot
// undo side effects already performed before the acknowledgment was lost.
func runCommand(ctx context.Context, spec *db.CommandSpec, logPath string, stream io.Writer, onStarted func(int) error) (*CommandResult, error) {
	if spec == nil {
		return nil, fmt.Errorf("command specification is required")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	// Keep the caller alive long enough to reap the child and persist its
	// outcome when a terminal interrupt or supervisor termination arrives.
	ctx, stopSignals := signal.NotifyContext(ctx, commandSignals()...)
	defer stopSignals()
	ctx, cancelCommand := context.WithCancel(ctx)
	defer cancelCommand()
	startTime := time.Now()

	// Open log file for writing.
	var logFile *os.File
	if logPath != "" {
		var err error
		logFile, err = os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0600)
		if err != nil {
			return nil, fmt.Errorf("opening log file: %w", err)
		}
		defer logFile.Close()

		// Header and footer lines are best effort: a failed log write must not
		// change the command's result.
		_, _ = fmt.Fprintf(logFile, "=== SLB Command Execution ===\n")
		_, _ = fmt.Fprintf(logFile, "Time: %s\n", startTime.Format(time.RFC3339))
		_, _ = fmt.Fprintf(logFile, "Command: %s\n", spec.Raw)
		_, _ = fmt.Fprintf(logFile, "CWD: %s\n", spec.Cwd)
		_, _ = fmt.Fprintf(logFile, "Shell: %v\n", spec.Shell)
		_, _ = fmt.Fprintf(logFile, "Hash: %s\n", spec.Hash)
		_, _ = fmt.Fprintf(logFile, "=============================\n\n")
	}

	var cmd *exec.Cmd
	if spec.Shell {
		shell := os.Getenv("SHELL")
		if shell == "" {
			shell = "/bin/sh"
		}
		cmd = exec.CommandContext(ctx, shell, "-c", spec.Raw)
	} else if len(spec.Argv) > 0 {
		cmd = exec.CommandContext(ctx, spec.Argv[0], spec.Argv[1:]...)
	} else {
		parts := strings.Fields(spec.Raw)
		if len(parts) == 0 {
			return nil, fmt.Errorf("empty command")
		}
		cmd = exec.CommandContext(ctx, parts[0], parts[1:]...)
	}

	if spec.Cwd != "" {
		cmd.Dir = spec.Cwd
	}
	cmd.Env = os.Environ()

	// A descendant can inherit an output pipe after the direct child exits or
	// is killed. In its own process group, execpipe reports such a descendant
	// as soon as the command exits; an interactive command keeps the
	// terminal's group, and there WaitDelay bounds how long that descendant's
	// output is read. Descendants deliberately escaping their process group
	// may still survive.
	cmd.WaitDelay = time.Second

	outputBuf := &outputCapture{limit: maxCapturedOutputBytes}
	writers := []io.Writer{outputBuf}
	if stream != nil {
		writers = append(writers, stream)
	}
	if logFile != nil {
		writers = append(writers, logFile)
	}
	multiWriter := io.MultiWriter(writers...)
	cmd.Stdin = os.Stdin
	interactive := term.IsTerminal(int(os.Stdin.Fd()))
	stopGroup := configureCommandCancellation(cmd, interactive)
	// execpipe reads the output itself, so a command that finished is not
	// failed because this process read its output late (on a busy host, or
	// behind a slow reader of the stream). Stdout and stderr share one pipe.
	start := execpipe.Start
	if stopGroup == nil {
		// No process group of its own: interactive, or not Unix.
		start = execpipe.StartForeground
	}

	// Record the child PID as soon as it starts so an orphaned child remains
	// traceable if the caller is killed before the footer is written.
	process, err := start(ctx, cmd, nil, multiWriter, multiWriter)
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, ctxErr
		}
		return nil, fmt.Errorf("starting command: %w", err)
	}
	var startErr error
	if logFile != nil {
		_, startErr = fmt.Fprintf(logFile, "[started pid=%d]\n", cmd.Process.Pid)
		if startErr == nil && onStarted != nil {
			startErr = logFile.Sync()
		}
	}
	if startErr == nil && onStarted != nil {
		startErr = ctx.Err()
		if startErr == nil {
			startErr = onStarted(cmd.Process.Pid)
		}
	}
	if startErr != nil {
		cancelCommand()
	}
	err = process.Wait()
	// Stop remaining group members on failure, including a shell that exits
	// while a background child keeps our output pipe open. Wait may report
	// ExitError instead of ErrWaitDelay when both failures occur.
	var stopErr error
	if stopGroup != nil && err != nil {
		stopErr = stopGroup()
		if errors.Is(stopErr, os.ErrProcessDone) {
			stopErr = nil
		}
	}
	result := &CommandResult{
		ExitCode: cmd.ProcessState.ExitCode(),
		Output:   outputBuf.String(),
		Duration: time.Since(startTime),
	}

	// CommandContext commonly reports a killed process as *exec.ExitError.
	// Check cancellation before accepting that as an ordinary non-zero exit.
	// Do not turn a successful Wait into a failure due to a late cancellation.
	if err != nil {
		var exitErr *exec.ExitError
		switch {
		case ctx.Err() != nil:
			err = ctx.Err()
		case errors.As(err, &exitErr):
			err = nil
		default:
			err = fmt.Errorf("waiting for command: %w", err)
		}
	}
	if stopErr != nil {
		err = errors.Join(err, fmt.Errorf("stopping command process group: %w", stopErr))
	}
	if startErr != nil {
		err = errors.Join(err, fmt.Errorf("acknowledging command startup: %w", startErr))
	}

	if logFile != nil {
		_, _ = fmt.Fprintf(logFile, "\n=============================\n")
		_, _ = fmt.Fprintf(logFile, "Exit Code: %d\n", result.ExitCode)
		_, _ = fmt.Fprintf(logFile, "Duration: %s\n", result.Duration)
		if err != nil {
			_, _ = fmt.Fprintf(logFile, "Error: %v\n", err)
		}
		_, _ = fmt.Fprintf(logFile, "Completed: %s\n", time.Now().Format(time.RFC3339))
	}

	return result, err
}
