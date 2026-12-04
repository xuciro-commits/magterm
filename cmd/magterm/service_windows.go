//go:build windows

package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"magterm/internal/engine"
)

const (
	winScheduledTaskName = "Magterm"
	winRunRegistryKey    = `HKCU\Software\Microsoft\Windows\CurrentVersion\Run`
)

func schtasks(args ...string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "schtasks.exe", args...)
	setDetachedDaemonCmd(cmd)
	out, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("schtasks: %s: %w", strings.TrimSpace(string(out)), err)
	}
	return nil
}

func registerUserRunRegistry(runCmd string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "reg.exe", "add", winRunRegistryKey, "/v", winScheduledTaskName, "/t", "REG_SZ", "/d", runCmd, "/f")
	setDetachedDaemonCmd(cmd)
	out, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("reg add: %s: %w", strings.TrimSpace(string(out)), err)
	}
	return nil
}

func removeUserRunRegistry() {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "reg.exe", "delete", winRunRegistryKey, "/v", winScheduledTaskName, "/f")
	setDetachedDaemonCmd(cmd)
	_ = cmd.Run()
}

func isWindowsDaemonLockHeld(dir string) bool {
	lockPath := filepath.Join(dir, "run", "daemon.lock")
	lf, err := os.OpenFile(lockPath, os.O_RDWR, 0600)
	if err != nil {
		return false
	}
	defer lf.Close()
	if engine.TryLockFile(lf) == nil {
		_ = engine.UnlockFile(lf)
		return false
	}
	return true
}

// readDaemonLockPID reads daemon.info first because Windows LockFileEx places a
// mandatory byte-range lock on byte 0 of daemon.lock, causing os.ReadFile on
// daemon.lock to fail with ERROR_LOCK_VIOLATION while the daemon is running.
func readDaemonLockPID(dir string) (int, string) {
	for _, name := range []string{"daemon.info", "daemon.lock"} {
		raw, err := os.ReadFile(filepath.Join(dir, "run", name))
		if err != nil {
			continue
		}
		fields := strings.Fields(string(raw))
		if len(fields) == 0 {
			continue
		}
		pid, _ := strconv.Atoi(fields[0])
		mode := "serve"
		if len(fields) >= 2 {
			mode = fields[1]
		}
		if pid > 0 {
			return pid, mode
		}
	}
	return 0, ""
}

func isMagtermProcessPID(pid int) bool {
	if pid <= 0 {
		return false
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "tasklist.exe", "/FI", fmt.Sprintf("PID eq %d", pid), "/FO", "CSV", "/NH")
	setDetachedDaemonCmd(cmd)
	out, err := cmd.Output()
	if err != nil {
		return false
	}
	low := strings.ToLower(strings.TrimSpace(string(out)))
	return strings.HasPrefix(low, `"magterm`)
}

func stopWindowsDaemon() {
	dir := engine.DefaultDir()
	lockHeld := isWindowsDaemonLockHeld(dir)
	pctx, pcancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	httpAlive := healthzOK(pctx, defaultURL, "")
	pcancel()
	if !lockHeld && !httpAlive {
		return
	}
	pid, _ := readDaemonLockPID(dir)
	if pid > 0 && pid != os.Getpid() && isMagtermProcessPID(pid) {
		if p, fErr := os.FindProcess(pid); fErr == nil {
			_ = p.Kill()
		}
	}
	deadline := time.Now().Add(2500 * time.Millisecond)
	for time.Now().Before(deadline) {
		ctx, cancel := context.WithTimeout(context.Background(), 250*time.Millisecond)
		alive := healthzOK(ctx, defaultURL, "")
		cancel()
		if !alive && !isWindowsDaemonLockHeld(dir) {
			break
		}
		time.Sleep(80 * time.Millisecond)
	}
}

func startWindowsBackgroundDaemon(ctx context.Context, exeOverride string) error {
	_, prevMode := readDaemonLockPID(engine.DefaultDir())
	if prevMode == "" {
		if raw, err := os.ReadFile(filepath.Join(engine.DefaultDir(), "run", "windows-task.owned")); err == nil {
			lines := strings.Split(strings.TrimSpace(string(raw)), "\n")
			if len(lines) >= 2 && strings.TrimSpace(lines[1]) == "agent" {
				prevMode = "agent"
			}
		}
	}
	if prevMode == "" {
		prevMode = "serve"
	}
	return startWindowsBackgroundMode(ctx, exeOverride, prevMode)
}

func startWindowsBackgroundMode(ctx context.Context, exeOverride, mode string) error {
	if mode != "agent" {
		mode = "serve"
	}
	exe := exeOverride
	if exe == "" {
		var err error
		exe, err = os.Executable()
		if err != nil {
			return err
		}
	}
	dir := engine.DefaultDir()
	if err := os.MkdirAll(filepath.Join(dir, "run"), 0700); err != nil {
		return err
	}
	if !isWindowsDaemonLockHeld(dir) {
		_ = os.Remove(filepath.Join(dir, "run", "daemon.info"))
	}
	f, err := os.OpenFile(filepath.Join(dir, "service.log"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	defer f.Close()
	cmd := exec.Command(exe, mode)
	cmd.Env = append(os.Environ(), "MAGTERM_HOME="+dir)
	cmd.Stdout = f
	cmd.Stderr = f
	setDetachedDaemonCmd(cmd)
	if err := cmd.Start(); err != nil {
		return err
	}
	startedPID := cmd.Process.Pid
	_ = cmd.Process.Release()
	if mode == "agent" {
		for range 80 {
			lockPID, lockMode := readDaemonLockPID(dir)
			if lockPID == startedPID && lockMode == "agent" && isWindowsDaemonLockHeld(dir) {
				return nil
			}
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(100 * time.Millisecond):
			}
		}
		return errors.New("Windows 执行终端代理未在预期时间内就绪，请检查 service.log")
	}
	for range 60 {
		if healthzOK(ctx, defaultURL, "") {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(150 * time.Millisecond):
		}
	}
	return errors.New("Windows 后台服务未在预期时间内就绪，请检查 service.log")
}

func install() error              { return installJoinedServiceMode("serve") }
func installJoinedService() error { return installJoinedServiceMode("agent") }

func installJoinedServiceMode(mode string) error {
	if mode != "agent" {
		mode = "serve"
	}
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	if resolved, rErr := filepath.EvalSymlinks(exe); rErr == nil {
		exe = resolved
	}
	runCmd := fmt.Sprintf(`"%s" %s`, exe, mode)
	backend := ""
	if err := schtasks("/Create", "/F", "/TN", winScheduledTaskName, "/SC", "ONLOGON", "/TR", runCmd); err == nil {
		backend = "task"
		removeUserRunRegistry()
	} else if rErr := registerUserRunRegistry(runCmd); rErr == nil {
		backend = "registry"
	} else {
		fmt.Fprintf(os.Stderr, "提示：注册开机自启未成功（%v），已直接启动当前会话后台进程\n", rErr)
	}
	if backend != "" {
		marker := filepath.Join(engine.DefaultDir(), "run", "windows-task.owned")
		_ = os.MkdirAll(filepath.Dir(marker), 0700)
		_ = os.WriteFile(marker, []byte(exe+"\n"+mode+"\n"+backend+"\n"), 0600)
	}
	stopWindowsDaemon()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := startWindowsBackgroundMode(ctx, exe, mode); err != nil {
		return err
	}
	if mode == "agent" {
		fmt.Println("已安装并启动 Magterm 零端口超轻执行终端（不监听本地端口、不启动主控台）")
	} else {
		fmt.Println("已安装并启动 Magterm Windows 后台服务")
	}
	return nil
}

func runUninstall(args []string) error {
	if len(args) != 0 {
		return errors.New("Windows 仅支持卸载后台服务，保留设备与数据")
	}
	return uninstall()
}

func uninstall() error {
	marker := filepath.Join(engine.DefaultDir(), "run", "windows-task.owned")
	raw, mErr := os.ReadFile(marker)
	_ = os.Remove(marker)
	backend := ""
	if mErr == nil {
		lines := strings.Split(strings.TrimSpace(string(raw)), "\n")
		if len(lines) >= 3 {
			backend = strings.TrimSpace(lines[2])
		}
	}
	switch backend {
	case "task":
		_ = schtasks("/Delete", "/F", "/TN", winScheduledTaskName)
	case "registry":
		removeUserRunRegistry()
	default:
		_ = schtasks("/Delete", "/F", "/TN", winScheduledTaskName)
		removeUserRunRegistry()
	}
	stopWindowsDaemon()
	fmt.Println("已停止并移除 Magterm Windows 后台服务")
	return nil
}

func reload() error {
	stopWindowsDaemon()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	return startWindowsBackgroundDaemon(ctx, "")
}

func ensureLocalDaemon(ctx context.Context, base string) error {
	if base != defaultURL {
		return errors.New("只恢复默认本机服务")
	}
	if healthzOK(ctx, base, "") {
		return nil
	}
	return startWindowsBackgroundDaemon(ctx, "")
}

func spawnUpgradeWatchdog(baseURL, targetPath, backupPath, expectVersion string) error {
	if targetPath == "" {
		return nil
	}
	cmd := exec.Command(
		targetPath,
		"_upgrade-watchdog",
		"--url", baseURL,
		"--target", targetPath,
		"--backup", backupPath,
		"--expect", expectVersion,
	)
	setDetachedDaemonCmd(cmd)
	if err := cmd.Start(); err != nil {
		return err
	}
	_ = cmd.Process.Release()
	return nil
}

func upgradeServiceRebindNeeded(base, target string) bool  { return false }
func waitUpgradeParent(ctx context.Context, pid int) error { return nil }
func rebindUpgradeService(ctx context.Context) error       { return nil }

func upgradeServiceEvidence(ctx context.Context) string { return "" }
