// Package execpipe runs a command and collects its output without a timer
// deciding when that output is complete.
package execpipe

import (
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"time"
)

// Run starts command, writes input to its stdin when input is not empty,
// copies its stdout and stderr to the given writers, and waits for it to exit.
// It sets command.Stdout and command.Stderr, and leaves command.Stdin alone
// when input is empty. When stdout and stderr are the same writer (equal as
// os/exec compares them), the command gets one pipe for both, so its output
// keeps its order and the writer is never called concurrently.
//
// The command writes into pipes Run reads itself, so Wait returns as soon as
// the command exits. Everything it wrote is then either read already or
// waiting in the pipe, so the readers empty the pipes without blocking and
// stop: no timer and no other process decides when a finished command's
// output is complete. When os/exec copies the output instead, it closes the
// pipes a fixed WaitDelay after exit. That failed finished commands on a busy
// host, both when this process got no CPU for longer than the delay and when
// a child this process was starting concurrently still held copies of the
// pipes, as every forked child does until its exec.
//
// On Unix the command must lead its own process group (SysProcAttr.Setpgid
// with Pgid 0). A pipe still held after the command exited counts only while
// a member of that group is alive, so a holder outside it, such as a sibling
// child before its exec, is not waited for. Elsewhere the readers cannot be
// told that the command exited; they read to end of file, for at most
// command.WaitDelay when it is set and otherwise until ctx is done.
//
// The error is the command's own (an *exec.ExitError, say), joined after the
// first error writing its output, if any. Failing both, it is
// exec.ErrWaitDelay if a process the command started still held its output
// open once it exited; what to do about that process is the caller's choice.
// The command should be made with exec.CommandContext(ctx, ...) so that ctx
// also stops it.
func Run(ctx context.Context, command *exec.Cmd, input []byte, stdout, stderr io.Writer) error {
	process, err := Start(ctx, command, input, stdout, stderr)
	if err != nil {
		return err
	}
	return process.Wait()
}

// Start does Run's work up to the command's start, for a caller that needs
// the started process (command.Process) before it waits; Wait does the rest.
func Start(ctx context.Context, command *exec.Cmd, input []byte, stdout, stderr io.Writer) (*Process, error) {
	if err := checkProcessGroup(command); err != nil {
		return nil, err
	}
	return start(ctx, command, input, stdout, stderr, true)
}

// StartForeground is Start for a command that must stay in this process's
// process group, such as an interactive one that keeps the terminal's
// foreground group. Its group cannot be told apart from this process's, so a
// pipe still held after it exits is read for up to command.WaitDelay, as
// os/exec does, and then reported as exec.ErrWaitDelay; with no WaitDelay it
// is read to end of file, as os/exec reads it. What the command wrote before it
// exited is still kept however late this process reads it.
func StartForeground(ctx context.Context, command *exec.Cmd, input []byte, stdout, stderr io.Writer) (*Process, error) {
	return start(ctx, command, input, stdout, stderr, false)
}

// Process is a command started by Start or StartForeground.
type Process struct {
	ctx       context.Context
	command   *exec.Cmd
	ownGroup  bool
	pipes     []*pipe
	inputPipe *os.File
}

func start(ctx context.Context, command *exec.Cmd, input []byte, stdout, stderr io.Writer, ownGroup bool) (*Process, error) {
	outRead, outWrite, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	pipes := []*pipe{{file: outRead, sink: stdout, drained: make(chan struct{})}}
	errWrite := outWrite
	if !sameWriter(stdout, stderr) {
		var errRead *os.File
		if errRead, errWrite, err = os.Pipe(); err != nil {
			closeFiles(outRead, outWrite)
			return nil, err
		}
		pipes = append(pipes, &pipe{file: errRead, sink: stderr, drained: make(chan struct{})})
	}
	var inRead, inWrite *os.File
	if len(input) > 0 {
		if inRead, inWrite, err = os.Pipe(); err != nil {
			closeFiles(outWrite, errWrite)
			closePipes(pipes)
			return nil, err
		}
		command.Stdin = inRead
	}
	command.Stdout, command.Stderr = outWrite, errWrite
	err = command.Start()
	// The child has its own copies; end of file arrives only once ours are closed.
	closeFiles(outWrite, errWrite, inRead)
	if err != nil {
		closePipes(pipes)
		closeFiles(inWrite)
		return nil, err
	}
	if inWrite != nil {
		go func() {
			// The command may exit without reading all of it; that write error is harmless.
			_, _ = inWrite.Write(input)
			_ = inWrite.Close()
		}()
	}
	for _, p := range pipes {
		go p.read()
	}
	return &Process{ctx: ctx, command: command, ownGroup: ownGroup, pipes: pipes, inputPipe: inWrite}, nil
}

// Wait waits for the command to exit and its output to be read, as Run does.
func (process *Process) Wait() error {
	command, pipes := process.command, process.pipes
	err := command.Wait()
	held := false
	switch {
	case process.ownGroup && signalExit(pipes, time.Now()):
	case !process.ownGroup && command.WaitDelay <= 0:
		// As os/exec does without a WaitDelay: read to end of file.
	case !process.ownGroup && signalExit(pipes, time.Now().Add(command.WaitDelay)):
	default:
		held = awaitReaders(process.ctx, command.WaitDelay, pipes)
	}
	for _, p := range pipes {
		<-p.drained
		held = held || p.held
	}
	closePipes(pipes)
	closeFiles(process.inputPipe)
	var writeErr error
	for _, p := range pipes {
		if writeErr == nil {
			writeErr = p.err
		}
	}
	switch {
	case writeErr != nil:
		return errors.Join(writeErr, err)
	case err != nil:
		return err
	case held && (!process.ownGroup || groupAlive(command)):
		return exec.ErrWaitDelay
	}
	return nil
}

// signalExit tells the readers to stop at the given time: once it passes, each
// empties its pipe without waiting and stops. It reports false where pipes
// have no read deadlines.
func signalExit(pipes []*pipe, at time.Time) bool {
	signalled := true
	for _, p := range pipes {
		signalled = setStop(p.file, at) && signalled
	}
	return signalled
}

// awaitReaders waits for readers that read to end of file, for at most delay
// when it is positive and otherwise until ctx is done. It reports whether it
// had to close the pipes under them.
func awaitReaders(ctx context.Context, delay time.Duration, pipes []*pipe) bool {
	var bound <-chan time.Time
	if delay > 0 {
		timer := time.NewTimer(delay)
		defer timer.Stop()
		bound = timer.C
	}
	for _, p := range pipes {
		select {
		case <-p.drained:
			continue
		case <-bound:
		case <-ctx.Done():
		}
		closePipes(pipes)
		return true
	}
	return false
}

// sameWriter reports whether a and b are the same writer, as os/exec decides
// whether stdout and stderr can share a pipe; writers of a type that cannot be
// compared are different.
func sameWriter(a, b io.Writer) (same bool) {
	defer func() {
		if recover() != nil {
			same = false
		}
	}()
	return a == b
}

type pipe struct {
	file    *os.File
	sink    io.Writer
	held    bool
	err     error
	drained chan struct{}
}

// read copies the pipe to its sink until end of file or, once told to stop,
// until the pipe is empty. held records that it was empty while a process
// still held its write end.
func (p *pipe) read() {
	defer close(p.drained)
	buffer := make([]byte, 32*1024)
	for {
		n, err := p.file.Read(buffer)
		if n > 0 && !p.write(buffer[:n]) {
			return
		}
		if errors.Is(err, os.ErrDeadlineExceeded) {
			p.held = readBuffered(p.file, p.write, buffer)
			return
		}
		if err != nil {
			return
		}
	}
}

// write copies data to the sink. After the sink fails it records the error and
// closes the pipe, as os/exec does, so the command is not left blocked writing
// output nobody reads.
func (p *pipe) write(data []byte) bool {
	n, err := p.sink.Write(data)
	if err == nil && n != len(data) {
		err = io.ErrShortWrite
	}
	if err != nil {
		p.err = err
		_ = p.file.Close()
		return false
	}
	return true
}

func closePipes(pipes []*pipe) {
	for _, p := range pipes {
		_ = p.file.Close()
	}
}

func closeFiles(files ...*os.File) {
	for _, file := range files {
		if file != nil {
			_ = file.Close()
		}
	}
}
