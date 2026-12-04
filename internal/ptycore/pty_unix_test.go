//go:build darwin || linux

package ptycore

import (
	"golang.org/x/sys/unix"
	"testing"
)

func TestPTYOpenDefaultsAndResize(t *testing.T) {
	master, slave, e := OpenPTY(0, 0)
	if e != nil {
		t.Fatal(e)
	}
	defer master.Close()
	defer slave.Close()
	readSize := func(cols, rows uint16) {
		t.Helper()
		w, e := unix.IoctlGetWinsize(int(slave.Fd()), unix.TIOCGWINSZ)
		if e != nil || w.Col != cols || w.Row != rows {
			t.Fatalf("winsize=%+v err=%v", w, e)
		}
	}
	readSize(120, 36)
	if e = ResizePTY(master, 92, 41); e != nil {
		t.Fatal(e)
	}
	readSize(92, 41)
	if e = ResizePTY(nil, 80, 25); e != nil {
		t.Fatal(e)
	}
}
