//go:build !windows

package ptycore

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
)

type unixPTY struct {
	master    *os.File
	cmd       *exec.Cmd
	rcDir     string
	closeOnce sync.Once
	closeErr  error
}

func (u *unixPTY) Read(p []byte) (int, error)     { return u.master.Read(p) }
func (u *unixPTY) Write(p []byte) (int, error)    { return u.master.Write(p) }
func (u *unixPTY) Resize(cols, rows uint16) error { return resizePTY(u.master, cols, rows) }
func (u *unixPTY) PID() int {
	if u.cmd != nil && u.cmd.Process != nil {
		return u.cmd.Process.Pid
	}
	return 0
}

func (u *unixPTY) Close() error {
	u.closeOnce.Do(func() {
		u.closeErr = u.master.Close()
		if u.rcDir != "" {
			_ = os.RemoveAll(u.rcDir)
		}
	})
	return u.closeErr
}

func (u *unixPTY) Wait() (*int, string, error) {
	wErr := u.cmd.Wait()
	_ = u.Close()
	if u.cmd.ProcessState != nil {
		if wst, ok := u.cmd.ProcessState.Sys().(syscall.WaitStatus); ok && wst.Signaled() {
			sigStr := signalName(wst.Signal())
			c := 128 + int(wst.Signal())
			return &c, sigStr, wErr
		}
		c := u.cmd.ProcessState.ExitCode()
		return &c, "", wErr
	}
	return nil, "", wErr
}

func (u *unixPTY) Signal(sigUpper string, persistent bool) error {
	sig, ok := parseSignal(sigUpper)
	if !ok {
		return fmt.Errorf("不支持的信号：%s", sigUpper)
	}
	if persistent && sig == syscall.SIGINT {
		if fg, e := ptyForegroundPgrp(u.master); e == nil && fg > 0 && fg != u.PID() {
			_ = syscall.Kill(-fg, syscall.SIGINT)
		} else {
			_, _ = u.master.Write([]byte{0x03})
		}
		return nil
	}
	if persistent && sig == syscall.SIGTSTP {
		if fg, e := ptyForegroundPgrp(u.master); e == nil && fg > 0 && fg != u.PID() {
			_ = syscall.Kill(-fg, syscall.SIGTSTP)
		} else {
			_, _ = u.master.Write([]byte{0x1a})
		}
		return nil
	}
	if fg, e := ptyForegroundPgrp(u.master); e == nil && fg > 0 && sig == syscall.SIGCONT {
		_ = syscall.Kill(-fg, syscall.SIGCONT)
	}
	_ = syscall.Kill(-u.PID(), sig)
	return nil
}

func StartLocalPTY(sp LaunchSpec) (LocalPTY, error) {
	ptyMaster, ptySlave, err := openPTY(sp.Cols, sp.Rows)
	if err != nil {
		return nil, fmt.Errorf("创建伪终端 PTY 失败：%w", err)
	}
	envBase := MergeEnv(sp.Env, map[string]string{"TERM": "xterm-256color", "COLORTERM": "truecolor"})
	var cmd *exec.Cmd
	var rcDir string
	if sp.Persistent {
		sh := UserShell()
		rcDir = filepath.Join(sp.Dir, "run", "rc-"+sp.ID)
		_ = os.MkdirAll(rcDir, 0700)
		cmd = exec.Command(sh, "-i")
	} else if sp.Command != "" {
		cmd = exec.Command(UserShell(), "-lc", sp.Command)
	} else {
		cmd = exec.Command(sp.Argv[0], sp.Argv[1:]...)
	}
	cmd.Dir = sp.Cwd
	cmd.Env = envBase
	cmd.Stdin = ptySlave
	cmd.Stdout = ptySlave
	cmd.Stderr = ptySlave
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true, Setctty: true, Ctty: 0}
	if err = cmd.Start(); err != nil {
		_ = ptySlave.Close()
		_ = ptyMaster.Close()
		if rcDir != "" {
			_ = os.RemoveAll(rcDir)
		}
		return nil, err
	}
	_ = ptySlave.Close()
	return &unixPTY{master: ptyMaster, cmd: cmd, rcDir: rcDir}, nil
}

func BuildShellCommand(sh, command string, persistent bool) *exec.Cmd {
	if persistent {
		return exec.Command(sh, "-l")
	}
	return exec.Command(sh, "-lc", command)
}

func SetPgidAttr(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
}

func SignalProcessGroup(pid int, sigUpper string) error {
	sig, ok := parseSignal(sigUpper)
	if !ok {
		return fmt.Errorf("不支持的信号：%s", sigUpper)
	}
	if pid > 0 {
		_ = syscall.Kill(-pid, sig)
	}
	return nil
}

func KillProcessGroup(pid int) {
	if pid > 0 {
		_ = syscall.Kill(-pid, syscall.SIGKILL)
	}
}

func signalName(sig syscall.Signal) string {
	switch sig {
	case syscall.SIGINT:
		return "SIGINT"
	case syscall.SIGTERM:
		return "SIGTERM"
	case syscall.SIGKILL:
		return "SIGKILL"
	case syscall.SIGHUP:
		return "SIGHUP"
	case syscall.SIGQUIT:
		return "SIGQUIT"
	case syscall.SIGTSTP:
		return "SIGTSTP"
	case syscall.SIGCONT:
		return "SIGCONT"
	default:
		return fmt.Sprintf("SIG(%d)", int(sig))
	}
}

func parseSignal(name string) (syscall.Signal, bool) {
	switch strings.ToUpper(strings.TrimSpace(name)) {
	case "INT", "SIGINT":
		return syscall.SIGINT, true
	case "TSTP", "SIGTSTP":
		return syscall.SIGTSTP, true
	case "CONT", "SIGCONT":
		return syscall.SIGCONT, true
	case "TERM", "SIGTERM":
		return syscall.SIGTERM, true
	case "KILL", "SIGKILL":
		return syscall.SIGKILL, true
	case "HUP", "SIGHUP":
		return syscall.SIGHUP, true
	case "QUIT", "SIGQUIT":
		return syscall.SIGQUIT, true
	default:
		return 0, false
	}
}
