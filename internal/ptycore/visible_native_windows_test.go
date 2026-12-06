//go:build windows

package ptycore

import (
	"bytes"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strconv"
	"sync"
	"syscall"
	"testing"
	"time"
	"unicode/utf16"
	"unsafe"

	"golang.org/x/sys/windows"
)

func TestVisibleNativeChild(t *testing.T) {
	if os.Getenv("MAGTERM_TEST_VISIBLE_CHILD") != "1" {
		return
	}
	if err := RunVisibleTerminalView(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	os.Exit(0)
}

// Exercise the actual viewer, redirected transport and CREATE_NEW_CONSOLE,
// not just the hidden ConPTY and wait-input helper.
func TestVisibleNativeHandshake(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(exe, "-test.run=^TestVisibleNativeChild$")
	cmd.Env = MergeEnv(os.Environ(), map[string]string{"MAGTERM_TEST_VISIBLE_CHILD": "1"})
	cmd.SysProcAttr = &syscall.SysProcAttr{CreationFlags: windows.CREATE_NEW_CONSOLE}
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	in, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	defer in.Close()
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	defer out.Close()
	if err = cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer cmd.Process.Kill()
	handshake := make(chan error, 1)
	go func() {
		var b [1]byte
		_, e := io.ReadFull(out, b[:])
		if e == nil && b[0] != 1 {
			e = fmt.Errorf("invalid handshake: %d", b[0])
		}
		handshake <- e
	}()
	select {
	case e := <-handshake:
		if e != nil {
			_ = cmd.Process.Kill()
			_ = cmd.Wait()
			t.Fatalf("viewer handshake: %v; stderr: %s", e, stderr.String())
		}
	case <-time.After(8 * time.Second):
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		t.Fatalf("viewer handshake timeout: %s", stderr.String())
	}
	if _, err = in.Write([]byte("\r\nMagterm native console fixture\r\n")); err != nil {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		t.Fatal(err)
	}
	_ = in.Close()
	finished := make(chan error, 1)
	go func() { finished <- cmd.Wait() }()
	select {
	case e := <-finished:
		if e != nil {
			t.Fatalf("viewer exit: %v; stderr: %s", e, stderr.String())
		}
	case <-time.After(8 * time.Second):
		_ = cmd.Process.Kill()
		<-finished
		t.Fatal("viewer did not exit after input pipe closed")
	}
}

// The injector runs in its own process, attaches only to the fixture viewer's
// console and injects actual Windows input records (not mock PTY stdout).
func TestVisibleNativeInject(t *testing.T) {
	raw := os.Getenv("MAGTERM_TEST_VISIBLE_TARGET")
	if raw == "" {
		return
	}
	pid, err := strconv.ParseUint(raw, 10, 32)
	if err != nil {
		t.Fatal(err)
	}
	k := windows.NewLazySystemDLL("kernel32.dll")
	_, _, _ = k.NewProc("FreeConsole").Call()
	if ret, _, e := k.NewProc("AttachConsole").Call(uintptr(pid)); ret == 0 {
		t.Fatal("attach fixture console", e)
	}
	defer k.NewProc("FreeConsole").Call()
	in, err := os.OpenFile("CONIN$", os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer in.Close()
	var records []consoleInputRecord
	for _, ch := range utf16.Encode([]rune(os.Getenv("MAGTERM_TEST_VISIBLE_KEYS"))) {
		key, control := uint16(0xe7), uint32(0)
		if ch == 13 {
			key = 13
		}
		if ch == 3 {
			key = 67
			control = 8
		}
		records = append(records, consoleInputRecord{Kind: 1, Down: 1, Repeat: 1, Key: key, Char: ch, Control: control})
	}
	if len(records) == 0 {
		return
	}
	var n uint32
	ret, _, e := k.NewProc("WriteConsoleInputW").Call(in.Fd(), uintptr(unsafe.Pointer(&records[0])), uintptr(len(records)), uintptr(unsafe.Pointer(&n)))
	if ret == 0 || int(n) != len(records) {
		t.Fatalf("write console input: %d/%d: %v", n, len(records), e)
	}
}

type fixturePTY struct {
	writes  chan []byte
	stopped chan struct{}
	once    sync.Once
}

func (p *fixturePTY) Read([]byte) (int, error) { return 0, io.EOF }
func (p *fixturePTY) Write(b []byte) (int, error) {
	p.writes <- append([]byte(nil), b...)
	return len(b), nil
}
func (p *fixturePTY) Close() error                { return nil }
func (p *fixturePTY) Resize(uint16, uint16) error { return nil }
func (p *fixturePTY) PID() int                    { return 0 }
func (p *fixturePTY) Wait() (*int, string, error) { return nil, "", nil }
func (p *fixturePTY) Signal(string, bool) error   { p.once.Do(func() { close(p.stopped) }); return nil }

func TestVisibleNativeContinuous(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	lp := &fixturePTY{writes: make(chan []byte, 16), stopped: make(chan struct{})}
	events := make(chan InteractionEvent, 16)
	cmd := exec.Command(exe, "-test.run=^TestVisibleNativeChild$")
	cmd.Env = MergeEnv(os.Environ(), map[string]string{"MAGTERM_TEST_VISIBLE_CHILD": "1"})
	p, err := attachVisiblePTY(lp, func(e InteractionEvent) { events <- e }, cmd)
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	v := p.(VisibleInteraction)
	if started, e := v.ReplyInteraction("第一轮"); !started || e != nil {
		t.Fatal(started, e)
	}
	inject := func(keys string) {
		t.Helper()
		c := exec.Command(exe, "-test.run=^TestVisibleNativeInject$")
		c.Env = MergeEnv(os.Environ(), map[string]string{"MAGTERM_TEST_VISIBLE_TARGET": strconv.Itoa(cmd.Process.Pid), "MAGTERM_TEST_VISIBLE_KEYS": keys})
		c.SysProcAttr = &syscall.SysProcAttr{CreationFlags: windows.CREATE_NO_WINDOW}
		if b, e := c.CombinedOutput(); e != nil {
			t.Fatalf("inject %v: %s", e, b)
		}
	}
	expect := func(state, body string) {
		t.Helper()
		select {
		case e := <-events:
			if e.State != state || e.Text != body {
				t.Fatalf("event: %+v", e)
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("no %s input", state)
		}
	}
	stop, _ := v.BeginInteractionRead(10000)
	inject("j\r")
	expect("extended", "")
	inject("第一行\r第二行\r")
	defer stop(true)
	expect("answered", "第一行")
	expect("answered", "第二行")
	if started, e := v.ReplyInteraction("收到；继续"); started || e != nil {
		t.Fatal("reply reset input", started, e)
	}
	inject("第三行\r\x03")
	expect("answered", "第三行")
	expect("canceled", "")
	select {
	case <-lp.stopped:
	case <-time.After(5 * time.Second):
		t.Fatal("Ctrl+C did not close session")
	}
	select {
	case b := <-lp.writes:
		t.Fatalf("human dialogue entered shell: %q", b)
	default:
	}
}
