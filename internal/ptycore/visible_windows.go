//go:build windows

package ptycore

import (
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"sync"
	"syscall"
	"time"

	"golang.org/x/sys/windows"
)

// The extra process only presents the existing ConPTY. Anonymous inherited
// pipes carry bytes; there is no listener, second execution engine or relay API.
type visiblePTY struct {
	LocalPTY
	input   *os.File
	output  *os.File
	cmd     *exec.Cmd
	queue   chan []byte
	done    chan struct{}
	once    sync.Once
	writeMu sync.Mutex
}

func (v *visiblePTY) stop() {
	v.once.Do(func() {
		close(v.done)
		_ = v.input.Close()
		_ = v.output.Close()
		if v.cmd.Process != nil {
			_ = v.cmd.Process.Kill()
		}
	})
}
func (v *visiblePTY) Read(b []byte) (int, error) {
	n, err := v.LocalPTY.Read(b)
	if n > 0 {
		chunk := append([]byte(nil), b[:n]...)
		select {
		case v.queue <- chunk:
		case <-v.done:
		case <-time.After(2 * time.Second):
			// A window that cannot show the stream must not silently become headless.
			v.stop()
			_ = v.LocalPTY.Signal("SIGKILL", false)
		}
	}
	return n, err
}
func (v *visiblePTY) Write(b []byte) (int, error) {
	v.writeMu.Lock()
	defer v.writeMu.Unlock()
	return v.LocalPTY.Write(b)
}
func (v *visiblePTY) Close() error { v.stop(); return v.LocalPTY.Close() }

func AttachVisiblePTY(lp LocalPTY) (LocalPTY, error) {
	var sid uint32
	if err := windows.ProcessIdToSessionId(uint32(os.Getpid()), &sid); err != nil || sid == 0 {
		return nil, errors.New("可见终端需要已登录的 Windows 桌面会话")
	}
	exe, err := os.Executable()
	if err != nil {
		return nil, err
	}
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
	cmd := exec.Command(exe, "_terminal-view")
	cmd.Stdin = childRead
	cmd.Stdout = childWrite
	cmd.SysProcAttr = &syscall.SysProcAttr{CreationFlags: windows.CREATE_NEW_CONSOLE}
	err = cmd.Start()
	childRead.Close()
	childWrite.Close()
	if err != nil {
		parentWrite.Close()
		parentRead.Close()
		return nil, err
	}
	v := &visiblePTY{LocalPTY: lp, input: parentRead, output: parentWrite, cmd: cmd, queue: make(chan []byte, 32), done: make(chan struct{})}
	ready := make(chan error, 1)
	go func() {
		var b [1]byte
		_, e := io.ReadFull(parentRead, b[:])
		if e == nil && b[0] != 1 {
			e = errors.New("invalid visible terminal handshake")
		}
		ready <- e
	}()
	go func() { _ = cmd.Wait(); v.stop(); _ = lp.Signal("SIGKILL", false) }()
	select {
	case e := <-ready:
		if e != nil {
			v.stop()
			return nil, fmt.Errorf("无法显示现场终端: %w", e)
		}
	case <-time.After(5 * time.Second):
		v.stop()
		return nil, errors.New("现场终端窗口启动超时")
	}
	go func() {
		for {
			select {
			case <-v.done:
				return
			case b := <-v.queue:
				if _, e := parentWrite.Write(b); e != nil {
					v.stop()
					_ = lp.Signal("SIGKILL", false)
					return
				}
			}
		}
	}()
	go func() { _, _ = io.Copy(v, parentRead); v.stop(); _ = lp.Signal("SIGKILL", false) }()
	return v, nil
}

// Invoked only in the spawned interactive console, never in the daemon.
func RunVisibleTerminalView() error {
	in, err := os.OpenFile("CONIN$", os.O_RDONLY, 0)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile("CONOUT$", os.O_WRONLY, 0)
	if err != nil {
		return err
	}
	defer out.Close()
	ih, oh := windows.Handle(in.Fd()), windows.Handle(out.Fd())
	var im, om uint32
	if err = windows.GetConsoleMode(ih, &im); err != nil {
		return err
	}
	if err = windows.GetConsoleMode(oh, &om); err != nil {
		return err
	}
	if err = windows.SetConsoleMode(ih, (im&^(windows.ENABLE_LINE_INPUT|windows.ENABLE_ECHO_INPUT|windows.ENABLE_PROCESSED_INPUT))|windows.ENABLE_VIRTUAL_TERMINAL_INPUT); err != nil {
		return err
	}
	defer windows.SetConsoleMode(ih, im)
	if err = windows.SetConsoleMode(oh, om|windows.ENABLE_VIRTUAL_TERMINAL_PROCESSING|windows.ENABLE_PROCESSED_OUTPUT); err != nil {
		return err
	}
	defer windows.SetConsoleMode(oh, om)
	_ = windows.SetConsoleCP(65001)
	_ = windows.SetConsoleOutputCP(65001)
	_, _ = fmt.Fprint(out, "\x1b]0;Magterm - interactive terminal\x07\r\n[Magterm] AI 与现场用户共享终端。关闭窗口结束会话。\r\n")
	if _, err = os.Stdout.Write([]byte{1}); err != nil {
		return err
	}
	go func() { _, _ = io.Copy(os.Stdout, in) }()
	_, err = io.Copy(out, os.Stdin)
	return err
}
