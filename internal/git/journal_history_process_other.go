//go:build !unix

package git

import "os/exec"

// Other platforms keep the default process setup.
func configureHistoryGitProcess(*exec.Cmd) {}
