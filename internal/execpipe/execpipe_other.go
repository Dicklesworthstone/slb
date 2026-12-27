//go:build !unix

package execpipe

import (
	"os"
	"os/exec"
	"time"
)

// Readers here cannot be told that the command exited, so they read to end of
// file within command.WaitDelay or ctx, and a pipe they had to abandon counts
// as held by the command's descendants, as os/exec reports it.

func checkProcessGroup(*exec.Cmd) error { return nil }

func setStop(*os.File, time.Time) bool { return false }

func readBuffered(*os.File, func([]byte) bool, []byte) bool { return false }

func groupAlive(*exec.Cmd) bool { return true }
