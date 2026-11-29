package tunnel

import (
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"quickrun/internal/engine"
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

var pidLine = regexp.MustCompile("(?m)^\\s*pid = ([0-9]+)\\s*$")

func (n *native) loaded(t engine.Tunnel) (bool, int) {
	b, e := launch("print", n.target(t))
	if e != nil {
		return false, 0
	}
	m := pidLine.FindStringSubmatch(b)
	if len(m) < 2 {
		return true, 0
	}
	pid, _ := strconv.Atoi(m[1])
	return true, pid
}
func x(s string) string { var b strings.Builder; _ = xml.EscapeText(&b, []byte(s)); return b.String() }
func (n *native) Start(t engine.Tunnel) error {
	if !n.Available() {
		return errors.New("未安装官方 tunnel-client")
	}
	if t.Revoked {
		return engine.ErrDenied
	}
	if loaded, _ := n.loaded(t); loaded {
		return nil
	}
	dir := n.dir(t)
	for _, name := range []string{"runtime.key", "mcp.token"} {
		st, e := os.Stat(filepath.Join(dir, name))
		if e != nil || st.Mode().Perm()&0077 != 0 {
			return errors.New("连接凭据缺失或文件权限不安全")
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
<key>ProgramArguments</key><array><string>/usr/bin/env</string><string>-i</string><string>HOME=%s</string><string>PATH=/opt/homebrew/bin:/usr/local/bin:/usr/bin:/bin</string><string>LANG=en_US.UTF-8</string><string>QUICKRUN_TOKEN_FILE=%s</string><string>QUICKRUN_URL=%s</string><string>QUICKRUN_HOME=%s</string><string>%s</string><string>run</string><string>--profile-file</string><string>%s</string></array>
<key>WorkingDirectory</key><string>%s</string>
<key>RunAtLoad</key><true/><key>KeepAlive</key><true/><key>ThrottleInterval</key><integer>15</integer>
<key>StandardOutPath</key><string>%s</string><key>StandardErrorPath</key><string>%s</string>
</dict></plist>`, x(n.label(t)), x(home), x(filepath.Join(dir, "mcp.token")), x(n.base), x(n.root), x(n.bin), x(n.profile(t)), x(dir), x(log), x(log))
	p := filepath.Join(dir, "runtime.plist")
	if e := privateWrite(p, []byte(plist)); e != nil {
		return e
	}
	if _, e := launch("bootstrap", "gui/"+strconv.Itoa(os.Getuid()), p); e != nil {
		return errors.New("无法启动 ChatGPT 隧道服务，请检查 macOS 用户服务状态")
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
	return n.health(t, pid)
}
