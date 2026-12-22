package endpoint

import (
	"bytes"
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"magterm/internal/ptycore"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"
	"unicode/utf16"
)

func ownServiceFile(path, expected string) (bool, error) {
	st, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if !st.Mode().IsRegular() {
		return false, errors.New("非普通服务配置；拒绝修改")
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return false, err
	}
	if string(data) != expected {
		return false, errors.New("已有其他服务配置；拒绝覆盖或卸载")
	}
	return true, nil
}

func createServiceFile(path, expected string) error {
	if own, err := ownServiceFile(path, expected); err != nil || own {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return err
	}
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return err
	}
	_, err = f.WriteString(expected)
	closeErr := f.Close()
	if err != nil {
		return err
	}
	return closeErr
}

func endpointExecutable(exe string) (string, error) {
	if exe == "" {
		var err error
		exe, err = os.Executable()
		if err != nil {
			return "", err
		}
	}
	return filepath.EvalSymlinks(exe)
}

func endpointServiceConfig(goos, exe, dir string) (string, string, error) {
	switch goos {
	case "linux":
		cfg, err := os.UserConfigDir()
		if err != nil {
			return "", "", err
		}
		x, err := ptycore.SystemdUnitQuote(exe)
		if err != nil {
			return "", "", err
		}
		h, err := ptycore.SystemdUnitQuote(dir)
		if err != nil {
			return "", "", err
		}
		h = "\"MAGTERM_HOME=" + strings.TrimPrefix(h, "\"")
		return filepath.Join(cfg, "systemd", "user", "magterm.service"), fmt.Sprintf("# Managed by Magterm\n[Unit]\nDescription=Magterm Endpoint Agent\nAfter=network-online.target\n\n[Service]\nType=simple\nEnvironment=%s\nExecStart=%s agent\nRestart=always\nRestartSec=3\n\n[Install]\nWantedBy=default.target\n", h, x), nil
	case "darwin":
		home, err := os.UserHomeDir()
		if err != nil {
			return "", "", err
		}
		return filepath.Join(home, "Library", "LaunchAgents", "dev.magterm.plist"), renderDarwinEndpointPlist(exe, dir, true), nil
	}
	return "", "", errors.New("不支持的系统服务")
}

func renderDarwinEndpointPlist(exe, dir string, interactive bool) string {
	esc := func(v string) string { var b bytes.Buffer; _ = xml.EscapeText(&b, []byte(v)); return b.String() }
	log := esc(filepath.Join(dir, "service.log"))
	procType := ""
	if interactive {
		procType = "\n<key>ProcessType</key><string>Interactive</string>"
	}
	return fmt.Sprintf(`<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0"><dict>
<key>Label</key><string>dev.magterm</string>
<key>ProgramArguments</key><array><string>%s</string><string>agent</string></array>
<key>EnvironmentVariables</key><dict><key>MAGTERM_HOME</key><string>%s</string></dict>%s
<key>RunAtLoad</key><true/><key>KeepAlive</key><true/>
<key>AbandonProcessGroup</key><true/>
<key>StandardOutPath</key><string>%s</string><key>StandardErrorPath</key><string>%s</string>
</dict></plist>`, esc(exe), esc(dir), procType, log, log)
}

func oldDarwinEndpointConfig(exe, dir string) string {
	return renderDarwinEndpointPlist(exe, dir, false)
}

func oldLinuxEndpointConfig(exe, dir string) string {
	if strings.ContainsAny(exe+dir, "\x00\r\n\\\"%$ \t") {
		return ""
	}
	return fmt.Sprintf("# Managed by Magterm\n[Unit]\nDescription=Magterm Endpoint Agent\nAfter=network-online.target\n\n[Service]\nType=simple\nEnvironment=MAGTERM_HOME=%s\nExecStart=%s agent\nRestart=always\nRestartSec=3\n\n[Install]\nWantedBy=default.target\n", dir, exe)
}

func ownedEndpointConfig(goos, path, expected, exe, dir string) (string, bool, error) {
	owned, err := ownServiceFile(path, expected)
	if err == nil {
		return expected, owned, err
	}
	var old string
	switch goos {
	case "linux":
		old = oldLinuxEndpointConfig(exe, dir)
	case "darwin":
		old = oldDarwinEndpointConfig(exe, dir)
	}
	if old != "" {
		if same, e := ownServiceFile(path, old); e == nil && same {
			return old, true, nil
		}
	}
	return expected, false, err
}

func serviceCommand(ctx context.Context, name string, args ...string) error {
	out, err := exec.CommandContext(ctx, name, args...).CombinedOutput()
	if err != nil {
		return fmt.Errorf("%s %s: %w: %s", name, strings.Join(args, " "), err, strings.TrimSpace(string(out)))
	}
	return nil
}

func launchdEndpointMatches(raw []byte, path, exe string) bool {
	var gotPath, gotProgram string
	for _, line := range strings.Split(string(raw), "\n") {
		k, v, ok := strings.Cut(strings.TrimSpace(line), " = ")
		if !ok {
			continue
		}
		switch k {
		case "path":
			if gotPath == "" {
				gotPath = v
			}
		case "program":
			if gotProgram == "" {
				gotProgram = v
			}
		}
	}
	return gotPath == path && gotProgram == exe
}

func RegisterAutostart(exe, dir string) error {
	if !CanCleanEndpointHome(dir) {
		return errors.New("不是独立受控端目录")
	}
	exe, err := endpointExecutable(exe)
	if err != nil {
		return err
	}
	dir, err = filepath.Abs(dir)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 12*time.Second)
	defer cancel()
	if runtime.GOOS == "windows" {
		return registerWindowsEndpoint(ctx, exe, dir)
	}
	if runtime.GOOS != "linux" && runtime.GOOS != "darwin" {
		return nil
	}
	path, latestExpected, err := endpointServiceConfig(runtime.GOOS, exe, dir)
	if err != nil {
		return err
	}
	expected, own, err := ownedEndpointConfig(runtime.GOOS, path, latestExpected, exe, dir)
	if err != nil {
		return err
	}
	if !own {
		if runtime.GOOS == "darwin" {
			if exec.CommandContext(ctx, "/bin/launchctl", "print", "gui/"+strconv.Itoa(os.Getuid())+"/dev.magterm").Run() == nil {
				return errors.New("已有运行中的 Magterm 服务；拒绝覆盖")
			}
		} else {
			out, err := exec.CommandContext(ctx, "systemctl", "--user", "show", "--property=LoadState", "--value", "magterm.service").CombinedOutput()
			if strings.TrimSpace(string(out)) != "not-found" {
				if err != nil {
					return fmt.Errorf("无法读取 systemd 用户服务: %w: %s", err, strings.TrimSpace(string(out)))
				}
				return errors.New("无法确认服务名称空闲；拒绝覆盖")
			}
		}
	}
	if err = createServiceFile(path, expected); err != nil {
		return err
	}
	if runtime.GOOS == "linux" {
		loadedOwned := false
		failed := func(cause error) error {
			if !own {
				if same, _ := ownServiceFile(path, expected); same {
					if loadedOwned {
						_ = serviceCommand(ctx, "systemctl", "--user", "disable", "--now", "magterm.service")
					}
					_ = os.Remove(path)
					_ = serviceCommand(ctx, "systemctl", "--user", "daemon-reload")
				}
			}
			return cause
		}
		if err = serviceCommand(ctx, "systemctl", "--user", "daemon-reload"); err != nil {
			return failed(err)
		}
		if _, _, err = inspectLinuxUnit(ctx, path); err != nil {
			return failed(err)
		}
		loadedOwned = true
		if err = serviceCommand(ctx, "systemctl", "--user", "enable", "magterm.service"); err != nil {
			return failed(err)
		}
		if err = serviceCommand(ctx, "systemctl", "--user", "restart", "magterm.service"); err != nil {
			return failed(err)
		}
		if err = serviceCommand(ctx, "systemctl", "--user", "is-enabled", "magterm.service"); err != nil {
			return failed(err)
		}
		if err = serviceCommand(ctx, "systemctl", "--user", "is-active", "magterm.service"); err != nil {
			return failed(err)
		}
		return nil
	}
	uid := strconv.Itoa(os.Getuid())
	if own {
		service := "gui/" + uid + "/dev.magterm"
		if raw, err := exec.CommandContext(ctx, "/bin/launchctl", "print", service).Output(); err == nil {
			if !launchdEndpointMatches(raw, path, exe) {
				return errors.New("运行中的服务不属于此受控端")
			}
			if err = exec.CommandContext(ctx, "/bin/launchctl", "bootout", service).Run(); err != nil {
				return err
			}
		}
		if expected != latestExpected {
			if err := os.WriteFile(path, []byte(latestExpected), 0600); err != nil {
				return err
			}
			expected = latestExpected
		}
	}
	if err := serviceCommand(ctx, "/bin/launchctl", "bootstrap", "gui/"+uid, path); err != nil {
		if !own {
			if same, _ := ownServiceFile(path, expected); same {
				_ = os.Remove(path)
			}
		}
		return err
	}
	service := "gui/" + uid + "/dev.magterm"
	raw, err := exec.CommandContext(ctx, "/bin/launchctl", "print", service).Output()
	if err != nil || !launchdEndpointMatches(raw, path, exe) {
		return fmt.Errorf("launchd 自启动创建后验证失败: %v", err)
	}
	return nil
}

func UnregisterAutostart(dir string) error {
	if !CanCleanEndpointHome(dir) {
		return errors.New("不是独立受控端目录")
	}
	exe, err := endpointExecutable("")
	if err != nil {
		return err
	}
	dir, err = filepath.Abs(dir)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
	defer cancel()
	if runtime.GOOS == "windows" {
		return unregisterWindowsEndpoint(ctx, exe, dir)
	}
	if runtime.GOOS != "linux" && runtime.GOOS != "darwin" {
		return nil
	}
	path, expected, err := endpointServiceConfig(runtime.GOOS, exe, dir)
	if err != nil {
		return err
	}
	if _, own, err := ownedEndpointConfig(runtime.GOOS, path, expected, exe, dir); err != nil || !own {
		return err
	}
	if runtime.GOOS == "linux" {
		if _, _, err = inspectLinuxUnit(ctx, path); err != nil {
			return err
		}
		if err = exec.CommandContext(ctx, "systemctl", "--user", "disable", "--now", "magterm.service").Run(); err != nil {
			return err
		}
		if err = os.Remove(path); err != nil {
			return err
		}
		return exec.CommandContext(ctx, "systemctl", "--user", "daemon-reload").Run()
	}
	service := "gui/" + strconv.Itoa(os.Getuid()) + "/dev.magterm"
	if raw, err := exec.CommandContext(ctx, "/bin/launchctl", "print", service).Output(); err == nil {
		if !launchdEndpointMatches(raw, path, exe) {
			return errors.New("运行中的服务不属于此受控端")
		}
		if err = exec.CommandContext(ctx, "/bin/launchctl", "bootout", service).Run(); err != nil {
			return err
		}
	}
	return os.Remove(path)
}

func windowsDefaultEndpointDir(dir string) bool {
	app := os.Getenv("APPDATA")
	return app != "" && strings.EqualFold(filepath.Clean(dir), filepath.Join(app, "Magterm"))
}

func windowsText(b []byte) string {
	if len(b) >= 2 && ((b[0] == 0xff && b[1] == 0xfe) || b[1] == 0) {
		if b[0] == 0xff {
			b = b[2:]
		}
		u := make([]uint16, 0, len(b)/2)
		for i := 0; i+1 < len(b); i += 2 {
			u = append(u, uint16(b[i])|uint16(b[i+1])<<8)
		}
		return string(utf16.Decode(u))
	}
	return strings.TrimPrefix(string(b), "\ufeff")
}
func ownsWindowsTask(raw []byte, exe string) bool {
	var t struct {
		Actions struct {
			Exec []struct {
				Command   string `xml:"Command"`
				Arguments string `xml:"Arguments"`
			} `xml:"Exec"`
			Other []struct{} `xml:",any"`
		} `xml:"Actions"`
	}
	d := xml.NewDecoder(strings.NewReader(windowsText(raw)))
	d.CharsetReader = func(_ string, r io.Reader) (io.Reader, error) { return r, nil }
	if d.Decode(&t) != nil || len(t.Actions.Exec) != 1 || len(t.Actions.Other) != 0 {
		return false
	}
	a := t.Actions.Exec[0]
	return strings.EqualFold(strings.Trim(strings.TrimSpace(a.Command), "\""), exe) && strings.TrimSpace(a.Arguments) == "agent"
}
func windowsRunCommand(exe string) string { return fmt.Sprintf("\"%s\" agent", exe) }

func ownsWindowsRegistry(value, exe string) bool {
	return strings.EqualFold(value, windowsRunCommand(exe))
}

func windowsTaskBytes(xml string) []byte {
	out := []byte{0xff, 0xfe}
	for _, v := range utf16.Encode([]rune(xml)) {
		out = append(out, byte(v), byte(v>>8))
	}
	return out
}

func reliableWindowsTaskXML(exe, sid string) string {
	esc := func(v string) string { var b bytes.Buffer; _ = xml.EscapeText(&b, []byte(v)); return b.String() }
	return fmt.Sprintf(`<?xml version="1.0" encoding="UTF-16"?>
<Task version="1.2" xmlns="http://schemas.microsoft.com/windows/2004/02/mit/task">
<Triggers><LogonTrigger><Enabled>true</Enabled><UserId>%s</UserId></LogonTrigger></Triggers>
<Principals><Principal id="Owner"><UserId>%s</UserId><LogonType>InteractiveToken</LogonType><RunLevel>LeastPrivilege</RunLevel></Principal></Principals>
<Settings><MultipleInstancesPolicy>IgnoreNew</MultipleInstancesPolicy><DisallowStartIfOnBatteries>false</DisallowStartIfOnBatteries><StopIfGoingOnBatteries>false</StopIfGoingOnBatteries><StartWhenAvailable>true</StartWhenAvailable><ExecutionTimeLimit>PT0S</ExecutionTimeLimit><RestartOnFailure><Interval>PT1M</Interval><Count>999</Count></RestartOnFailure><Enabled>true</Enabled></Settings>
<Actions Context="Owner"><Exec><Command>%s</Command><Arguments>agent</Arguments></Exec></Actions></Task>`, esc(sid), esc(sid), esc(exe))
}
