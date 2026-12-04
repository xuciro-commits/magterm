package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"time"

	"magterm/internal/engine"
	"magterm/internal/gateway"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
)

const (
	label            = "dev.magterm"
	bundleID         = "dev.magterm.app"
	macAppExecutable = "/Applications/Magterm.app/Contents/MacOS/magterm"
)

func servicePath() (string, error) {
	h, e := os.UserHomeDir()
	return filepath.Join(h, "Library", "LaunchAgents", label+".plist"), e
}
func domain() string          { return "gui/" + strconv.Itoa(os.Getuid()) }
func escaped(s string) string { return escapeXML(s) }
func escapeXML(s string) string {
	var out string
	for _, r := range s {
		switch r {
		case '&':
			out += "&amp;"
		case '<':
			out += "&lt;"
		case '>':
			out += "&gt;"
		case '"':
			out += "&quot;"
		case '\'':
			out += "&apos;"
		default:
			out += string(r)
		}
	}
	return out
}

func preferredServiceExecutable() (string, error) {
	if st, err := os.Stat(macAppExecutable); err == nil && !st.IsDir() {
		return macAppExecutable, nil
	}
	exe, err := os.Executable()
	if err != nil {
		return "", err
	}
	return filepath.EvalSymlinks(exe)
}

func renderServicePlist(exe, home string) string {
	return renderServicePlistMode(exe, home, "serve")
}

func renderServicePlistMode(exe, home, mode string) string {
	if mode != "agent" {
		mode = "serve"
	}
	assoc := ""
	if exe == macAppExecutable {
		assoc = fmt.Sprintf("\n<key>AssociatedBundleIdentifiers</key><array><string>%s</string></array>", bundleID)
	}
	sockBlock := ""
	if mode == "serve" {
		sockBlock = "\n<key>Sockets</key><dict><key>Listeners</key><dict><key>SockNodeName</key><string>127.0.0.1</string><key>SockServiceName</key><string>18780</string><key>SockType</key><string>stream</string></dict></dict>"
	}
	return fmt.Sprintf(`<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0"><dict>
<key>Label</key><string>%s</string>%s
<key>ProgramArguments</key><array><string>%s</string><string>%s</string></array>
<key>EnvironmentVariables</key><dict><key>MAGTERM_HOME</key><string>%s</string></dict>
<key>RunAtLoad</key><true/><key>KeepAlive</key><true/>
<key>AbandonProcessGroup</key><true/>%s
<key>StandardOutPath</key><string>%s</string><key>StandardErrorPath</key><string>%s</string>
</dict></plist>`, label, assoc, escaped(exe), escaped(mode), escaped(home), sockBlock, escaped(filepath.Join(home, "service.log")), escaped(filepath.Join(home, "service.log")))
}

func install() error {
	exe, e := preferredServiceExecutable()
	if e != nil {
		return e
	}
	return installServiceExecutable(exe, false)
}
func installJoinedService() error {
	return installJoinedServiceMode("agent")
}
func installJoinedServiceMode(mode string) error {
	exe, e := os.Executable()
	if e != nil {
		return e
	}
	exe, e = filepath.EvalSymlinks(exe)
	if e != nil {
		return e
	}
	return installServiceExecutableMode(exe, true, mode)
}
func installServiceExecutable(exe string, strict bool) error {
	return installServiceExecutableMode(exe, strict, "serve")
}
func installServiceExecutableMode(exe string, strict bool, mode string) error {
	if mode != "agent" {
		mode = "serve"
	}
	p, e := servicePath()
	if e != nil {
		return e
	}
	home, e := filepath.Abs(engine.DefaultDir())
	if e != nil {
		return e
	}
	if e = os.MkdirAll(home, 0700); e != nil {
		return e
	}
	if e = os.MkdirAll(filepath.Dir(p), 0700); e != nil {
		return e
	}
	if _, e = os.Stat(p); e == nil {
		raw, rErr := os.ReadFile(p)
		if rErr == nil && strings.Contains(string(raw), "<string>serve</string>") && mode == "agent" {
			return reload()
		}
		if strict {
			if rErr != nil || string(raw) != renderServicePlistMode(exe, home, mode) {
				return errors.New("已有不同的 Magterm 服务配置；不自动覆盖")
			}
		}
		if mode == "agent" {
			target := domain() + "/" + label
			ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
			defer cancel()
			_ = exec.CommandContext(ctx, "/bin/launchctl", "kickstart", "-k", target).Run()
			return nil
		}
		return reload()
	} else if !errors.Is(e, os.ErrNotExist) {
		return e
	}
	raw := renderServicePlistMode(exe, home, mode)
	if e = os.WriteFile(p, []byte(raw), 0600); e != nil {
		return e
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if e = bootstrapWithRetry(ctx, p); e != nil {
		_ = os.Remove(p)
		return e
	}
	fmt.Println("installed", label, "->", exe, mode)
	return nil
}

func bootstrapWithRetry(ctx context.Context, plistPath string) error {
	waits := []time.Duration{0, 150 * time.Millisecond, 300 * time.Millisecond, 500 * time.Millisecond, 800 * time.Millisecond}
	var lastOut []byte
	var lastErr error
	for _, d := range waits {
		if d > 0 {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(d):
			}
		}
		cmd := exec.CommandContext(ctx, "/bin/launchctl", "bootstrap", domain(), plistPath)
		out, err := cmd.CombinedOutput()
		if err == nil {
			return nil
		}
		lastOut, lastErr = out, err
		// Already bootstrapped by another concurrent caller.
		if exec.CommandContext(ctx, "/bin/launchctl", "print", domain()+"/"+label).Run() == nil {
			return nil
		}
	}
	return fmt.Errorf("launchctl bootstrap: %s: %w", strings.TrimSpace(string(lastOut)), lastErr)
}

func waitLaunchdUnloaded(ctx context.Context, target string) {
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if exec.CommandContext(ctx, "/bin/launchctl", "print", target).Run() != nil {
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(100 * time.Millisecond):
		}
	}
}

// Disconnect is explicitly opt-in: it revokes all local gateway clients
// through the same audited API as the console. Never send the admin token
// to an arbitrary MAGTERM_URL or overwrite conflicting host config.
func runUninstall(args []string) error {
	if len(args) == 0 {
		return uninstall()
	}
	if len(args) != 1 || args[0] != "--disconnect" {
		return errors.New("uninstall [--disconnect]")
	}
	token, e := os.ReadFile(filepath.Join(engine.DefaultDir(), "admin.token"))
	if e != nil {
		return e
	}
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()
	remote := gateway.NewRemote(defaultURL, strings.TrimSpace(string(token)))
	if e = disconnectLocalIntegrations(ctx, remote); e != nil {
		return e
	}
	if e = uninstall(); e != nil {
		return e
	}
	fmt.Println("已撤销本机网关接入并移除服务；保留数据、历史和有冲突的宿主配置。关闭 Magterm 后可删除 App。")
	return nil
}

func disconnectLocalIntegrations(ctx context.Context, remote gateway.Remote) error {
	raw, e := remote.Request(ctx, http.MethodGet, "/api/v1/update", nil)
	if e != nil {
		return e
	}
	var busy struct {
		BusyJobs     int `json:"busy_jobs"`
		BusySessions int `json:"busy_sessions"`
	}
	if e = json.Unmarshal(raw, &busy); e != nil {
		return e
	}
	if busy.BusyJobs > 0 || busy.BusySessions > 0 {
		return errors.New("仍有执行任务或会话，请先安全结束后再解除接入")
	}
	raw, e = remote.Request(ctx, http.MethodGet, "/api/v1/clients", nil)
	if e != nil {
		return e
	}
	var clients []engine.Client
	if e = json.Unmarshal(raw, &clients); e != nil {
		return e
	}
	var failed []error
	for _, c := range clients {
		raw, e = remote.Request(ctx, http.MethodPost, "/api/v1/clients/"+url.PathEscape(c.Name)+"/revoke", nil)
		if e != nil {
			failed = append(failed, fmt.Errorf("撤销 %s: %w", c.Name, e))
			continue
		}
		var result struct {
			Revoked bool `json:"revoked"`
			Wiring  []struct {
				State string `json:"state"`
			} `json:"wiring_outcomes"`
		}
		if e = json.Unmarshal(raw, &result); e != nil || !result.Revoked {
			failed = append(failed, fmt.Errorf("接入 %s 撤销未确认", c.Name))
			continue
		}
		for _, w := range result.Wiring {
			if w.State != "restored" {
				fmt.Printf("接入 %s: 配置 %s，保留原文件供检查\n", c.Name, w.State)
			}
		}
	}
	return errors.Join(failed...)
}

// The service plist is the explicit installation decision. Removing it first
// prevents a later MCP self-heal from bootstrapping an intentionally removed
// service. Data and client configuration are deliberately retained.
func uninstall() error {
	p, e := servicePath()
	if e != nil {
		return e
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	target := domain() + "/" + label
	return uninstallService(ctx, p, target, func(ctx context.Context, target string) bool {
		return exec.CommandContext(ctx, "/bin/launchctl", "print", target).Run() == nil
	}, func(ctx context.Context, target string) error {
		out, e := exec.CommandContext(ctx, "/bin/launchctl", "bootout", target).CombinedOutput()
		if e != nil {
			return fmt.Errorf("launchctl bootout: %s: %w", out, e)
		}
		return nil
	})
}

func uninstallService(ctx context.Context, plist, target string, loaded func(context.Context, string) bool, bootout func(context.Context, string) error) error {
	if e := os.Remove(plist); e != nil && !errors.Is(e, os.ErrNotExist) {
		return e
	}
	if loaded(ctx, target) {
		if e := bootout(ctx, target); e != nil && loaded(ctx, target) {
			return e
		}
	}
	ticker := time.NewTicker(100 * time.Millisecond)
	defer ticker.Stop()
	for loaded(ctx, target) {
		select {
		case <-ctx.Done():
			return fmt.Errorf("服务停止未确认: %w", ctx.Err())
		case <-ticker.C:
		}
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	return nil
}

func requireInstalledService(plist string) error {
	st, e := os.Stat(plist)
	if errors.Is(e, os.ErrNotExist) {
		return errors.New("Magterm 服务未安装或已卸载；请显式执行 magterm install")
	}
	if e != nil {
		return e
	}
	if !st.Mode().IsRegular() {
		return errors.New("服务配置不是普通文件")
	}
	return nil
}

// ensureLocalDaemon attempts to self-heal a stopped local gateway so MCP
// bridges recover transparently instead of failing with connection refused.
func ensureLocalDaemon(ctx context.Context, base string) error {
	if healthzOK(ctx, base, "") {
		return nil
	}
	p, err := servicePath()
	if err != nil {
		return err
	}
	target := domain() + "/" + label
	if err = requireInstalledService(p); err != nil {
		return err
	}
	if exec.CommandContext(ctx, "/bin/launchctl", "print", target).Run() != nil {
		if err = bootstrapWithRetry(ctx, p); err != nil {
			return err
		}
	} else {
		if err = exec.CommandContext(ctx, "/bin/launchctl", "kickstart", target).Run(); err != nil {
			return err
		}
	}
	waitCtx, cancel := context.WithTimeout(ctx, 4*time.Second)
	defer cancel()
	ticker := time.NewTicker(120 * time.Millisecond)
	defer ticker.Stop()
	for {
		if healthzOK(waitCtx, base, "") {
			return nil
		}
		select {
		case <-waitCtx.Done():
			return fmt.Errorf("自动拉起本机网关超时: %w", waitCtx.Err())
		case <-ticker.C:
		}
	}
}

func spawnUpgradeWatchdog(baseURL, targetPath, backupPath, expectVersion string) error {
	exe := targetPath
	if strings.HasSuffix(targetPath, ".app") {
		exe = filepath.Join(targetPath, "Contents", "MacOS", "magterm")
	}
	// After SwapAtomic, the path identifies the verified candidate. It
	// contains the new watchdog and does not require changing its signature.
	cmd := exec.Command(exe, "_upgrade-watchdog",
		"--receipt-dir", engine.DefaultDir(),
		"--parent-pid", strconv.Itoa(os.Getpid()),
		"--url", baseURL,
		"--target", targetPath,
		"--backup", backupPath,
		"--expect", expectVersion,
	)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if e := cmd.Start(); e != nil {
		return e
	}
	go func() { _ = cmd.Wait() }()
	return nil
}

// Only re-register the standard installed service, never an arbitrary plist
// or remote URL. launchd retains executable launch constraints on kickstart;
// bootout/bootstrap refreshes them through the normal OS registration path.
func upgradeServiceRebindNeeded(base, target string) bool {
	if base != defaultURL || target != "/Applications/Magterm.app" {
		return false
	}
	p, e := servicePath()
	if e != nil {
		return false
	}
	raw, e := os.ReadFile(p)
	home, e2 := filepath.Abs(engine.DefaultDir())
	return e == nil && e2 == nil && string(raw) == renderServicePlist(macAppExecutable, home)
}
func waitUpgradeParent(ctx context.Context, pid int) error {
	if pid <= 1 {
		return nil
	}
	for {
		if e := syscall.Kill(pid, 0); errors.Is(e, syscall.ESRCH) {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(100 * time.Millisecond):
		}
	}
}

// Extract only OS status fields, never environment, program arguments,
// inherited descriptors or arbitrary log text.
func upgradeServiceEvidence(ctx context.Context) string {
	c, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	raw, _ := exec.CommandContext(c, "/bin/launchctl", "print", domain()+"/"+label).Output()
	var result []string
	for _, line := range strings.Split(string(raw), "\n") {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "last exit reason = ") || strings.HasPrefix(line, "last exit code = ") || strings.HasPrefix(line, "state = ") {
			result = append(result, line)
			if len(result) >= 3 {
				break
			}
		}
	}
	return strings.Join(result, "; ")
}
func rebindUpgradeService(ctx context.Context) error {
	p, e := servicePath()
	if e != nil {
		return e
	}
	if !upgradeServiceRebindNeeded(defaultURL, "/Applications/Magterm.app") {
		return errors.New("升级服务配置已改变，拒绝自动重新登记")
	}
	target := domain() + "/" + label
	if exec.CommandContext(ctx, "/bin/launchctl", "print", target).Run() == nil {
		if out, e := exec.CommandContext(ctx, "/bin/launchctl", "bootout", target).CombinedOutput(); e != nil && exec.CommandContext(ctx, "/bin/launchctl", "print", target).Run() == nil {
			return fmt.Errorf("launchctl bootout: %s: %w", strings.TrimSpace(string(out)), e)
		}
		waitLaunchdUnloaded(ctx, target)
	}
	return bootstrapWithRetry(ctx, p)
}

// Reload the installed service without changing its plist, credentials, grants,
// or state directory. The new daemon reconciles managed tunnels by revision.
func reload() error {
	p, err := servicePath()
	if err != nil {
		return err
	}
	if _, err = os.Stat(p); err != nil {
		return fmt.Errorf("服务未安装: %w", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	target := domain() + "/" + label
	if err = exec.CommandContext(ctx, "/bin/launchctl", "print", target).Run(); err != nil {
		if out, e := exec.CommandContext(ctx, "/bin/launchctl", "bootstrap", domain(), p).CombinedOutput(); e != nil {
			return fmt.Errorf("launchctl bootstrap: %s: %w", out, e)
		}
	} else if out, e := exec.CommandContext(ctx, "/bin/launchctl", "kickstart", "-k", target).CombinedOutput(); e != nil {
		return fmt.Errorf("launchctl kickstart: %s: %w", out, e)
	}
	if err = waitGatewayVersion(ctx, defaultURL); err != nil {
		return err
	}
	refreshDesktopTrayAfterReload()
	fmt.Printf("reloaded %s | product %s | Protocol %s | %s\n", label, engine.Version, gateway.ProtocolVersion, gateway.ProtocolCatalogHash())
	return nil
}

func refreshDesktopTrayAfterReload() {
	oldPID := desktopTrayPID()
	if oldPID <= 0 {
		return
	}
	exe, err := preferredServiceExecutable()
	if err != nil || exe == "" {
		return
	}
	_ = syscall.Kill(oldPID, syscall.SIGTERM)
	deadline := time.Now().Add(1500 * time.Millisecond)
	for time.Now().Before(deadline) {
		if desktopTrayPID() == 0 {
			break
		}
		time.Sleep(60 * time.Millisecond)
	}
	cmd := exec.Command(exe, "desktop", "--tray")
	cmd.Env = append(os.Environ(), "MAGTERM_HOME="+engine.DefaultDir())
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if cmd.Start() == nil {
		go func() { _ = cmd.Wait() }()
	}
}

func waitGatewayVersion(ctx context.Context, base string) error {
	client := &http.Client{Timeout: time.Second}
	ticker := time.NewTicker(200 * time.Millisecond)
	defer ticker.Stop()
	for {
		req, e := http.NewRequestWithContext(ctx, http.MethodGet, base+"/healthz", nil)
		if e != nil {
			return e
		}
		if r, e := client.Do(req); e == nil {
			var h struct {
				Status   string `json:"status"`
				Version  string `json:"version"`
				Protocol string `json:"protocol_version"`
				Catalog  string `json:"catalog_hash"`
			}
			err := json.NewDecoder(r.Body).Decode(&h)
			r.Body.Close()
			if r.StatusCode == http.StatusOK && err == nil && h.Status == "ok" && h.Version == engine.Version && h.Protocol == gateway.ProtocolVersion && h.Catalog == gateway.ProtocolCatalogHash() {
				return nil
			}
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("网关未确认加载预期版本及协议: %w", ctx.Err())
		case <-ticker.C:
		}
	}
}
