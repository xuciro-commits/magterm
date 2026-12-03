//go:build windows

package engine

import (
	"os"

	"golang.org/x/sys/windows"
)

func hasInsecurePerm(_ os.FileMode) bool {
	// Windows NTFS ACLs do not map to POSIX 0077 group/other bits in os.FileInfo.
	return false
}

func TryLockFile(f *os.File) error {
	var ol windows.Overlapped
	return windows.LockFileEx(
		windows.Handle(f.Fd()),
		windows.LOCKFILE_EXCLUSIVE_LOCK|windows.LOCKFILE_FAIL_IMMEDIATELY,
		0,
		1,
		0,
		&ol,
	)
}

func UnlockFile(f *os.File) error {
	var ol windows.Overlapped
	return windows.UnlockFileEx(windows.Handle(f.Fd()), 0, 1, 0, &ol)
}
