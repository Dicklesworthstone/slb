//go:build unix

package git

import (
	"os/exec"
	"syscall"
)

// configureHistoryGitProcess starts Git in a process group of its own, so the
// processes it leaves behind can be told apart from unrelated ones.
func configureHistoryGitProcess(command *exec.Cmd) {
	command.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
}
