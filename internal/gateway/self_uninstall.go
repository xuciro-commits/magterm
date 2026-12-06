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
	selfUninstallOwned             bool
)

func EnableProductionSelfUninstall() {
	productionSelfUninstallEnabled.Store(true)
}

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

// A fixed service name is not an instance identity. A temporary daemon can
// share the same UID with an installed service; HOME and store isolation are
// insufficient. Require the service manager's actual main PID to match us.
func launchdOwnsPID(output string, pid int) bool {
	if pid <= 0 {
		return false
	}
	for _, line := range strings.Split(output, "\n") {
		if strings.HasPrefix(line, "\tpid = ") {
			n, err := strconv.Atoi(strings.TrimSpace(strings.TrimPrefix(line, "\tpid = ")))
			return err == nil && n == pid
		}
	}
	return false
}
func systemdOwnsPID(output string, pid int) bool {
	n, err := strconv.Atoi(strings.TrimSpace(output))
	return err == nil && pid > 0 && n == pid
}

func unregisterEndpointAutostart() bool {
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
	defer cancel()
	switch runtime.GOOS {
	case "linux":
		probe := exec.CommandContext(ctx, "systemctl", "--user", "show", "--property=MainPID", "--value", "magterm.service")
		out, err := probe.Output()
		if err != nil || !systemdOwnsPID(string(out), os.Getpid()) {
			return false
		}
		c := exec.CommandContext(ctx, "systemctl", "--user", "disable", "--now", "magterm.service")
		setDetachedGatewayCmd(c)
		if c.Run() != nil {
			return false
		}
		if config, err := os.UserConfigDir(); err == nil {
			_ = os.Remove(filepath.Join(config, "systemd", "user", "magterm.service"))
		}
		_ = exec.CommandContext(ctx, "systemctl", "--user", "daemon-reload").Run()
		return true
	case "darwin":
		exe, _ := os.Executable()
		if strings.Contains(exe, ".app/Contents/MacOS/") {
			return false
		}
		target := "gui/" + strconv.Itoa(os.Getuid()) + "/dev.magterm"
		out, err := exec.CommandContext(ctx, "/bin/launchctl", "print", target).Output()
		if err != nil || !launchdOwnsPID(string(out), os.Getpid()) {
			return false
		}
		b := exec.CommandContext(ctx, "/bin/launchctl", "bootout", target)
		setDetachedGatewayCmd(b)
		if b.Run() != nil {
			return false
		}
		if home, err := os.UserHomeDir(); err == nil && home != "" {
			_ = os.Remove(filepath.Join(home, "Library", "LaunchAgents", "dev.magterm.plist"))
		}
		return true
	default:
		// Windows task/Run entry may launch a different daemon through a wrapper.
		// Without an authoritative ownership proof, leave global registration alone.
		return false
	}
}

func spawnDetachedSelfCleaner(selfPID int, storeDir string, ownsService bool) {
	exe, _ := os.Executable()
	if resolved, err := filepath.EvalSymlinks(exe); err == nil && resolved != "" {
		exe = resolved
	}
	purgeStore := safeStorePurgeDir(storeDir)
	if !ownsService {
		exe = ""
	}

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

func TriggerEndpointSelfUninstall(store *engine.Store, allowExit bool) string {
	if store == nil {
		return "unbind_only"
	}
	_ = RemoveJoinedBundle(store.Dir)
	if !IsPureControlledEndpoint(store) {
		return "unbind_only"
	}
	if productionSelfUninstallEnabled.Load() {
		// Never tear down a service on a no-exit request; Windows requires a
		// local explicit uninstall until registration ownership can be proved.
		if !allowExit || runtime.GOOS == "windows" {
			return "unbind_only"
		}
		selfUninstallOnce.Do(func() {
			selfUninstallOwned = unregisterEndpointAutostart()
			if selfUninstallOwned {
				spawnDetachedSelfCleaner(os.Getpid(), store.Dir, true)
				go func() {
					time.Sleep(220 * time.Millisecond)
					_ = store.Close()
					os.Exit(0)
				}()
			}
		})
		// Unproved ownership means only the pairing was removed. Do not exit
		// or purge a store that may belong to an independently running service.
		if !selfUninstallOwned {
			return "unbind_only"
		}
	}
	return "full_uninstall"
}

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
		if json.NewDecoder(bytes.NewReader(raw)).Decode(&resp) != nil {
			return "queued_on_relay"
		}
		if resp.Mode == "unbind_only" {
			return "unbind_only"
		}
		if resp.Mode == "full_uninstall" {
			return "started"
		}
		return "queued_on_relay"
	}

	// Legacy endpoints without the scoped uninstall API cannot prove ownership.
	// Revocation still unbinds them; never fall back to global pkill/taskkill.
	if strings.Contains(err.Error(), "404") {
		return "unbind_only"
	}
	return "queued_on_relay"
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
