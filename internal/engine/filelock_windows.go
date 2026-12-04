//go:build windows

package engine

import "os"

func hasInsecurePerm(_ os.FileMode) bool {
	// Windows NTFS ACLs do not map to POSIX 0077 group/other bits in os.FileInfo.
	return false
}
