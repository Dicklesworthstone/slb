//go:build !unix

package core

import "os"

func platformFileIdentity(os.FileInfo) string {
	return ""
}
