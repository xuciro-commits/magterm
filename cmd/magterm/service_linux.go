package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"magterm/internal/engine"
)

const linuxUnit = "magterm.service"

func linuxUnitPath() (string, error) {
	dir, e := os.UserConfigDir()
	if e != nil {
		return "", e
	}
	return filepath.Join(dir, "systemd", "user", linuxUnit), nil
}
func systemdUser(args ...string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	out, e := exec.CommandContext(ctx, "systemctl", append([]string{"--user"}, args...)...).CombinedOutput()
	if e != nil {
		return fmt.Errorf("systemctl --user: %s: %w", strings.TrimSpace(string(out)), e)
	}
	return nil
}
func install() error              { return installJoinedServiceMode("serve") }
func installJoinedService() error { return installJoinedServiceMode("agent") }
func installJoinedServiceMode(mode string) error {
	if mode != "agent" {
		mode = "serve"
	}
	p, e := linuxUnitPath()
	if e != nil {
		return e
	}
	exe, e := os.Executable()
	if e != nil {
		return e
	}
	exe, e = filepath.EvalSymlinks(exe)
	if e != nil {
		return e
	}
	home, e := filepath.Abs(engine.DefaultDir())
	if e != nil {
		return e
	}
	unit, e := renderUserUnitMode(exe, home, mode)
	if e != nil {
		return e
	}
	if e = os.MkdirAll(filepath.Dir(p), 0700); e != nil {
		return e
	}
	if b, err := os.ReadFile(p); err == nil {
		if string(b) != unit {
			if !strings.HasPrefix(string(b), userUnitMarker) {
				return errors.New("已有不同的非 Magterm 用户服务配置；不自动覆盖")
			}
			if wErr := os.WriteFile(p, []byte(unit), 0600); wErr != nil {
				return wErr
			}
		}
	} else if errors.Is(err, os.ErrNotExist) {
		f, err := os.OpenFile(p, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
		if err != nil {
			return err
		}
		_, err = f.WriteString(unit)
		ce := f.Close()
		if err == nil {
			err = ce
		}
		if err != nil {
			return err
		}
	} else {
		return err
	}
	if e = systemdUser("daemon-reload"); e != nil {
		return e
	}
	if e = systemdUser("enable", "--now", linuxUnit); e != nil {
		return e
	}
	_ = systemdUser("restart", linuxUnit)
	if mode == "agent" {
		fmt.Println("已安装并启动 Magterm 零端口超轻执行终端服务")
	} else {
		fmt.Println("已安装 Magterm 用户服务；无人登录时是否随系统启动取决于管理员配置的 systemd linger")
	}
	return nil
}
func ownedLinuxUnit() (string, error) {
	p, e := linuxUnitPath()
	if e != nil {
		return "", e
	}
	b, e := os.ReadFile(p)
	if e != nil {
		return "", e
	}
	if !strings.HasPrefix(string(b), userUnitMarker) {
		return "", errors.New("不是 Magterm 生成的服务；不修改")
	}
	return p, nil
}
func runUninstall(args []string) error {
	if len(args) != 0 {
		return errors.New("Linux 仅支持卸载用户服务，保留设备与数据")
	}
	return uninstall()
}
func uninstall() error {
	p, e := ownedLinuxUnit()
	if e != nil {
		return e
	}
	if e = systemdUser("disable", "--now", linuxUnit); e != nil {
		return e
	}
	if e = os.Remove(p); e != nil {
		return e
	}
	return systemdUser("daemon-reload")
}
func reload() error {
	if _, e := ownedLinuxUnit(); e != nil {
		return e
	}
	return systemdUser("restart", linuxUnit)
}
func ensureLocalDaemon(ctx context.Context, base string) error {
	if base != defaultURL {
		return errors.New("只恢复默认本机服务")
	}
	if _, e := ownedLinuxUnit(); e != nil {
		return e
	}
	return systemdUser("start", linuxUnit)
}

func spawnUpgradeWatchdog(string, string, string, string) error { return nil }

func upgradeServiceRebindNeeded(base, target string) bool  { return false }
func waitUpgradeParent(ctx context.Context, pid int) error { return nil }
func rebindUpgradeService(ctx context.Context) error       { return nil }

func upgradeServiceEvidence(ctx context.Context) string { return "" }
