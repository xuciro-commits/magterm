//go:build !windows

package ptycore

import (
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

// Only a private, same-user local socket bridges the desktop terminal process.
// It carries the same byte stream as Windows' inherited anonymous pipes.
func VisibleAvailable() bool {
	if runtime.GOOS == "darwin" {
		st, e := os.Stat("/dev/console")
		if e != nil {
			return false
		}
		owner, ok := st.Sys().(*syscall.Stat_t)
		return ok && int(owner.Uid) == os.Getuid() && os.Getuid() != 0
	}
	if os.Getenv("DISPLAY") == "" && os.Getenv("WAYLAND_DISPLAY") == "" {
		return false
	}
	_, _, e := desktopTerminalCommand("", "")
	return e == nil
}
func shellQuote(s string) string { return "'" + strings.ReplaceAll(s, "'", "'\"'\"'") + "'" }
func desktopTerminalCommand(exe, socket string) (string, []string, error) {
	for _, v := range []struct {
		name  string
		flags []string
	}{{"x-terminal-emulator", []string{"-e"}}, {"gnome-terminal", []string{"--"}}, {"konsole", []string{"-e"}}, {"xfce4-terminal", []string{"--disable-server", "-x"}}, {"xterm", []string{"-e"}}} {
		if path, e := exec.LookPath(v.name); e == nil {
			return path, append(append([]string{}, v.flags...), exe, "_terminal-view", socket), nil
		}
	}
	return "", nil, errors.New("未发现支持的桌面终端程序")
}
func AttachVisiblePTY(lp LocalPTY, onInteraction func(InteractionEvent)) (LocalPTY, error) {
	if !VisibleAvailable() {
		return nil, errors.New("现场可见终端需要当前用户已登录桌面；无头节点不能静默降级")
	}
	exe, e := os.Executable()
	if e != nil {
		return nil, e
	}
	dir, e := os.MkdirTemp("/tmp", "mt-view-")
	if e != nil {
		return nil, e
	}
	defer os.RemoveAll(dir)
	socket := filepath.Join(dir, "io")
	ln, e := net.ListenUnix("unix", &net.UnixAddr{Name: socket, Net: "unix"})
	if e != nil {
		return nil, e
	}
	defer ln.Close()
	_ = ln.SetDeadline(time.Now().Add(12 * time.Second))
	var cmd *exec.Cmd
	if runtime.GOOS == "darwin" {
		script := filepath.Join(dir, "Magterm.command")
		if e = os.WriteFile(script, []byte("#!/bin/sh\nexec "+shellQuote(exe)+" _terminal-view "+shellQuote(socket)+"\n"), 0700); e != nil {
			return nil, e
		}
		cmd = exec.Command("/usr/bin/open", "-a", "Terminal", script)
	} else {
		path, args, e := desktopTerminalCommand(exe, socket)
		if e != nil {
			return nil, e
		}
		cmd = exec.Command(path, args...)
	}
	// Do not inject job-controlled environment into a user's desktop launcher.
	if e = cmd.Start(); e != nil {
		return nil, e
	}
	go func() { _ = cmd.Wait() }()
	conn, e := ln.AcceptUnix()
	if e != nil {
		return nil, fmt.Errorf("现场窗口未连接: %w", e)
	}
	_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	var b [1]byte
	if _, e = io.ReadFull(conn, b[:]); e != nil || b[0] != 1 {
		conn.Close()
		return nil, errors.New("现场终端握手失败")
	}
	_ = conn.SetReadDeadline(time.Time{})
	v := newVisiblePTY(lp, conn, conn, nil, onInteraction)
	v.runTransport()
	return v, nil
}
func RunVisibleTerminalView(args ...string) error {
	if len(args) != 1 {
		return errors.New("invalid visible terminal arguments")
	}
	// Use the actual terminal descriptor supplied by Terminal/terminal
	// emulator, not the Darwin /dev/tty indirection (which may block despite
	// O_NONBLOCK). The viewer is a dedicated process.
	fd, e := unix.Dup(0)
	if e != nil {
		return e
	}
	defer unix.Close(fd)
	unix.CloseOnExec(fd)
	flags, e := unix.FcntlInt(uintptr(fd), unix.F_GETFL, 0)
	if e != nil {
		return e
	}
	if e = unix.SetNonblock(fd, true); e != nil {
		return e
	}
	defer unix.FcntlInt(uintptr(fd), unix.F_SETFL, flags)
	old, e := unix.IoctlGetTermios(fd, termiosGet)
	if e != nil {
		return e
	}
	raw := *old
	raw.Iflag &^= unix.IGNBRK | unix.BRKINT | unix.PARMRK | unix.ISTRIP | unix.INLCR | unix.IGNCR | unix.ICRNL | unix.IXON
	raw.Oflag &^= unix.OPOST
	raw.Lflag &^= unix.ECHO | unix.ECHONL | unix.ICANON | unix.ISIG | unix.IEXTEN
	raw.Cflag &^= unix.CSIZE | unix.PARENB
	raw.Cflag |= unix.CS8
	raw.Cc[unix.VMIN] = 1
	raw.Cc[unix.VTIME] = 0
	if e = unix.IoctlSetTermios(fd, termiosSet, &raw); e != nil {
		return e
	}
	defer unix.IoctlSetTermios(fd, termiosSet, old)
	conn, e := net.DialTimeout("unix", args[0], 5*time.Second)
	if e != nil {
		return e
	}
	defer conn.Close()
	done := make(chan struct{})
	if e = writeVisibleTTY(fd, []byte("\x1b]0;Magterm - interactive terminal\x07\r\n[Magterm] AI 与现场用户共享终端。Ctrl+C 结束交互。\r\n")); e != nil {
		return e
	}
	if _, e = conn.Write([]byte{1}); e != nil {
		return e
	}
	inputDone := make(chan struct{})
	go func() {
		defer close(inputDone)
		defer conn.Close()
		var buf [4096]byte
		for {
			select {
			case <-done:
				return
			default:
			}
			n, e := unix.Read(fd, buf[:])
			if e == unix.EAGAIN || e == unix.EINTR || e == nil && n == 0 {
				select {
				case <-done:
					return
				case <-time.After(30 * time.Millisecond):
				}
				continue
			}
			if e != nil {
				return
			}
			if _, e = conn.Write(buf[:n]); e != nil {
				return
			}
		}
	}()
	var buf [8192]byte
	for {
		n, re := conn.Read(buf[:])
		if n > 0 {
			if e = writeVisibleTTY(fd, buf[:n]); e != nil {
				break
			}
		}
		if re != nil {
			if re != io.EOF {
				e = re
			}
			break
		}
	}
	close(done)
	_ = conn.Close()
	<-inputDone
	// No blocking TTY reader remains; restore termios deterministically.
	return e
}

func writeVisibleTTY(fd int, b []byte) error {
	deadline := time.Now().Add(2 * time.Second)
	for len(b) > 0 {
		n, e := unix.Write(fd, b)
		if n > 0 {
			b = b[n:]
		}
		if e == unix.EINTR {
			continue
		}
		if e == unix.EAGAIN || e == nil && n == 0 {
			if time.Now().After(deadline) {
				return errors.New("现场终端输出阻塞")
			}
			time.Sleep(10 * time.Millisecond)
			continue
		}
		if e != nil {
			return e
		}
	}
	return nil
}
