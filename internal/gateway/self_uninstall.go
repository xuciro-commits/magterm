package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"magterm/internal/engine"
)

var (
	productionSelfUninstallEnabled atomic.Bool
	selfUninstallOnce              sync.Once
)

// EnableProductionSelfUninstall is called by real daemon entrypoints (serve /
// agent) so OS-level autostart removal, file purge, and os.Exit only run in
// standalone daemon processes, never inside in-process unit test runners.
func EnableProductionSelfUninstall() {
	productionSelfUninstallEnabled.Store(true)
}

// IsPureControlledEndpoint returns true only when this Store has zero child
// nodes, zero configured AI clients, and no local workspaces other than the
// auto-created "remote" workspace. Independent multi-head controllers never
// wipe their own data or binaries on node removal.
func IsPureControlledEndpoint(store *engine.Store) bool {
	if store == nil {
		return false
	}
	nodes, err := store.Nodes()
	if err != nil || len(nodes) > 0 {
		return false
	}
	clients, err := store.Clients(engine.Admin)
	if err != nil || len(clients) > 0 {
		return false
	}
	wss, err := store.Workspaces(engine.Admin)
	if err != nil {
		return false
	}
	for _, w := range wss {
		if w.Name != "remote" {
			return false
		}
	}
	return true
}

func safeStorePurgeDir(dir string) string {
	clean := filepath.Clean(strings.TrimSpace(dir))
	if clean == "" || clean == "." || clean == string(filepath.Separator) {
		return ""
	}
	if vol := filepath.VolumeName(clean); vol != "" && strings.EqualFold(clean, vol+string(filepath.Separator)) {
		return ""
	}
	return clean
}

func unregisterEndpointAutostart() {
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
	defer cancel()
	switch runtime.GOOS {
	case "windows":
		c := exec.CommandContext(ctx, "schtasks.exe", "/Delete", "/F", "/TN", "Magterm")
		setDetachedGatewayCmd(c)
		_ = c.Run()
		r := exec.CommandContext(ctx, "reg.exe", "delete", `HKCU\Software\Microsoft\Windows\CurrentVersion\Run`, "/v", "Magterm", "/f")
		setDetachedGatewayCmd(r)
		_ = r.Run()
	case "linux":
		home, _ := os.UserHomeDir()
		c := exec.CommandContext(ctx, "systemctl", "--user", "disable", "--now", "magterm.service")
		setDetachedGatewayCmd(c)
		_ = c.Run()
		if home != "" {
			_ = os.Remove(filepath.Join(home, ".config", "systemd", "user", "magterm.service"))
		}
		r := exec.CommandContext(ctx, "systemctl", "--user", "daemon-reload")
		setDetachedGatewayCmd(r)
		_ = r.Run()
	case "darwin":
		exe, _ := os.Executable()
		if strings.Contains(exe, ".app/Contents/MacOS/") {
			return
		}
		home, _ := os.UserHomeDir()
		uid := strconv.Itoa(os.Getuid())
		b := exec.CommandContext(ctx, "launchctl", "bootout", "gui/"+uid+"/dev.magterm")
		setDetachedGatewayCmd(b)
		_ = b.Run()
		if home != "" {
			_ = os.Remove(filepath.Join(home, "Library", "LaunchAgents", "dev.magterm.plist"))
		}
	}
}

func spawnDetachedSelfCleaner(selfPID int, storeDir string) {
	exe, _ := os.Executable()
	if resolved, err := filepath.EvalSymlinks(exe); err == nil && resolved != "" {
		exe = resolved
	}
	purgeStore := safeStorePurgeDir(storeDir)

	if runtime.GOOS == "windows" {
		var exeInstallRoot, singleExe string
		if la := os.Getenv("LOCALAPPDATA"); la != "" {
			candidate := filepath.Clean(filepath.Join(la, "Magterm"))
			if strings.HasPrefix(strings.ToLower(filepath.Clean(exe)), strings.ToLower(candidate)+string(filepath.Separator)) {
				exeInstallRoot = candidate
			}
		}
		if exeInstallRoot == "" && (strings.EqualFold(filepath.Base(exe), "magterm.exe") || strings.EqualFold(filepath.Base(exe), "magterm-agent.exe")) {
			singleExe = exe
		}
		batch := "ping 127.0.0.1 -n 2 >nul"
		if selfPID > 0 {
			batch += fmt.Sprintf(" & taskkill /F /PID %d >nul 2>&1 & ping 127.0.0.1 -n 2 >nul", selfPID)
		}
		batch += ` & if defined MT_PURGE_ROOT rmdir /s /q "%MT_PURGE_ROOT%" >nul 2>&1`
		batch += ` & if defined MT_PURGE_EXE del /f /q "%MT_PURGE_EXE%" >nul 2>&1`
		batch += ` & if defined MT_PURGE_STORE rmdir /s /q "%MT_PURGE_STORE%" >nul 2>&1`
		cmd := exec.Command("cmd.exe", "/d", "/c", batch)
		cmd.Dir = os.TempDir()
		cmd.Env = append(os.Environ(),
			"MT_PURGE_ROOT="+exeInstallRoot,
			"MT_PURGE_EXE="+singleExe,
			"MT_PURGE_STORE="+purgeStore,
		)
		cmd.Stdin = nil
		cmd.Stdout = nil
		cmd.Stderr = nil
		setFullyDetachedCleanerCmd(cmd)
		if cmd.Start() == nil {
			_ = cmd.Process.Release()
		}
		return
	}

	if strings.Contains(exe, ".app/Contents/MacOS/") {
		exe = ""
	} else if home, _ := os.UserHomeDir(); home != "" {
		cleanExe := filepath.Clean(exe)
		joinedBin := filepath.Clean(filepath.Join(home, ".local", "bin", "magterm"))
		joinedAgentBin := filepath.Clean(filepath.Join(home, ".local", "bin", "magterm-agent"))
		if cleanExe != joinedBin && cleanExe != joinedAgentBin {
			exe = ""
		}
	} else {
		exe = ""
	}

	var script strings.Builder
	script.WriteString("sleep 0.4; ")
	if selfPID > 0 {
		fmt.Fprintf(&script, "kill -TERM %d 2>/dev/null || true; sleep 0.4; ", selfPID)
	}
	if exe != "" {
		fmt.Fprintf(&script, "rm -f %s 2>/dev/null || true; ", strconv.Quote(exe))
	}
	if purgeStore != "" {
		fmt.Fprintf(&script, "rm -rf %s 2>/dev/null || true; ", strconv.Quote(purgeStore))
	}
	cmd := exec.Command("/bin/sh", "-c", script.String())
	cmd.Dir = os.TempDir()
	cmd.Stdin = nil
	cmd.Stdout = nil
	cmd.Stderr = nil
	setFullyDetachedCleanerCmd(cmd)
	if cmd.Start() == nil {
		_ = cmd.Process.Release()
	}
}

// TriggerEndpointSelfUninstall unbinds the endpoint immediately; if it is a
// pure controlled terminal, it also removes autostart, schedules directory &
// binary removal, and (in production daemon processes) terminates cleanly.
func TriggerEndpointSelfUninstall(store *engine.Store, allowExit bool) string {
	if store == nil {
		return "unbind_only"
	}
	_ = RemoveJoinedBundle(store.Dir)
	if !IsPureControlledEndpoint(store) {
		return "unbind_only"
	}
	if productionSelfUninstallEnabled.Load() {
		selfUninstallOnce.Do(func() {
			unregisterEndpointAutostart()
			if allowExit {
				spawnDetachedSelfCleaner(os.Getpid(), store.Dir)
				go func() {
					time.Sleep(220 * time.Millisecond)
					_ = store.Close()
					os.Exit(0)
				}()
			}
		})
	}
	return "full_uninstall"
}

// remoteUninstallBeforeDelete attempts an immediate authenticated E2EE
// self-uninstall on a Relay node before its controller record is deleted,
// including a backwards-compatible fallback for <= 1.2.8 endpoints.
func (s Server) remoteUninstallBeforeDelete(ctx context.Context, existing engine.Node) string {
	if existing.IsNativeSSH() {
		return "ssh_zero_footprint"
	}
	if !existing.IsRelay() {
		return "unbind_only"
	}
	if slicesContains(existing.Tags, "nearby:paired") {
		return "unbind_only"
	}
	rem, err := pinnedRemote(s.Store, existing, 4*time.Second)
	if err != nil {
		return "queued_on_relay"
	}
	uctx, cancel := context.WithTimeout(ctx, 4*time.Second)
	defer cancel()

	raw, err := rem.Request(uctx, http.MethodPost, "/api/v1/agent/self-uninstall", strings.NewReader("{}"))
	if err == nil {
		var resp struct {
			Mode string `json:"mode"`
		}
		_ = json.NewDecoder(bytes.NewReader(raw)).Decode(&resp)
		if resp.Mode == "unbind_only" {
			return "unbind_only"
		}
		return "started"
	}

	// Backwards-compatibility fallback for <= 1.2.8 pure terminal endpoints
	// that are online over E2EE right now but predate /api/v1/agent/self-uninstall.
	if !existing.IsGateway() && strings.Contains(err.Error(), "404") {
		if s.legacyRemoteUninstallOverExec(uctx, rem) {
			return "started"
		}
	}
	return "queued_on_relay"
}

func (s Server) legacyRemoteUninstallOverExec(ctx context.Context, rem Remote) bool {
	rtRaw, err := rem.Request(ctx, http.MethodGet, "/api/v1/runtime", nil)
	if err != nil {
		return false
	}
	var rt engine.RuntimeSummary
	if json.Unmarshal(rtRaw, &rt) != nil {
		return false
	}
	wsRaw, err := rem.Request(ctx, http.MethodGet, "/api/v1/workspaces", nil)
	if err == nil {
		var wss []engine.Workspace
		if json.Unmarshal(wsRaw, &wss) == nil {
			for _, w := range wss {
				if w.Name != "remote" {
					return false
				}
			}
		}
	}

	var cmdStr string
	if rt.OS == "windows" {
		cmdStr = `$ErrorActionPreference = 'SilentlyContinue'
schtasks.exe /Delete /F /TN Magterm >$null 2>&1
reg.exe delete "HKCU\Software\Microsoft\Windows\CurrentVersion\Run" /v Magterm /f >$null 2>&1
$cmdline = 'cmd.exe /d /c ping 127.0.0.1 -n 2 >nul & schtasks /Delete /F /TN Magterm >nul 2>&1 & reg delete "HKCU\Software\Microsoft\Windows\CurrentVersion\Run" /v Magterm /f >nul 2>&1 & taskkill /F /IM magterm.exe >nul 2>&1 & ping 127.0.0.1 -n 2 >nul & rmdir /s /q "%LOCALAPPDATA%\Magterm" >nul 2>&1 & rmdir /s /q "%APPDATA%\Magterm" >nul 2>&1'
$wmi = Invoke-CimMethod -ClassName Win32_Process -MethodName Create -Arguments @{ CommandLine = $cmdline }
if (-not $wmi -or $wmi.ReturnValue -ne 0) {
  Start-Process -FilePath 'cmd.exe' -WindowStyle Hidden -WorkingDirectory $env:TEMP -ArgumentList '/d','/c','ping 127.0.0.1 -n 2 >nul & taskkill /F /IM magterm.exe >nul 2>&1 & ping 127.0.0.1 -n 2 >nul & rmdir /s /q "%LOCALAPPDATA%\Magterm" >nul 2>&1 & rmdir /s /q "%APPDATA%\Magterm" >nul 2>&1'
}
Write-Output 'LEGACY_WIN_UNINSTALL_OK'`
	} else {
		cmdStr = `nohup /bin/sh -c 'sleep 1; systemctl --user disable --now magterm.service >/dev/null 2>&1 || true; rm -f "$HOME/.config/systemd/user/magterm.service" "$HOME/.local/bin/magterm" >/dev/null 2>&1 || true; pkill -f "magterm (serve|agent)" >/dev/null 2>&1 || true; sleep 1; rm -rf "$HOME/.magterm" >/dev/null 2>&1 || true' >/dev/null 2>&1 & echo LEGACY_UNIX_UNINSTALL_OK`
	}

	waitMs := 3500
	payload, _ := json.Marshal(ExecArgs{
		Workspace: "remote",
		Command:   cmdStr,
		WaitMs:    &waitMs,
	})
	rep, dErr := rem.Dispatch(ctx, "exec", payload)
	return dErr == nil && !rep.IsError && strings.Contains(rep.Text, "_UNINSTALL_OK")
}

func (s Server) registerSelfUninstallRoute(mux *http.ServeMux) {
	mux.HandleFunc("POST /api/v1/agent/self-uninstall", s.auth(func(w http.ResponseWriter, r *http.Request, p engine.Principal) {
		if !p.Admin {
			fail(w, engine.ErrDenied)
			return
		}
		var req struct {
			NoExit bool `json:"no_exit,omitempty"`
		}
		_ = json.NewDecoder(bytes.NewReader(readSmallBody(r))).Decode(&req)
		mode := TriggerEndpointSelfUninstall(s.Store, !req.NoExit)
		write(w, 200, map[string]any{
			"uninstalling": mode == "full_uninstall",
			"mode":         mode,
		})
	}))
}

func readSmallBody(r *http.Request) []byte {
	if r == nil || r.Body == nil {
		return nil
	}
	defer r.Body.Close()
	var buf [512]byte
	n, _ := r.Body.Read(buf[:])
	return buf[:n]
}
