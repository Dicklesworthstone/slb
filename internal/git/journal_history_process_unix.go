//go:build unix

package git

import (
	"errors"
	"io"
	"os"
	"os/exec"
	"syscall"
	"time"
)

// configureHistoryGitProcess starts Git in a process group of its own, so the
// processes it leaves behind can be told apart from unrelated ones.
func configureHistoryGitProcess(command *exec.Cmd) {
	command.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
}

// signalHistoryGitExit tells a pipe's reader that Git has exited: a read
// deadline of now wakes it, and it then empties the pipe without blocking.
func signalHistoryGitExit(file *os.File) bool {
	return file.SetReadDeadline(time.Now()) == nil
}

// readHistoryGitBuffered copies what is left in the pipe to sink without
// blocking. It reports true if the pipe was empty while a process still held
// its write end. Only a pipe that accepted a read deadline gets here, and such
// a descriptor is non-blocking.
func readHistoryGitBuffered(file *os.File, sink io.Writer, buffer []byte) bool {
	raw, err := file.SyscallConn()
	if err != nil {
		return false
	}
	for {
		var n int
		var readErr error
		if err := raw.Control(func(fd uintptr) { n, readErr = syscall.Read(int(fd), buffer) }); err != nil {
			return false
		}
		switch {
		case errors.Is(readErr, syscall.EINTR):
		case errors.Is(readErr, syscall.EAGAIN):
			return true
		case readErr != nil || n == 0:
			return false
		default:
			_, _ = sink.Write(buffer[:n])
		}
	}
}

// historyGitGroupAlive reports whether a process is still running in Git's
// process group after Git was reaped. Signal 0 checks without signalling. On
// macOS an empty group answers ESRCH or, in about 15% of probes under
// concurrency, EPERM; only a live member makes it succeed.
func historyGitGroupAlive(command *exec.Cmd) bool {
	if command.Process == nil || command.Process.Pid <= 0 {
		return false
	}
	return syscall.Kill(-command.Process.Pid, 0) == nil
}
