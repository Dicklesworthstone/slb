//go:build unix

package core

import (
	"fmt"
	"os"
	"syscall"
)

func platformFileIdentity(info os.FileInfo) string {
	if st, ok := info.Sys().(*syscall.Stat_t); ok && st != nil {
		return fmt.Sprintf("dev=%d:ino=%d", uint64(st.Dev), uint64(st.Ino))
	}
	return ""
}
