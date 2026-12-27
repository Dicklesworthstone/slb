//go:build !unix

package git

import (
	"io"
	"os"
	"os/exec"
)

// Other platforms keep the default process setup. Readers there are never
// told that Git exited: they read to end of file, bounded by the command's
// deadline, and a process left holding the output is not detected.
func configureHistoryGitProcess(*exec.Cmd) {}

func signalHistoryGitExit(*os.File) bool { return false }

func readHistoryGitBuffered(*os.File, io.Writer, []byte) bool { return false }

func historyGitGroupAlive(*exec.Cmd) bool { return false }
