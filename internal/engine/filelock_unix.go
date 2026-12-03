//go:build !windows

package engine

import (
	"os"
	"syscall"
)

func hasInsecurePerm(mode os.FileMode) bool {
	return mode.Perm()&0077 != 0
}

func TryLockFile(f *os.File) error {
	return syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
}

func UnlockFile(f *os.File) error {
	return syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
}
