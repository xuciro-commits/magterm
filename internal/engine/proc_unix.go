//go:build !windows

package engine

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"magterm/internal/ptycore"
)

type localPTY interface {
	io.ReadWriteCloser
	Resize(cols, rows uint16) error
	PID() int
	Wait() (*int, string, error)
	Signal(sigUpper string, persistent bool) error
}

type unixLocalPTY struct {
	master *os.File
	cmd    *exec.Cmd
	rcDir  string
}

func (u *unixLocalPTY) Read(p []byte) (int, error)  { return u.master.Read(p) }
func (u *unixLocalPTY) Write(p []byte) (int, error) { return u.master.Write(p) }
func (u *unixLocalPTY) Resize(cols, rows uint16) error {
	return ptycore.ResizePTY(u.master, cols, rows)
}
func (u *unixLocalPTY) Close() error {
	err := u.master.Close()
	if u.rcDir != "" {
		_ = os.RemoveAll(u.rcDir)
		u.rcDir = ""
	}
	return err
}
func (u *unixLocalPTY) PID() int {
	if u.cmd != nil && u.cmd.Process != nil {
		return u.cmd.Process.Pid
	}
	return 0
}
func (u *unixLocalPTY) Wait() (*int, string, error) {
	wErr := u.cmd.Wait()
	_ = u.master.Close()
	if u.cmd.ProcessState != nil {
		if code, sigStr, ok := waitStatusSignal(u.cmd.ProcessState); ok {
			return code, sigStr, wErr
		}
		c := u.cmd.ProcessState.ExitCode()
		return &c, "", wErr
	}
	return nil, "", wErr
}
func (u *unixLocalPTY) Signal(sigUpper string, persistent bool) error {
	sig, ok := parseSignal(sigUpper)
	if !ok {
		return fmt.Errorf("不支持的信号：%s", sigUpper)
	}
	if persistent && sig == syscall.SIGINT {
		if fg, e := ptycore.ForegroundPgrp(u.master); e == nil && fg > 0 && fg != u.PID() {
			_ = syscall.Kill(-fg, syscall.SIGINT)
		} else {
			_, _ = u.master.Write([]byte{0x03})
		}
		return nil
	}
	if persistent && sig == syscall.SIGTSTP {
		if fg, e := ptycore.ForegroundPgrp(u.master); e == nil && fg > 0 && fg != u.PID() {
			_ = syscall.Kill(-fg, syscall.SIGTSTP)
		} else {
			_, _ = u.master.Write([]byte{0x1a})
		}
		return nil
	}
	if fg, e := ptycore.ForegroundPgrp(u.master); e == nil && fg > 0 && sig == syscall.SIGCONT {
		_ = syscall.Kill(-fg, syscall.SIGCONT)
	}
	_ = syscall.Kill(-u.PID(), sig)
	return nil
}

func startLocalPTY(s *Store, id string, j Job, envBase []string, localCmd string, beforeStart func() (bool, error)) (localPTY, bool, error) {
	ptyMaster, ptySlave, err := ptycore.OpenPTY(j.Spec.Cols, j.Spec.Rows)
	if err != nil {
		return nil, false, fmt.Errorf("创建伪终端 PTY 失败：%w", err)
	}
	var cmd *exec.Cmd
	var rcDir string
	if j.Persistent {
		sh := UserShell()
		rcDir = filepath.Join(s.Dir, "run", "rc-"+id)
		shArgs, rcEnv, rcErr := preparePersistentShellRC(rcDir, sh)
		if rcErr != nil {
			_ = ptySlave.Close()
			_ = ptyMaster.Close()
			return nil, false, rcErr
		}
		cmd = exec.Command(sh, shArgs...)
		envBase = mergeEnv(envBase, rcEnv)
	} else if j.Spec.Command != "" {
		cmd = exec.Command(UserShell(), "-lc", localCmd)
	} else {
		prog, e := lookupExecutableInEnv(j.Spec.Argv[0], envBase)
		if e != nil {
			_ = ptySlave.Close()
			_ = ptyMaster.Close()
			return nil, false, e
		}
		cmd = exec.Command(prog, j.Spec.Argv[1:]...)
	}
	envBase = mergeEnv(envBase, map[string]string{"TERM": "xterm-256color", "COLORTERM": "truecolor"})
	cmd.Dir = j.Spec.Cwd
	cmd.Env = envBase
	cmd.Stdin = ptySlave
	cmd.Stdout = ptySlave
	cmd.Stderr = ptySlave
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true, Setctty: true, Ctty: 0}

	ok, markErr := beforeStart()
	if markErr != nil || !ok {
		_ = ptySlave.Close()
		_ = ptyMaster.Close()
		if rcDir != "" {
			_ = os.RemoveAll(rcDir)
		}
		return nil, false, markErr
	}
	if err = cmd.Start(); err != nil {
		_ = ptySlave.Close()
		_ = ptyMaster.Close()
		if rcDir != "" {
			_ = os.RemoveAll(rcDir)
		}
		return nil, true, err
	}
	_ = ptySlave.Close()
	return &unixLocalPTY{master: ptyMaster, cmd: cmd, rcDir: rcDir}, true, nil
}

func setDetachedSysProcAttr(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
}

func setPgidSysProcAttr(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
}

func setSSHPTYSysProcAttr(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true, Setctty: true, Ctty: 0}
}

func killProcessGroup(pid int) {
	if pid > 0 {
		_ = syscall.Kill(-pid, syscall.SIGKILL)
	}
}

func terminateProcessGroupTerm(pid int) {
	if pid > 0 {
		_ = syscall.Kill(-pid, syscall.SIGTERM)
	}
}

func signalProcessGroup(pid int, sigUpper string) error {
	sig, ok := parseSignal(sigUpper)
	if !ok {
		return fmt.Errorf("不支持的信号：%s", sigUpper)
	}
	if pid > 0 {
		_ = syscall.Kill(-pid, sig)
	}
	return nil
}

func normalizeSignalName(name string) (string, bool) {
	sig, ok := parseSignal(name)
	if !ok {
		return "", false
	}
	return signalName(sig), true
}

func signalNameFromExitOffset(offset int) string {
	return signalName(syscall.Signal(offset))
}

func waitStatusSignal(ps *os.ProcessState) (*int, string, bool) {
	if ps == nil {
		return nil, "", false
	}
	if wst, ok := ps.Sys().(syscall.WaitStatus); ok && wst.Signaled() {
		sigStr := signalName(wst.Signal())
		c := 128 + int(wst.Signal())
		return &c, sigStr, true
	}
	return nil, "", false
}

func buildLocalShellCommand(sh, command string, persistent bool) *exec.Cmd {
	if persistent {
		return exec.Command(sh, "-l")
	}
	return exec.Command(sh, "-lc", command)
}

func persistentPipePromptMarker(_ string) string {
	return "printf '\\033]133;D;%d;%s\\007' \"$?\" \"$PWD\"\n"
}

func (s *Store) controlSocketPath(id string) (string, error) {
	sum := sha256.Sum256([]byte(s.Dir))
	sockDir := fmt.Sprintf("/tmp/qr-%d-%s", os.Getuid(), hex.EncodeToString(sum[:4]))
	if err := os.MkdirAll(sockDir, 0700); err != nil {
		return "", err
	}
	_ = os.Chmod(sockDir, 0700)
	shortID := id
	if len(shortID) > 16 {
		shortID = shortID[:16]
	}
	return filepath.Join(sockDir, shortID+".s"), nil
}

func (s *Store) listenWorkerControl(id string) (net.Listener, func(http.Handler) http.Handler, func(), error) {
	sockPath, err := s.controlSocketPath(id)
	if err != nil {
		return nil, nil, nil, err
	}
	_ = os.Remove(sockPath)
	ln, err := net.Listen("unix", sockPath)
	if err != nil {
		return nil, nil, nil, err
	}
	_ = os.Chmod(sockPath, 0600)
	cleanup := func() {
		_ = ln.Close()
		_ = os.Remove(sockPath)
	}
	wrap := func(h http.Handler) http.Handler { return h }
	return ln, wrap, cleanup, nil
}

func (s *Store) controlClientWithTimeout(id string, timeout time.Duration) (*http.Client, error) {
	sockPath, err := s.controlSocketPath(id)
	if err != nil {
		return nil, err
	}
	if _, err := os.Stat(sockPath); err != nil {
		return nil, errors.New("进程控制通道已关闭（任务可能已结束）")
	}
	tr := &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return (&net.Dialer{Timeout: 2 * time.Second}).DialContext(ctx, "unix", sockPath)
		},
	}
	return &http.Client{Transport: tr, Timeout: timeout}, nil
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

func preparePersistentShellRC(rcDir, shellPath string) (args []string, extraEnv map[string]string, err error) {
	if err = os.MkdirAll(rcDir, 0700); err != nil {
		return nil, nil, err
	}
	base := filepath.Base(shellPath)
	switch base {
	case "zsh":
		zshenv := "[[ -f \"$HOME/.zshenv\" ]] && source \"$HOME/.zshenv\"\n"
		zprofile := "[[ -f \"$HOME/.zprofile\" ]] && source \"$HOME/.zprofile\"\n"
		zshrc := `export ZDOTDIR="$HOME"
unsetopt PROMPT_SP
[[ -f "$HOME/.zshrc" ]] && source "$HOME/.zshrc"
unsetopt PROMPT_SP
__mt_precmd() {
  local ec=$?
  printf '\033]133;D;%d;%s\007' "$ec" "$PWD"
}
typeset -ga precmd_functions
if (( ! ${precmd_functions[(I)__mt_precmd]} )); then
  precmd_functions+=(__mt_precmd)
fi
`
		if err = os.WriteFile(filepath.Join(rcDir, ".zshenv"), []byte(zshenv), 0600); err != nil {
			return nil, nil, err
		}
		if err = os.WriteFile(filepath.Join(rcDir, ".zprofile"), []byte(zprofile), 0600); err != nil {
			return nil, nil, err
		}
		if err = os.WriteFile(filepath.Join(rcDir, ".zshrc"), []byte(zshrc), 0600); err != nil {
			return nil, nil, err
		}
		return []string{"-il"}, map[string]string{
			"ZDOTDIR":                rcDir,
			"SHELL_SESSIONS_DISABLE": "1",
		}, nil
	case "bash":
		rcFile := filepath.Join(rcDir, "bashrc")
		bashrc := `[[ -f /etc/profile ]] && source /etc/profile
if [[ -f "$HOME/.bash_profile" ]]; then
  source "$HOME/.bash_profile"
elif [[ -f "$HOME/.bashrc" ]]; then
  source "$HOME/.bashrc"
fi
__mt_pc() {
  local ec=$?
  printf '\033]133;D;%d;%s\007' "$ec" "$PWD"
}
PROMPT_COMMAND="__mt_pc${PROMPT_COMMAND:+;$PROMPT_COMMAND}"
`
		if err = os.WriteFile(rcFile, []byte(bashrc), 0600); err != nil {
			return nil, nil, err
		}
		return []string{"--rcfile", rcFile, "-i"}, map[string]string{
			"SHELL_SESSIONS_DISABLE": "1",
		}, nil
	default:
		return []string{"-i"}, nil, nil
	}
}

func startSSHPTY(cols, rows uint16, sshBin string, args []string, env []string, beforeStart func() (bool, error)) (localPTY, bool, error) {
	ptyMaster, ptySlave, err := ptycore.OpenPTY(cols, rows)
	if err != nil {
		return nil, false, fmt.Errorf("创建伪终端 PTY 失败：%w", err)
	}
	ok, markErr := beforeStart()
	if markErr != nil || !ok {
		_ = ptySlave.Close()
		_ = ptyMaster.Close()
		return nil, false, markErr
	}
	cmd := exec.Command(sshBin, args...)
	cmd.Env = env
	cmd.Stdin = ptySlave
	cmd.Stdout = ptySlave
	cmd.Stderr = ptySlave
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true, Setctty: true, Ctty: 0}
	if err := cmd.Start(); err != nil {
		_ = ptySlave.Close()
		_ = ptyMaster.Close()
		return nil, true, err
	}
	_ = ptySlave.Close()
	return &unixLocalPTY{master: ptyMaster, cmd: cmd}, true, nil
}
