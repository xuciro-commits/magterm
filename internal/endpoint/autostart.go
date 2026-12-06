package endpoint

import (
	"bytes"
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/user"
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
		if strings.ContainsAny(exe+dir, "\x00\r\n\\\"%$ \t") {
			return "", "", errors.New("服务路径包含不支持的字符")
		}
		return filepath.Join(cfg, "systemd", "user", "magterm.service"), fmt.Sprintf("# Managed by Magterm\n[Unit]\nDescription=Magterm Endpoint Agent\nAfter=network-online.target\n\n[Service]\nType=simple\nEnvironment=MAGTERM_HOME=%s\nExecStart=%s agent\nRestart=always\nRestartSec=3\n\n[Install]\nWantedBy=default.target\n", dir, exe), nil
	case "darwin":
		home, err := os.UserHomeDir()
		if err != nil {
			return "", "", err
		}
		esc := func(v string) string { var b bytes.Buffer; _ = xml.EscapeText(&b, []byte(v)); return b.String() }
		log := esc(filepath.Join(dir, "service.log"))
		return filepath.Join(home, "Library", "LaunchAgents", "dev.magterm.plist"), fmt.Sprintf(`<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0"><dict>
<key>Label</key><string>dev.magterm</string>
<key>ProgramArguments</key><array><string>%s</string><string>agent</string></array>
<key>EnvironmentVariables</key><dict><key>MAGTERM_HOME</key><string>%s</string></dict>
<key>RunAtLoad</key><true/><key>KeepAlive</key><true/>
<key>AbandonProcessGroup</key><true/>
<key>StandardOutPath</key><string>%s</string><key>StandardErrorPath</key><string>%s</string>
</dict></plist>`, esc(exe), esc(dir), log, log), nil
	}
	return "", "", errors.New("不支持的系统服务")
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
	path, expected, err := endpointServiceConfig(runtime.GOOS, exe, dir)
	if err != nil {
		return err
	}
	own, err := ownServiceFile(path, expected)
	if err != nil {
		return err
	}
	if !own {
		if runtime.GOOS == "darwin" {
			if exec.CommandContext(ctx, "/bin/launchctl", "print", "gui/"+strconv.Itoa(os.Getuid())+"/dev.magterm").Run() == nil {
				return errors.New("已有运行中的 Magterm 服务；拒绝覆盖")
			}
		} else {
			out, _ := exec.CommandContext(ctx, "systemctl", "--user", "show", "--property=LoadState", "--value", "magterm.service").Output()
			if strings.TrimSpace(string(out)) != "not-found" {
				return errors.New("无法确认服务名称空闲；拒绝覆盖")
			}
		}
	}
	if err = createServiceFile(path, expected); err != nil {
		return err
	}
	if runtime.GOOS == "linux" {
		if err = exec.CommandContext(ctx, "systemctl", "--user", "daemon-reload").Run(); err != nil {
			return err
		}
		return exec.CommandContext(ctx, "systemctl", "--user", "enable", "--now", "magterm.service").Run()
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
	}
	return exec.CommandContext(ctx, "/bin/launchctl", "bootstrap", "gui/"+uid, path).Run()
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
	if own, err := ownServiceFile(path, expected); err != nil || !own {
		return nil
	}
	if runtime.GOOS == "linux" {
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

const endpointRunKey = `HKCU\Software\Microsoft\Windows\CurrentVersion\Run`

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
func ownsWindowsRegistry(raw []byte, exe string) bool {
	expected := fmt.Sprintf("\"%s\" agent", exe)
	for _, line := range strings.Split(windowsText(raw), "\n") {
		name, value, ok := strings.Cut(line, "REG_SZ")
		if ok && strings.EqualFold(strings.TrimSpace(name), "Magterm") && strings.EqualFold(strings.TrimSpace(value), expected) {
			return true
		}
	}
	return false
}
func reliableWindowsTaskXML(exe, sid string) string {
	esc := func(v string) string { var b bytes.Buffer; _ = xml.EscapeText(&b, []byte(v)); return b.String() }
	return fmt.Sprintf(`<?xml version="1.0" encoding="UTF-8"?>
<Task version="1.2" xmlns="http://schemas.microsoft.com/windows/2004/02/mit/task">
<Triggers><LogonTrigger><Enabled>true</Enabled><UserId>%s</UserId></LogonTrigger></Triggers>
<Principals><Principal id="Owner"><UserId>%s</UserId><LogonType>InteractiveToken</LogonType><RunLevel>LeastPrivilege</RunLevel></Principal></Principals>
<Settings><MultipleInstancesPolicy>IgnoreNew</MultipleInstancesPolicy><DisallowStartIfOnBatteries>false</DisallowStartIfOnBatteries><StopIfGoingOnBatteries>false</StopIfGoingOnBatteries><StartWhenAvailable>true</StartWhenAvailable><ExecutionTimeLimit>PT0S</ExecutionTimeLimit><RestartOnFailure><Interval>PT1M</Interval><Count>999</Count></RestartOnFailure><Enabled>true</Enabled></Settings>
<Actions Context="Owner"><Exec><Command>%s</Command><Arguments>agent</Arguments></Exec></Actions></Task>`, esc(sid), esc(sid), esc(exe))
}
func createReliableWindowsTask(ctx context.Context, exe, dir string) error {
	u, e := user.Current()
	if e != nil {
		return e
	}
	if !strings.HasPrefix(u.Uid, "S-1-") {
		return errors.New("无法识别 Windows 用户 SID")
	}
	if e = os.MkdirAll(filepath.Join(dir, "run"), 0700); e != nil {
		return e
	}
	f, e := os.CreateTemp(filepath.Join(dir, "run"), "task-*.xml")
	if e != nil {
		return e
	}
	path := f.Name()
	defer os.Remove(path)
	_, e = f.WriteString(reliableWindowsTaskXML(exe, u.Uid))
	ce := f.Close()
	if e != nil {
		return e
	}
	if ce != nil {
		return ce
	}
	return exec.CommandContext(ctx, "schtasks.exe", "/Create", "/TN", "Magterm", "/XML", path, "/F").Run()
}
func registerWindowsEndpoint(ctx context.Context, exe, dir string) error {
	if !windowsDefaultEndpointDir(dir) {
		return errors.New("Windows 自启动仅支持默认受控端目录")
	}
	task, te := exec.CommandContext(ctx, "schtasks.exe", "/Query", "/TN", "Magterm", "/XML").Output()
	reg, re := exec.CommandContext(ctx, "reg.exe", "query", endpointRunKey, "/v", "Magterm").Output()
	if te == nil && !ownsWindowsTask(task, exe) || re == nil && !ownsWindowsRegistry(reg, exe) {
		return errors.New("已有其他 Magterm 自启动；拒绝覆盖")
	}
	run := fmt.Sprintf("\"%s\" agent", exe)
	backend := ""
	taskErr := createReliableWindowsTask(ctx, exe, dir)
	if taskErr == nil {
		backend = "task"
		if re == nil {
			_ = exec.CommandContext(ctx, "reg.exe", "delete", endpointRunKey, "/v", "Magterm", "/f").Run()
		}
	} else if te != nil && (re == nil || exec.CommandContext(ctx, "reg.exe", "add", endpointRunKey, "/v", "Magterm", "/t", "REG_SZ", "/d", run).Run() == nil) {
		backend = "registry"
	} else {
		return errors.New("注册 Windows 登录自启动失败")
	}
	if backend == "task" {
		out, err := exec.CommandContext(ctx, "schtasks.exe", "/Query", "/TN", "Magterm", "/XML").Output()
		if err != nil || !ownsWindowsTask(out, exe) {
			return errors.New("Windows 自启动任务创建后验证失败")
		}
	} else {
		out, err := exec.CommandContext(ctx, "reg.exe", "query", endpointRunKey, "/v", "Magterm").Output()
		if err != nil || !ownsWindowsRegistry(out, exe) {
			return errors.New("Windows 注册表自启动创建后验证失败")
		}
	}
	marker := filepath.Join(dir, "run", "windows-task.owned")
	if err := os.MkdirAll(filepath.Dir(marker), 0700); err != nil {
		return err
	}
	return os.WriteFile(marker, []byte(exe+"\nagent\n"+backend+"\n"), 0600)
}
func unregisterWindowsEndpoint(ctx context.Context, exe, dir string) error {
	if !windowsDefaultEndpointDir(dir) {
		return nil
	}
	if b, e := exec.CommandContext(ctx, "schtasks.exe", "/Query", "/TN", "Magterm", "/XML").Output(); e == nil && ownsWindowsTask(b, exe) {
		if err := exec.CommandContext(ctx, "schtasks.exe", "/Delete", "/F", "/TN", "Magterm").Run(); err != nil {
			return err
		}
	}
	if b, e := exec.CommandContext(ctx, "reg.exe", "query", endpointRunKey, "/v", "Magterm").Output(); e == nil && ownsWindowsRegistry(b, exe) {
		if err := exec.CommandContext(ctx, "reg.exe", "delete", endpointRunKey, "/v", "Magterm", "/f").Run(); err != nil {
			return err
		}
	}
	_ = os.Remove(filepath.Join(dir, "run", "windows-task.owned"))
	return nil
}
