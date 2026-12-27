//go:build unix

package execpipe

import (
	"errors"
	"os"
	"os/exec"
	"syscall"
	"time"
)

var errNoProcessGroup = errors.New("execpipe: the command must lead its own process group (SysProcAttr.Setpgid with Pgid 0)")

// checkProcessGroup refuses a command that would not lead its own process
// group: a pipe still held after it exits could then not be told apart from
// one a sibling child holds until its exec.
func checkProcessGroup(command *exec.Cmd) error {
	if attr := command.SysProcAttr; attr == nil || !attr.Setpgid || attr.Pgid != 0 {
		return errNoProcessGroup
	}
	return nil
}

// signalExit tells a reader blocked on file that the command has exited.
func signalExit(file *os.File) bool {
	return file.SetReadDeadline(time.Now()) == nil
}

// readBuffered empties file without waiting, passing what it reads to write.
// It reports whether the pipe was empty while a process still held its write
// end, rather than at end of file.
func readBuffered(file *os.File, write func([]byte) bool, buffer []byte) bool {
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
			if !write(buffer[:n]) {
				return false
			}
		}
	}
}

// groupAlive reports whether a member of the command's process group is still
// alive after the command itself was reaped. On macOS an empty group answers
// ESRCH or, in about 15% of probes under concurrency, EPERM; only a live
// member makes the probe succeed.
func groupAlive(command *exec.Cmd) bool {
	if command.Process == nil || command.Process.Pid <= 0 {
		return false
	}
	return syscall.Kill(-command.Process.Pid, 0) == nil
}
