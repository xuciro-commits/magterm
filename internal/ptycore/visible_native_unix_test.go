//go:build darwin || linux

package ptycore

import (
	"golang.org/x/sys/unix"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestVisibleUnixViewerChild(t *testing.T) {
	if path := os.Getenv("MAGTERM_TEST_UNIX_VIEW"); path != "" {
		if err := RunVisibleTerminalView(path); err != nil {
			os.Exit(1)
		}
		os.Exit(0)
	}
}
func TestVisibleUnixNativeTTY(t *testing.T) {
	master, slave, e := OpenPTY(120, 36)
	if e != nil {
		t.Fatal(e)
	}
	defer master.Close()
	defer slave.Close()
	path := filepath.Join(t.TempDir(), "io")
	// Darwin sockaddr_un path limit; shorten long testing temporary paths.
	if len(path) > 90 {
		d, e := os.MkdirTemp("/tmp", "mt-vtest-")
		if e != nil {
			t.Fatal(e)
		}
		defer os.RemoveAll(d)
		path = filepath.Join(d, "io")
	}
	ln, e := net.ListenUnix("unix", &net.UnixAddr{Name: path, Net: "unix"})
	if e != nil {
		t.Fatal(e)
	}
	defer ln.Close()
	_ = ln.SetDeadline(time.Now().Add(5 * time.Second))
	exe, e := os.Executable()
	if e != nil {
		t.Fatal(e)
	}
	cmd := exec.Command(exe, "-test.run=^TestVisibleUnixViewerChild$")
	cmd.Env = MergeEnv(os.Environ(), map[string]string{"MAGTERM_TEST_UNIX_VIEW": path})
	cmd.Stdin = slave
	cmd.Stdout = slave
	cmd.Stderr = slave
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true, Setctty: true, Ctty: 0}
	if e = cmd.Start(); e != nil {
		t.Fatal(e)
	}
	defer cmd.Process.Kill()
	_ = slave.Close()
	c, e := ln.AcceptUnix()
	if e != nil {
		t.Fatal(e)
	}
	defer c.Close()
	_ = c.SetReadDeadline(time.Now().Add(5 * time.Second))
	b := make([]byte, 1)
	if _, e = io.ReadFull(c, b); e != nil || b[0] != 1 {
		t.Fatal("handshake", b, e)
	}
	keys := []byte("中文\rj\r\x03")
	if _, e = master.Write(keys); e != nil {
		t.Fatal(e)
	}
	got := make([]byte, len(keys))
	if _, e = io.ReadFull(c, got); e != nil || string(got) != string(keys) {
		t.Fatalf("native keyboard got %q err %v", got, e)
	}
	// Verify the actual viewer writes the system countdown into the
	// real terminal's output, not just an OSC title.
	v := newVisiblePTY(nil, nil, nil, nil, func(InteractionEvent) {})
	if _, e = v.ReplyInteraction("现场倒计时", InteractionPolicy{InitialS: 5, MaxS: 60}); e != nil {
		t.Fatal(e)
	}
	stop, _ := v.BeginInteractionRead(5000)
	for {
		select {
		case b := <-v.queue:
			if _, e = c.Write(b); e != nil {
				t.Fatal(e)
			}
		default:
			goto flushed
		}
	}
flushed:
	fd := int(master.Fd())
	if e = unix.SetNonblock(fd, true); e != nil {
		t.Fatal(e)
	}
	var screen strings.Builder
	deadline := time.Now().Add(3 * time.Second)
	var buf [4096]byte
	for !strings.Contains(screen.String(), "[IO 05s] > ") {
		n, re := unix.Read(fd, buf[:])
		if n > 0 {
			screen.Write(buf[:n])
		}
		if re != nil && re != unix.EAGAIN && re != unix.EINTR {
			t.Fatal(re)
		}
		if time.Now().After(deadline) {
			t.Fatal("countdown not printed to native TTY", screen.String())
		}
		if n <= 0 {
			time.Sleep(10 * time.Millisecond)
		}
	}
	stop(false)
	_ = c.Close()
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	select {
	case e = <-done:
		if e != nil {
			t.Fatal(e)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("viewer failed to exit while waiting for input")
	}
}
