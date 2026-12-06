//go:build windows

package ptycore

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"syscall"
	"time"
	"unicode/utf16"
	"unicode/utf8"
	"unsafe"

	"golang.org/x/sys/windows"
)

func VisibleAvailable() bool {
	var sid uint32
	return windows.ProcessIdToSessionId(uint32(os.Getpid()), &sid) == nil && sid != 0
}

func AttachVisiblePTY(lp LocalPTY, onInteraction func(InteractionEvent)) (LocalPTY, error) {
	if !VisibleAvailable() {
		return nil, errors.New("可见终端需要已登录的 Windows 桌面会话")
	}
	exe, err := os.Executable()
	if err != nil {
		return nil, err
	}
	return attachVisiblePTY(lp, onInteraction, exec.Command(exe, "_terminal-view"))
}

func attachVisiblePTY(lp LocalPTY, onInteraction func(InteractionEvent), cmd *exec.Cmd) (LocalPTY, error) {
	childRead, parentWrite, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	parentRead, childWrite, err := os.Pipe()
	if err != nil {
		childRead.Close()
		parentWrite.Close()
		return nil, err
	}
	cmd.Stdin = childRead
	cmd.Stdout = childWrite
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	cmd.SysProcAttr = &syscall.SysProcAttr{CreationFlags: windows.CREATE_NEW_CONSOLE}
	err = cmd.Start()
	childRead.Close()
	childWrite.Close()
	if err != nil {
		parentWrite.Close()
		parentRead.Close()
		return nil, err
	}
	v := newVisiblePTY(lp, parentRead, parentWrite, func() { _ = cmd.Process.Kill() }, onInteraction)
	ready := make(chan error, 1)
	go func() {
		var b [1]byte
		_, e := io.ReadFull(parentRead, b[:])
		if e == nil && b[0] != 1 {
			e = errors.New("invalid visible terminal handshake")
		}
		ready <- e
	}()
	exited := make(chan error, 1)
	go func() {
		err := cmd.Wait()
		exited <- err
		v.stop()
		_ = lp.Signal("SIGKILL", false)
	}()
	startupError := func(cause error) error {
		v.stop()
		select {
		case exitErr := <-exited:
			if detail := strings.TrimSpace(stderr.String()); detail != "" {
				return fmt.Errorf("无法显示现场终端: %w (%v: %s)", cause, exitErr, detail)
			}
			return fmt.Errorf("无法显示现场终端: %w (子进程: %v)", cause, exitErr)
		case <-time.After(time.Second):
			return fmt.Errorf("无法显示现场终端: %w", cause)
		}
	}
	select {
	case e := <-ready:
		if e != nil {
			return nil, startupError(e)
		}
	case <-time.After(5 * time.Second):
		return nil, startupError(errors.New("现场终端窗口启动超时"))
	}
	v.runTransport()
	return v, nil
}

// Invoked only in the spawned interactive console, never in the daemon.
func RunVisibleTerminalView(_ ...string) error {
	// Both console handles need mode query/mutation as well as I/O.
	in, err := os.OpenFile("CONIN$", os.O_RDWR, 0)
	if err != nil {
		return fmt.Errorf("open CONIN$: %w", err)
	}
	inputReading := false
	defer func() {
		if !inputReading {
			_ = in.Close()
		}
	}()
	// GetConsoleMode and SetConsoleMode require GENERIC_READ; output also needs write.
	out, err := os.OpenFile("CONOUT$", os.O_RDWR, 0)
	if err != nil {
		return fmt.Errorf("open CONOUT$: %w", err)
	}
	defer out.Close()
	ih, oh := windows.Handle(in.Fd()), windows.Handle(out.Fd())
	var im, om uint32
	if err = windows.GetConsoleMode(ih, &im); err != nil {
		return fmt.Errorf("GetConsoleMode(CONIN$): %w", err)
	}
	if err = windows.GetConsoleMode(oh, &om); err != nil {
		return fmt.Errorf("GetConsoleMode(CONOUT$): %w", err)
	}
	if err = windows.SetConsoleMode(ih, (im&^(windows.ENABLE_LINE_INPUT|windows.ENABLE_ECHO_INPUT|windows.ENABLE_PROCESSED_INPUT|windows.ENABLE_QUICK_EDIT_MODE|windows.ENABLE_VIRTUAL_TERMINAL_INPUT))|windows.ENABLE_EXTENDED_FLAGS); err != nil {
		return fmt.Errorf("SetConsoleMode(CONIN$): %w", err)
	}
	defer windows.SetConsoleMode(ih, im)
	if err = windows.SetConsoleMode(oh, om|windows.ENABLE_VIRTUAL_TERMINAL_PROCESSING|windows.ENABLE_PROCESSED_OUTPUT); err != nil {
		return fmt.Errorf("SetConsoleMode(CONOUT$): %w", err)
	}
	defer windows.SetConsoleMode(oh, om)
	_ = windows.SetConsoleCP(65001)
	_ = windows.SetConsoleOutputCP(65001)
	_, _ = fmt.Fprint(out, "\x1b]0;Magterm - interactive terminal\x07\r\n[Magterm] AI 与现场用户共享终端。关闭窗口结束会话。\r\n")
	if _, err = os.Stdout.Write([]byte{1}); err != nil {
		return err
	}
	// A blocking ReadConsole cannot be joined by closing its Go file handle.
	// This dedicated viewer exits after output EOF; the OS closes the input
	// handle when the process exits. Do not wait for a physical keystroke.
	inputReading = true
	go func() {
		if e := forwardVisibleConsoleInput(ih, os.Stdout); e != nil {
			fmt.Fprintln(os.Stderr, "visible keyboard:", e)
			_ = os.Stdin.Close()
		}
	}()
	_, err = io.Copy(out, os.Stdin)
	return err
}

// Read native keyboard records instead of generic buffered console reads.
// This is the same input API used by the original, working one-shot wait.
func forwardVisibleConsoleInput(h windows.Handle, out io.Writer) error {
	var high uint16
	for {
		var rec consoleInputRecord
		var n uint32
		ok, _, e := readConsoleInputW.Call(uintptr(h), uintptr(unsafe.Pointer(&rec)), 1, uintptr(unsafe.Pointer(&n)))
		if ok == 0 {
			return e
		}
		if n == 0 || rec.Kind != 1 || rec.Down == 0 {
			continue
		}
		var b string
		u := rec.Char
		switch {
		case u == 3 || rec.Key == 67 && rec.Control&0xC != 0:
			b = "\x03"
		case rec.Key == 13:
			b = "\r"
		case rec.Key == 8:
			b = "\x7f"
		case u != 0:
			r := rune(u)
			if high != 0 {
				if u >= 0xDC00 && u <= 0xDFFF {
					r = utf16.DecodeRune(rune(high), rune(u))
				} else {
					b = string(utf8.RuneError)
				}
				high = 0
			}
			if u >= 0xD800 && u <= 0xDBFF {
				high = u
				continue
			}
			b += string(r)
		default:
			b = map[uint16]string{33: "\x1b[5~", 34: "\x1b[6~", 35: "\x1b[F", 36: "\x1b[H", 37: "\x1b[D", 38: "\x1b[A", 39: "\x1b[C", 40: "\x1b[B", 45: "\x1b[2~", 46: "\x1b[3~", 112: "\x1bOP", 113: "\x1bOQ", 114: "\x1bOR", 115: "\x1bOS", 116: "\x1b[15~", 117: "\x1b[17~", 118: "\x1b[18~", 119: "\x1b[19~", 120: "\x1b[20~", 121: "\x1b[21~", 122: "\x1b[23~", 123: "\x1b[24~"}[rec.Key]
		}
		if b == "" {
			continue
		}
		repeat := max(int(rec.Repeat), 1)
		if _, err := io.WriteString(out, strings.Repeat(b, repeat)); err != nil {
			return err
		}
	}
}
