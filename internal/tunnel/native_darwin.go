package tunnel

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"magterm/internal/engine"
)

func (n *native) Available() bool { return n.bin != "" && n.exe != "" }
func (n *native) target(t engine.Tunnel) string {
	return "gui/" + strconv.Itoa(os.Getuid()) + "/" + n.label(t)
}
func launch(args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "/bin/launchctl", args...)
	cmd.Env = cleanEnv()
	b, e := cmd.CombinedOutput()
	return string(b), e
}

var xmlEscaper = strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;", `"`, "&quot;", "'", "&apos;")

func (n *native) loaded(t engine.Tunnel) (bool, int) {
	b, e := launch("print", n.target(t))
	if e != nil {
		return false, 0
	}
	for _, line := range strings.Split(b, "\n") {
		rest, ok := strings.CutPrefix(strings.TrimSpace(line), "pid = ")
		if !ok || rest == "" {
			continue
		}
		allDigits := true
		for i := 0; i < len(rest); i++ {
			if rest[i] < '0' || rest[i] > '9' {
				allDigits = false
				break
			}
		}
		if allDigits {
			pid, _ := strconv.Atoi(rest)
			return true, pid
		}
	}
	return true, 0
}
func x(s string) string { return xmlEscaper.Replace(s) }

// runtimeRevision binds a loaded LaunchAgent to the executable and profile
// it was started with. The public version alone is insufficient for rebuilds.
func (n *native) runtimeRevision(t engine.Tunnel) (string, error) {
	h := sha256.New()
	_, _ = fmt.Fprintf(h, "magterm-tunnel-runtime-v1\x00%s\x00%s\x00%s\x00", n.base, n.bin, n.exe)
	_, _ = h.Write(n.profileBytes(t))
	for _, p := range []string{n.exe, n.bin} {
		f, err := os.Open(p)
		if err != nil {
			return "", err
		}
		digest := sha256.New()
		_, err = io.Copy(digest, f)
		_ = f.Close()
		if err != nil {
			return "", err
		}
		_, _ = h.Write(digest.Sum(nil))
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

func (n *native) revisionFile(t engine.Tunnel) string {
	return filepath.Join(n.dir(t), "runtime.revision")
}

func (n *native) runtimeCurrent(t engine.Tunnel, revision string) bool {
	saved, err := os.ReadFile(n.revisionFile(t))
	if err != nil || strings.TrimSpace(string(saved)) != revision {
		return false
	}
	profile, err := os.ReadFile(n.profile(t))
	return err == nil && bytes.Equal(profile, n.profileBytes(t))
}

func (n *native) Start(t engine.Tunnel) error {
	if !n.Available() {
		return errors.New("未安装官方 tunnel-client")
	}
	if t.Revoked {
		return engine.ErrDenied
	}
	dir := n.dir(t)
	for _, name := range []string{"runtime.key", "mcp.token"} {
		st, e := os.Stat(filepath.Join(dir, name))
		if e != nil || st.Mode().Perm()&0077 != 0 {
			return errors.New("连接凭据缺失或文件权限不安全")
		}
	}
	revision, err := n.runtimeRevision(t)
	if err != nil {
		return fmt.Errorf("无法确认隧道运行制品版本: %w", err)
	}
	if loaded, _ := n.loaded(t); loaded {
		if n.runtimeCurrent(t, revision) {
			return nil
		}
		// The old tunnel owns the old stdio process. Reloading just the
		// daemon cannot update that process. Preserve the existing grants.
		if err := n.Stop(t); err != nil {
			return err
		}
	}
	if e := privateWrite(n.profile(t), n.profileBytes(t)); e != nil {
		return e
	}
	_ = os.Remove(n.healthFile(t))
	log := filepath.Join(dir, "tunnel.log")
	if st, e := os.Stat(log); e == nil && st.Size() > 4<<20 {
		_ = os.Remove(log + ".1")
		_ = os.Rename(log, log+".1")
	}
	if f, e := os.OpenFile(log, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600); e != nil {
		return e
	} else {
		_ = f.Close()
	}
	home, _ := os.UserHomeDir()
	plist := fmt.Sprintf(`<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0"><dict>
<key>Label</key><string>%s</string>
<key>ProgramArguments</key><array><string>/usr/bin/env</string><string>-i</string><string>HOME=%s</string><string>PATH=/opt/homebrew/bin:/usr/local/bin:/usr/bin:/bin</string><string>LANG=en_US.UTF-8</string><string>MAGTERM_TOKEN_FILE=%s</string><string>MAGTERM_URL=%s</string><string>MAGTERM_HOME=%s</string><string>%s</string><string>run</string><string>--profile-file</string><string>%s</string></array>
<key>WorkingDirectory</key><string>%s</string>
<key>RunAtLoad</key><true/><key>KeepAlive</key><true/><key>ThrottleInterval</key><integer>15</integer>
<key>StandardOutPath</key><string>%s</string><key>StandardErrorPath</key><string>%s</string>
</dict></plist>`, x(n.label(t)), x(home), x(filepath.Join(dir, "mcp.token")), x(n.base), x(n.root), x(n.bin), x(n.profile(t)), x(dir), x(log), x(log))
	p := filepath.Join(dir, "runtime.plist")
	if e := privateWrite(p, []byte(plist)); e != nil {
		return e
	}
	// launchd can retain a recently booted-out service briefly even after
	// bootout returns. Retry boundedly instead of leaving an enabled tunnel
	// stopped after an upgrade. Never bootstrap twice once it is loaded.
	var bootErr error
	var bootOutput string
	for _, delay := range []time.Duration{0, 100 * time.Millisecond, 250 * time.Millisecond, 500 * time.Millisecond, time.Second} {
		if delay != 0 {
			time.Sleep(delay)
		}
		bootOutput, bootErr = launch("bootstrap", "gui/"+strconv.Itoa(os.Getuid()), p)
		if bootErr == nil {
			break
		}
	}
	if bootErr != nil {
		return fmt.Errorf("无法启动 ChatGPT 隧道服务: %w (%s)", bootErr, strings.TrimSpace(bootOutput))
	}
	if e := privateWrite(n.revisionFile(t), []byte(revision+"\n")); e != nil {
		// Do not leave an untracked running revision after a failed start.
		if stopErr := n.Stop(t); stopErr != nil {
			return errors.Join(e, stopErr)
		}
		return e
	}
	return nil
}
func (n *native) Stop(t engine.Tunnel) error {
	if loaded, _ := n.loaded(t); !loaded {
		return nil
	}
	if _, e := launch("bootout", n.target(t)); e != nil {
		return errors.New("无法停止隧道服务，请重试")
	}
	_ = os.Remove(n.healthFile(t))
	_ = os.Remove(n.revisionFile(t))
	return nil
}
func (n *native) Status(t engine.Tunnel) Status {
	loaded, pid := n.loaded(t)
	if !loaded {
		return Status{State: "stopped"}
	}
	if !n.Available() {
		return Status{State: "error", Message: "未安装官方 tunnel-client"}
	}
	if pid == 0 {
		return Status{State: "starting", Message: "正在启动或等待重试"}
	}
	st := n.health(t, pid)
	if raw, err := os.ReadFile(n.revisionFile(t)); err == nil {
		digest := strings.TrimSpace(string(raw))
		if b, e := hex.DecodeString(digest); e == nil && len(b) == sha256.Size {
			st.RuntimeRevision = "sha256:" + digest
		}
	}
	return st
}
