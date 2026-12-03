//go:build windows

package engine

import (
	"fmt"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"slices"
	"strings"
	"sync"
)

var (
	loginEnvMu     sync.Mutex
	cachedLoginEnv []string
)

func UserShell() string {
	if sh := strings.TrimSpace(os.Getenv("MAGTERM_SHELL")); sh != "" && filepath.IsAbs(sh) {
		if st, err := os.Stat(sh); err == nil && !st.IsDir() {
			return sh
		}
	}
	if p, err := exec.LookPath("pwsh.exe"); err == nil && p != "" {
		return p
	}
	for _, pf := range []string{os.Getenv("ProgramFiles"), `C:\Program Files`} {
		if pf == "" {
			continue
		}
		cand := filepath.Join(pf, "PowerShell", "7", "pwsh.exe")
		if st, err := os.Stat(cand); err == nil && !st.IsDir() {
			return cand
		}
	}
	sysRoot := os.Getenv("SystemRoot")
	if sysRoot == "" {
		sysRoot = `C:\Windows`
	}
	ps := filepath.Join(sysRoot, "System32", "WindowsPowerShell", "v1.0", "powershell.exe")
	if st, err := os.Stat(ps); err == nil && !st.IsDir() {
		return ps
	}
	if p, err := exec.LookPath("powershell.exe"); err == nil && p != "" {
		return p
	}
	if cs := strings.TrimSpace(os.Getenv("ComSpec")); cs != "" {
		if st, err := os.Stat(cs); err == nil && !st.IsDir() {
			return cs
		}
	}
	return filepath.Join(sysRoot, "System32", "cmd.exe")
}

func cleanEnv() []string {
	home, _ := os.UserHomeDir()
	sysRoot := os.Getenv("SystemRoot")
	if sysRoot == "" {
		sysRoot = `C:\Windows`
	}
	comSpec := os.Getenv("ComSpec")
	if comSpec == "" {
		comSpec = filepath.Join(sysRoot, "System32", "cmd.exe")
	}
	pathExt := os.Getenv("PATHEXT")
	if pathExt == "" {
		pathExt = ".COM;.EXE;.BAT;.CMD;.VBS;.JS;.WS;.MSC;.PS1"
	}
	basePath := os.Getenv("PATH")
	extraDirs := []string{
		filepath.Join(home, ".local", "bin"),
		filepath.Join(home, "AppData", "Local", "Magterm", "bin"),
		filepath.Join(home, "go", "bin"),
		filepath.Join(home, ".cargo", "bin"),
		filepath.Join(home, "AppData", "Roaming", "npm"),
		filepath.Join(sysRoot, "System32"),
		filepath.Join(sysRoot, "System32", "Wbem"),
		filepath.Join(sysRoot, "System32", "WindowsPowerShell", "v1.0"),
		filepath.Join(sysRoot, "System32", "OpenSSH"),
	}
	seenDir := map[string]bool{}
	var pathParts []string
	for _, d := range append(filepath.SplitList(basePath), extraDirs...) {
		d = strings.TrimSpace(d)
		if d == "" {
			continue
		}
		key := strings.ToLower(filepath.Clean(d))
		if !seenDir[key] {
			seenDir[key] = true
			pathParts = append(pathParts, d)
		}
	}
	u := os.Getenv("USERNAME")
	if u == "" {
		if cu, err := user.Current(); err == nil {
			u = cu.Username
		}
	}
	tmp := os.TempDir()
	kv := map[string]string{
		"SystemRoot": sysRoot,
		"WINDIR":     sysRoot,
		"ComSpec":    comSpec,
		"PATHEXT":    pathExt,
		"PATH":       strings.Join(pathParts, string(os.PathListSeparator)),
		"HOME":       home,
		"USERPROFILE": func() string {
			if v := os.Getenv("USERPROFILE"); v != "" {
				return v
			}
			return home
		}(),
		"TEMP":  tmp,
		"TMP":   tmp,
		"SHELL": UserShell(),
		"TERM":  "xterm-256color",
	}
	if u != "" {
		kv["USERNAME"] = u
		kv["USER"] = u
	}
	for _, passKey := range []string{
		"APPDATA", "LOCALAPPDATA", "PROGRAMDATA", "ProgramFiles", "ProgramFiles(x86)",
		"CommonProgramFiles", "CommonProgramFiles(x86)", "SystemDrive", "HOMEDRIVE", "HOMEPATH",
		"COMPUTERNAME", "USERDOMAIN", "OS", "PROCESSOR_ARCHITECTURE", "NUMBER_OF_PROCESSORS",
		"SSH_AUTH_SOCK",
	} {
		if v := os.Getenv(passKey); v != "" {
			kv[passKey] = v
		}
	}
	keys := make([]string, 0, len(kv))
	for k := range kv {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	out := make([]string, 0, len(keys))
	for _, k := range keys {
		out = append(out, k+"="+kv[k])
	}
	return out
}

func probeUserLoginEnv() []string {
	parsed := map[string]string{}
	for _, entry := range os.Environ() {
		k, v, ok := strings.Cut(entry, "=")
		if !ok || k == "" || strings.HasPrefix(strings.ToUpper(k), "MAGTERM_") {
			continue
		}
		parsed[k] = v
	}
	for _, b := range cleanEnv() {
		k, v, _ := strings.Cut(b, "=")
		if strings.EqualFold(k, "PATH") {
			// Ensure essential system & user tool paths are always present
			parsed["PATH"] = v
			continue
		}
		exists := false
		for pk := range parsed {
			if strings.EqualFold(pk, k) {
				exists = true
				break
			}
		}
		if !exists {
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
	var pathVal, pathExt string
	for _, kv := range env {
		k, v, ok := strings.Cut(kv, "=")
		if !ok {
			continue
		}
		if strings.EqualFold(k, "PATH") {
			pathVal = v
		} else if strings.EqualFold(k, "PATHEXT") {
			pathExt = v
		}
	}
	if pathExt == "" {
		pathExt = ".COM;.EXE;.BAT;.CMD;.PS1"
	}
	exts := []string{""}
	hasExt := filepath.Ext(name) != ""
	for _, e := range strings.Split(pathExt, ";") {
		e = strings.TrimSpace(e)
		if e != "" {
			if !strings.HasPrefix(e, ".") {
				e = "." + e
			}
			exts = append(exts, strings.ToLower(e))
		}
	}
	checkCandidate := func(base string) (string, bool) {
		if hasExt {
			if st, err := os.Stat(base); err == nil && !st.IsDir() {
				return base, true
			}
		}
		for _, ext := range exts {
			if ext == "" && hasExt {
				continue
			}
			cand := base + ext
			if st, err := os.Stat(cand); err == nil && !st.IsDir() {
				return cand, true
			}
		}
		return "", false
	}

	if strings.ContainsAny(name, `/\`) || filepath.VolumeName(name) != "" {
		if found, ok := checkCandidate(name); ok {
			return found, nil
		}
		return "", fmt.Errorf("未找到可执行程序 %q", name)
	}
	for _, dir := range filepath.SplitList(pathVal) {
		dir = strings.TrimSpace(dir)
		if dir == "" {
			continue
		}
		if found, ok := checkCandidate(filepath.Join(dir, name)); ok {
			return found, nil
		}
	}
	if p, err := exec.LookPath(name); err == nil && p != "" {
		return p, nil
	}
	return "", fmt.Errorf("在登录环境 PATH 中未找到程序 %q", name)
}

func executable(name string) (string, error) {
	return lookupExecutableInEnv(name, LoginEnv())
}
