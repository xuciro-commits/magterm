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
	"sync"
	"syscall"
	"time"

	"golang.org/x/sys/windows"
)

// The extra process only presents the existing ConPTY. Anonymous inherited
// pipes carry bytes; there is no listener, second execution engine or relay API.
type visiblePTY struct {
	LocalPTY
	input         *os.File
	output        *os.File
	cmd           *exec.Cmd
	queue         chan []byte
	done          chan struct{}
	once          sync.Once
	writeMu       sync.Mutex
	interaction   bool
	line          interactionInput
	onInteraction func(InteractionEvent)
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
	if v.interaction {
		return 0, errors.New("现场正在持续对话；执行任务请使用独立 exec")
	}
	return v.LocalPTY.Write(b)
}

func (v *visiblePTY) display(s string) error {
	select {
	case v.queue <- []byte(s):
		return nil
	case <-v.done:
		return io.ErrClosedPipe
	case <-time.After(2 * time.Second):
		return errors.New("现场窗口输出阻塞")
	}
}

func (v *visiblePTY) ReplyInteraction(prompt string) (bool, error) {
	if e := ValidateInteractionPrompt(prompt); e != nil {
		return false, e
	}
	v.writeMu.Lock()
	defer v.writeMu.Unlock()
	started := !v.interaction
	select {
	case <-v.done:
		return false, io.ErrClosedPipe
	default:
	}
	text := "\r\n[Magterm] " + strings.ReplaceAll(prompt, "\n", "\r\n") + "\r\n"
	if started {
		text += "Enter 发送；可连续输入。Ctrl+C 结束交互。\r\n"
	}
	text += "> " + string(v.line.draft)
	if e := v.display(text); e != nil {
		return false, e
	}
	v.interaction = true
	return started, nil
}

// Only bytes originating in the actual visible window enter this line editor.
// Remote stdin continues to mean process input, and is refused during dialogue.
func (v *visiblePTY) localInput(p []byte) error {
	v.writeMu.Lock()
	defer v.writeMu.Unlock()
	if !v.interaction {
		_, e := v.LocalPTY.Write(p)
		return e
	}
	var out strings.Builder
	alive := v.line.feed(p, v.onInteraction, func(s string) { out.WriteString(s) })
	if !alive {
		return io.EOF
	}
	if out.Len() > 0 {
		return v.display(out.String())
	}
	return nil
}
func (v *visiblePTY) Close() error { v.stop(); return v.LocalPTY.Close() }

func AttachVisiblePTY(lp LocalPTY, onInteraction func(InteractionEvent)) (LocalPTY, error) {
	var sid uint32
	if err := windows.ProcessIdToSessionId(uint32(os.Getpid()), &sid); err != nil || sid == 0 {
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
	v := &visiblePTY{LocalPTY: lp, input: parentRead, output: parentWrite, cmd: cmd, queue: make(chan []byte, 32), done: make(chan struct{}), onInteraction: onInteraction}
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
	go func() {
		defer func() { v.stop(); _ = lp.Signal("SIGKILL", false) }()
		var b [4096]byte
		for {
			n, e := parentRead.Read(b[:])
			if n > 0 {
				if v.localInput(b[:n]) != nil {
					return
				}
			}
			if e != nil {
				return
			}
		}
	}()
	return v, nil
}

// Invoked only in the spawned interactive console, never in the daemon.
func RunVisibleTerminalView() error {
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
	if err = windows.SetConsoleMode(ih, (im&^(windows.ENABLE_LINE_INPUT|windows.ENABLE_ECHO_INPUT|windows.ENABLE_PROCESSED_INPUT))|windows.ENABLE_VIRTUAL_TERMINAL_INPUT); err != nil {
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
	go func() { _, _ = io.Copy(os.Stdout, in) }()
	_, err = io.Copy(out, os.Stdin)
	return err
}
