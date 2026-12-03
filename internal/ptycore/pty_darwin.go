//go:build darwin

package ptycore

import (
	"bytes"
	"os"
	"syscall"
	"unsafe"

	"golang.org/x/sys/unix"
)

func openPTY(cols, rows uint16) (*os.File, *os.File, error) {
	mfd, err := unix.Open("/dev/ptmx", unix.O_RDWR|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, nil, err
	}
	if _, _, errno := syscall.Syscall(syscall.SYS_IOCTL, uintptr(mfd), uintptr(unix.TIOCPTYGRANT), 0); errno != 0 {
		_ = unix.Close(mfd)
		return nil, nil, errno
	}
	if _, _, errno := syscall.Syscall(syscall.SYS_IOCTL, uintptr(mfd), uintptr(unix.TIOCPTYUNLK), 0); errno != 0 {
		_ = unix.Close(mfd)
		return nil, nil, errno
	}
	var nameBuf [128]byte
	if _, _, errno := syscall.Syscall(syscall.SYS_IOCTL, uintptr(mfd), uintptr(unix.TIOCPTYGNAME), uintptr(unsafe.Pointer(&nameBuf[0]))); errno != 0 {
		_ = unix.Close(mfd)
		return nil, nil, errno
	}
	idx := bytes.IndexByte(nameBuf[:], 0)
	if idx < 0 {
		idx = len(nameBuf)
	}
	slaveName := string(nameBuf[:idx])
	sfd, err := unix.Open(slaveName, unix.O_RDWR|unix.O_NOCTTY|unix.O_CLOEXEC, 0)
	if err != nil {
		_ = unix.Close(mfd)
		return nil, nil, err
	}
	if cols == 0 {
		cols = 120
	}
	if rows == 0 {
		rows = 36
	}
	_ = unix.IoctlSetWinsize(mfd, unix.TIOCSWINSZ, &unix.Winsize{Row: rows, Col: cols})
	return os.NewFile(uintptr(mfd), "/dev/ptmx"), os.NewFile(uintptr(sfd), slaveName), nil
}

func resizePTY(master *os.File, cols, rows uint16) error {
	if master == nil {
		return nil
	}
	return unix.IoctlSetWinsize(int(master.Fd()), unix.TIOCSWINSZ, &unix.Winsize{Row: rows, Col: cols})
}

func ptyForegroundPgrp(master *os.File) (int, error) {
	if master == nil {
		return 0, syscall.EINVAL
	}
	return unix.IoctlGetInt(int(master.Fd()), unix.TIOCGPGRP)
}
