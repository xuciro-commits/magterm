//go:build darwin || linux

package ptycore

import (
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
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
