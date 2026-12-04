package ptycore

import (
	"os"
	"path/filepath"
	"testing"
)

func TestFileLockExclusionAndRelease(t *testing.T) {
	path := filepath.Join(t.TempDir(), "daemon.lock")
	a, e := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0600)
	if e != nil {
		t.Fatal(e)
	}
	defer a.Close()
	b, e := os.OpenFile(path, os.O_RDWR, 0600)
	if e != nil {
		t.Fatal(e)
	}
	defer b.Close()
	if e = TryLockFile(a); e != nil {
		t.Fatal(e)
	}
	if e = TryLockFile(b); e == nil {
		_ = UnlockFile(b)
		t.Fatal("two daemon owners admitted")
	}
	if e = UnlockFile(a); e != nil {
		t.Fatal(e)
	}
	if e = TryLockFile(b); e != nil {
		t.Fatal("released lock cannot be reacquired", e)
	}
	if e = UnlockFile(b); e != nil {
		t.Fatal(e)
	}
}
