package ptycore

import (
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
)

type LocalPTY interface {
	io.ReadWriteCloser
	Resize(cols, rows uint16) error
	PID() int
	Wait() (*int, string, error)
	Signal(sigUpper string, persistent bool) error
}

type LaunchSpec struct {
	ID         string
	Dir        string
	Cwd        string
	Command    string
	Argv       []string
	Env        []string
	Cols       uint16
	Rows       uint16
	Persistent bool
}

func DefaultDir() string {
	if d := strings.TrimSpace(os.Getenv("MAGTERM_HOME")); d != "" {
		return d
	}
	if runtime.GOOS == "windows" {
		if appData := os.Getenv("APPDATA"); appData != "" {
			return filepath.Join(appData, "Magterm")
		}
	}
	home, _ := os.UserHomeDir()
	if home == "" {
		return filepath.Join(os.TempDir(), ".magterm")
	}
	return filepath.Join(home, ".magterm")
}

func UserShell() string {
	if runtime.GOOS == "windows" {
		if p, err := exec.LookPath("pwsh.exe"); err == nil && p != "" {
			return p
		}
		if sysRoot := os.Getenv("SystemRoot"); sysRoot != "" {
			ps := filepath.Join(sysRoot, "System32", "WindowsPowerShell", "v1.0", "powershell.exe")
			if _, err := os.Stat(ps); err == nil {
				return ps
			}
		}
		if p, err := exec.LookPath("powershell.exe"); err == nil && p != "" {
			return p
		}
		return "cmd.exe"
	}
	if sh := strings.TrimSpace(os.Getenv("SHELL")); sh != "" {
		if _, err := os.Stat(sh); err == nil {
			return sh
		}
	}
	for _, cand := range []string{"/bin/zsh", "/bin/bash", "/bin/sh"} {
		if _, err := os.Stat(cand); err == nil {
			return cand
		}
	}
	return "/bin/sh"
}

func MergeEnv(base []string, extra map[string]string) []string {
	if len(extra) == 0 {
		return append([]string(nil), base...)
	}
	out := make([]string, 0, len(base)+len(extra))
	seen := make(map[string]bool, len(extra))
	for _, kv := range base {
		k, _, _ := strings.Cut(kv, "=")
		keyCmp := k
		if runtime.GOOS == "windows" {
			keyCmp = strings.ToUpper(k)
		}
		for ek, ev := range extra {
			ekCmp := ek
			if runtime.GOOS == "windows" {
				ekCmp = strings.ToUpper(ek)
			}
			if ekCmp == keyCmp {
				out = append(out, ek+"="+ev)
				seen[ekCmp] = true
				goto nextBase
			}
		}
		out = append(out, kv)
	nextBase:
	}
	for ek, ev := range extra {
		ekCmp := ek
		if runtime.GOOS == "windows" {
			ekCmp = strings.ToUpper(ek)
		}
		if !seen[ekCmp] {
			out = append(out, ek+"="+ev)
		}
	}
	return out
}

// ResolveExecTimeout is the public exec timeout contract shared by native
// gateway and endpoint. A resolved zero means explicitly unlimited.
func ResolveExecTimeout(timeout *int, noTimeout, background, keepStdin bool) (int, error) {
	if noTimeout {
		return 0, nil
	}
	if timeout != nil {
		if *timeout < 0 || int64(*timeout) > 9223372036 {
			return 0, errors.New("超时秒数超出有效范围")
		}
		return *timeout, nil
	}
	if background || keepStdin {
		return 0, nil
	}
	return 600, nil
}
