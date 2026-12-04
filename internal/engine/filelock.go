package engine

import (
	"magterm/internal/ptycore"
	"os"
)

func TryLockFile(f *os.File) error { return ptycore.TryLockFile(f) }
func UnlockFile(f *os.File) error  { return ptycore.UnlockFile(f) }
