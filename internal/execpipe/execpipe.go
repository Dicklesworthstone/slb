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
// when input is empty.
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
	if err := checkProcessGroup(command); err != nil {
		return err
	}
	outRead, outWrite, err := os.Pipe()
	if err != nil {
		return err
	}
	errRead, errWrite, err := os.Pipe()
	if err != nil {
		closeFiles(outRead, outWrite)
		return err
	}
	var inRead, inWrite *os.File
	if len(input) > 0 {
		if inRead, inWrite, err = os.Pipe(); err != nil {
			closeFiles(outRead, outWrite, errRead, errWrite)
			return err
		}
		command.Stdin = inRead
	}
	command.Stdout, command.Stderr = outWrite, errWrite
	err = command.Start()
	// The child has its own copies; end of file arrives only once ours are closed.
	closeFiles(outWrite, errWrite, inRead)
	if err != nil {
		closeFiles(outRead, errRead, inWrite)
		return err
	}
	if inWrite != nil {
		go func() {
			// The command may exit without reading all of it; that write error is harmless.
			_, _ = inWrite.Write(input)
			_ = inWrite.Close()
		}()
	}
	pipes := []*pipe{
		{file: outRead, sink: stdout, drained: make(chan struct{})},
		{file: errRead, sink: stderr, drained: make(chan struct{})},
	}
	for _, p := range pipes {
		go p.read()
	}
	err = command.Wait()
	signalled := true
	for _, p := range pipes {
		signalled = signalExit(p.file) && signalled
	}
	held := false
	if !signalled {
		held = awaitReaders(ctx, command.WaitDelay, pipes)
	}
	for _, p := range pipes {
		<-p.drained
		held = held || p.held
	}
	closeFiles(outRead, errRead, inWrite)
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
	case held && groupAlive(command):
		return exec.ErrWaitDelay
	}
	return nil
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
		for _, other := range pipes {
			_ = other.file.Close()
		}
		return true
	}
	return false
}

type pipe struct {
	file    *os.File
	sink    io.Writer
	held    bool
	err     error
	drained chan struct{}
}

// read copies the pipe to its sink until end of file or, once told that the
// command has exited, until the pipe is empty. held records that it was empty
// while a process still held its write end.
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

func closeFiles(files ...*os.File) {
	for _, file := range files {
		if file != nil {
			_ = file.Close()
		}
	}
}
