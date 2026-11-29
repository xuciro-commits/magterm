//go:build darwin || linux

package engine

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"time"
)

var (
	loginEnvMu     sync.Mutex
	cachedLoginEnv []string
)

func cleanEnv() []string {
	home, _ := os.UserHomeDir()
	path := "/opt/homebrew/bin:/usr/local/bin:/usr/local/go/bin:" + filepath.Join(home, "go/bin") + ":" + filepath.Join(home, ".cargo/bin") + ":" + filepath.Join(home, ".local/bin") + ":/usr/bin:/bin:/usr/sbin:/sbin"
	u := os.Getenv("USER")
	if u == "" {
		if cu, err := user.Current(); err == nil {
			u = cu.Username
		}
	}
	out := []string{
		"HOME=" + home,
		"PATH=" + path,
		"LANG=en_US.UTF-8",
		"SHELL=" + UserShell(),
		"TERM=xterm-256color",
	}
	if u != "" {
		out = append(out, "USER="+u, "LOGNAME="+u)
	}
	if sock := os.Getenv("SSH_AUTH_SOCK"); sock != "" {
		out = append(out, "SSH_AUTH_SOCK="+sock)
	}
	if tmp := os.Getenv("TMPDIR"); tmp != "" {
		out = append(out, "TMPDIR="+tmp)
	}
	return out
}

func UserShell() string {
	if sh := strings.TrimSpace(os.Getenv("SHELL")); sh != "" && filepath.IsAbs(sh) {
		if st, err := os.Stat(sh); err == nil && !st.IsDir() && st.Mode()&0111 != 0 {
			return sh
		}
	}
	candidates := []string{"/bin/zsh", "/bin/bash", "/bin/sh"}
	if runtime.GOOS == "linux" {
		candidates = []string{"/bin/bash", "/usr/bin/zsh", "/bin/zsh", "/bin/sh"}
	}
	for _, c := range candidates {
		if st, err := os.Stat(c); err == nil && !st.IsDir() && st.Mode()&0111 != 0 {
			return c
		}
	}
	return "/bin/sh"
}

func probeUserLoginEnv() []string {
	base := cleanEnv()
	sh := UserShell()
	const sentinel = "__QUICKRUN_LOGIN_ENV_BEGIN__"
	ctx, cancel := context.WithTimeout(context.Background(), 3500*time.Millisecond)
	defer cancel()

	// Use login shell (-lc) to inherit /etc/paths, Homebrew, ~/.zprofile, ~/.bash_profile, etc.
	cmd := exec.CommandContext(ctx, sh, "-lc", "printf '"+sentinel+"\\0'; /usr/bin/env -0")
	cmd.Env = append(slices.Clone(base), "TERM=dumb")
	cmd.Stdin = nil
	out, err := cmd.Output()
	if err != nil {
		return base
	}
	idx := bytes.Index(out, []byte(sentinel+"\x00"))
	if idx < 0 {
		return base
	}
	raw := out[idx+len(sentinel)+1:]
	parsed := map[string]string{}
	for _, entry := range bytes.Split(raw, []byte{0}) {
		if len(entry) == 0 {
			continue
		}
		k, v, ok := strings.Cut(string(entry), "=")
		if !ok || k == "" {
			continue
		}
		if strings.HasPrefix(k, "QUICKRUN_") || k == "_" || k == "SHLVL" || k == "PWD" || k == "OLDPWD" {
			continue
		}
		parsed[k] = v
	}
	if len(parsed) == 0 {
		return base
	}
	for _, b := range base {
		k, v, _ := strings.Cut(b, "=")
		if _, exists := parsed[k]; !exists {
			parsed[k] = v
		}
	}
	parsed["TERM"] = "xterm-256color"
	delete(parsed, "NO_COLOR")

	keys := make([]string, 0, len(parsed))
	for k := range parsed {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	res := make([]string, 0, len(keys))
	for _, k := range keys {
		res = append(res, k+"="+parsed[k])
	}
	return res
}

func LoginEnv() []string {
	loginEnvMu.Lock()
	defer loginEnvMu.Unlock()
	if cachedLoginEnv == nil {
		cachedLoginEnv = probeUserLoginEnv()
	}
	return slices.Clone(cachedLoginEnv)
}

func RefreshLoginEnv() []string {
	loginEnvMu.Lock()
	defer loginEnvMu.Unlock()
	cachedLoginEnv = probeUserLoginEnv()
	return slices.Clone(cachedLoginEnv)
}

func lookupExecutableInEnv(name string, env []string) (string, error) {
	if strings.ContainsRune(name, filepath.Separator) {
		if st, err := os.Stat(name); err == nil && !st.IsDir() && st.Mode()&0111 != 0 {
			return name, nil
		}
		return "", fmt.Errorf("未找到可执行程序 %q", name)
	}
	var pathVal string
	for _, kv := range env {
		if after, ok := strings.CutPrefix(kv, "PATH="); ok {
			pathVal = after
			break
		}
	}
	if pathVal == "" {
		pathVal = "/opt/homebrew/bin:/usr/local/bin:/usr/bin:/bin:/usr/sbin:/sbin"
	}
	for _, dir := range filepath.SplitList(pathVal) {
		if dir == "" {
			continue
		}
		p := filepath.Join(dir, name)
		if st, err := os.Stat(p); err == nil && !st.IsDir() && st.Mode()&0111 != 0 {
			return p, nil
		}
	}
	return "", fmt.Errorf("在登录环境 PATH 中未找到程序 %q", name)
}

func executable(name string) (string, error) {
	return lookupExecutableInEnv(name, LoginEnv())
}
