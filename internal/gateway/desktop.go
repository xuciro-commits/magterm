package gateway

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"os/exec"
	"strings"
	"time"

	"magterm/internal/engine"
	"magterm/internal/tcc"
)

type cuaDriverStatus struct {
	Installed       bool                    `json:"installed"`
	Binary          string                  `json:"binary,omitempty"`
	AppBundle       string                  `json:"app_bundle,omitempty"`
	Version         string                  `json:"version,omitempty"`
	Accessibility   bool                    `json:"accessibility"`
	ScreenRecording bool                    `json:"screen_recording"`
	MCPCommand      string                  `json:"mcp_command,omitempty"`
	CLIExample      string                  `json:"cli_example,omitempty"`
	VirtualDisplays []TrackedVirtualDisplay `json:"virtual_displays,omitempty"`
}

type desktopStatusResponse struct {
	MagtermTCC tcc.Status         `json:"magterm_tcc"`
	CuaDriver  cuaDriverStatus    `json:"cua_driver"`
	Browser    browserStatus      `json:"agent_browser"`
	Glass      GlassSidecarStatus `json:"glass"`
}

type browserStatus struct {
	Installed bool   `json:"installed"`
	Binary    string `json:"binary,omitempty"`
	Version   string `json:"version,omitempty"`
}

func resolveBrowserBinary() string {
	for _, p := range []string{"/opt/homebrew/bin/agent-browser", "/usr/local/bin/agent-browser"} {
		if st, e := os.Stat(p); e == nil && st.Mode().IsRegular() && st.Mode().Perm()&0111 != 0 {
			return p
		}
	}
	p, _ := exec.LookPath("agent-browser")
	return p
}
func probeBrowser(ctx context.Context) browserStatus {
	bin := resolveBrowserBinary()
	if bin == "" {
		return browserStatus{}
	}
	st := browserStatus{Installed: true, Binary: bin}
	c, cancel := context.WithTimeout(ctx, 1500*time.Millisecond)
	defer cancel()
	if out, e := exec.CommandContext(c, bin, "--version").Output(); e == nil {
		st.Version = strings.TrimSpace(string(out))
		if len(st.Version) > 512 {
			st.Version = st.Version[:512]
		}
	}
	return st
}
func resolveCuaBinary() string {
	if env := strings.TrimSpace(os.Getenv("MAGTERM_CUA_BIN")); env != "" {
		if st, err := os.Stat(env); err == nil && !st.IsDir() {
			return env
		}
		return ""
	}
	for _, p := range []string{
		"/opt/homebrew/bin/cua-driver",
		"/usr/local/bin/cua-driver",
		"/Applications/CuaDriver.app/Contents/MacOS/cua-driver",
	} {
		if st, err := os.Stat(p); err == nil && !st.IsDir() {
			return p
		}
	}
	if p, err := exec.LookPath("cua-driver"); err == nil {
		return p
	}
	return ""
}

func probeCuaDriver(ctx context.Context) cuaDriverStatus {
	bin := resolveCuaBinary()
	if bin == "" {
		return cuaDriverStatus{Installed: false}
	}
	st := cuaDriverStatus{
		Installed:  true,
		Binary:     bin,
		MCPCommand: bin + " mcp",
		CLIExample: "cua-driver list_windows '{\"on_screen_only\":true}'",
	}
	if _, err := os.Stat("/Applications/CuaDriver.app"); err == nil {
		st.AppBundle = "/Applications/CuaDriver.app"
	}

	vctx, cancel := context.WithTimeout(ctx, 1500*time.Millisecond)
	defer cancel()
	if out, err := exec.CommandContext(vctx, bin, "--version").Output(); err == nil {
		st.Version = strings.TrimSpace(string(out))
	}

	pctx, pcancel := context.WithTimeout(ctx, 2000*time.Millisecond)
	defer pcancel()
	out, _ := exec.CommandContext(pctx, bin, "permissions", "status").CombinedOutput()
	for _, line := range strings.Split(string(out), "\n") {
		lower := strings.ToLower(line)
		granted := strings.Contains(lower, "on") && !strings.Contains(lower, "off") && !strings.Contains(line, "❌")
		if strings.Contains(lower, "accessibility") {
			st.Accessibility = granted || strings.Contains(line, "✅")
		}
		if strings.Contains(lower, "screen recording") {
			st.ScreenRecording = granted || strings.Contains(line, "✅")
		}
	}
	st.VirtualDisplays = ActiveVirtualDisplays()
	return st
}

func (s Server) registerDesktop(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/v1/desktop", s.auth(func(w http.ResponseWriter, r *http.Request, p engine.Principal) {
		if !p.Admin {
			fail(w, engine.ErrDenied)
			return
		}
		tccSt, _ := tcc.Inspect(false)
		write(w, 200, desktopStatusResponse{
			MagtermTCC: tccSt,
			CuaDriver:  probeCuaDriver(r.Context()),
			Browser:    probeBrowser(r.Context()),
			Glass:      ProbeGlassSidecar(r.Context(), s.Store, "local"),
		})
	}))

	mux.HandleFunc("POST /api/v1/desktop/permissions/open", s.auth(func(w http.ResponseWriter, r *http.Request, p engine.Principal) {
		if !p.Admin {
			fail(w, engine.ErrDenied)
			return
		}
		var req struct {
			Item string `json:"item"`
		}
		if e := decode(w, r, &req); e != nil {
			fail(w, e)
			return
		}
		switch req.Item {
		case "full_disk_access", "accessibility", "screen_capture":
		default:
			write(w, 400, map[string]any{"error": "未知权限项"})
			return
		}
		url, e := tcc.OpenSettings(req.Item)
		respond(w, map[string]any{"ok": e == nil, "settings_url": url}, e)
	}))
	mux.HandleFunc("POST /api/v1/desktop/grant", s.auth(func(w http.ResponseWriter, r *http.Request, p engine.Principal) {
		if !p.Admin {
			fail(w, engine.ErrDenied)
			return
		}
		var req struct {
			Target string `json:"target"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		if req.Target == "magterm" {
			st, err := tcc.Inspect(true)
			if err != nil {
				fail(w, err)
				return
			}
			write(w, 200, map[string]any{"ok": true, "target": "magterm", "magterm_tcc": st})
			return
		}
		bin := resolveCuaBinary()
		if bin == "" {
			write(w, 404, map[string]any{"error": "尚未安装 Cua Driver"})
			return
		}
		cmd := exec.Command(bin, "permissions", "grant")
		setDetachedGatewayCmd(cmd)
		if err := cmd.Start(); err != nil {
			fail(w, err)
			return
		}
		go func() { _ = cmd.Wait() }()
		write(w, 200, map[string]any{"ok": true, "target": "cua", "message": "已唤起 CuaDriver.app 原生授权向导"})
	}))
}
