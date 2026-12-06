//go:build windows

package ptycore

import (
	"bytes"
	"fmt"
	"io"
	"os"
	"os/exec"
	"syscall"
	"testing"
	"time"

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
