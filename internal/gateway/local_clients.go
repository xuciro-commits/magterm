package gateway

import (
	"context"
	"net"
	"net/http"
	"os"
	"strings"
	"time"

	"magterm/internal/engine"
)

type LocalView struct {
	engine.LocalClient
	WiringOutcomes []wiringOutcome `json:"wiring_outcomes,omitempty"`
	Command        string          `json:"command"`
	Executable     string          `json:"executable"`
	Args           []string        `json:"args"`
	WireStatus     string          `json:"wire_status,omitempty"`
	ConfigPath     string          `json:"config_path,omitempty"`
	EffectMode     string          `json:"effect_mode,omitempty"`
	EffectHint     string          `json:"effect_hint,omitempty"`
	RestartNeeded  bool            `json:"restart_needed,omitempty"`
	RestartKind    string          `json:"restart_kind,omitempty"`
	RestartTarget  string          `json:"restart_target,omitempty"`
	RestartSince   int64           `json:"restart_since,omitempty"`
}

func quoteArg(s string) string {
	if s != "" && strings.IndexFunc(s, func(r rune) bool {
		return !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || strings.ContainsRune("/._:-", r))
	}) < 0 {
		return s
	}
	return "'" + strings.ReplaceAll(s, "'", "'\"'\"'") + "'"
}

func (s Server) localView(r *http.Request, v engine.LocalClient) LocalView {
	exe, _ := os.Executable()
	base := "http://" + r.Host
	if s.BaseURL != "" {
		base = s.BaseURL
	} else if r != nil {
		if addr, ok := r.Context().Value(http.LocalAddrContextKey).(net.Addr); ok {
			base = "http://" + addr.String()
		}
	}
	args := []string{"mcp", "--client", v.Name, "--home", s.Store.Dir, "--url", base}
	cmd := quoteArg(exe)
	for _, a := range args {
		cmd += " " + quoteArg(a)
	}
	if v.Revoked {
		cmd = ""
		args = nil
		exe = ""
	}
	view := LocalView{LocalClient: v, Command: cmd, Executable: exe, Args: args}
	s.populateAgentLifecycle(&view)
	return view
}

func (s Server) registerLocalClients(mux *http.ServeMux) {
	for _, action := range []string{"heartbeat", "close"} {
		mux.HandleFunc("POST /api/v1/integrations/local/sessions/"+action, s.auth(func(w http.ResponseWriter, r *http.Request, p engine.Principal) {
			var req struct {
				ID string `json:"id"`
			}
			if e := decode(w, r, &req); e != nil {
				fail(w, e)
				return
			}
			var e error
			if action == "heartbeat" {
				e = s.Store.LocalHeartbeat(p, req.ID)
			} else {
				e = s.Store.LocalDisconnect(p, req.ID)
			}
			respond(w, map[string]bool{"ok": e == nil}, e)
		}))
	}
	mux.HandleFunc("GET /api/v1/integrations/local", s.auth(func(w http.ResponseWriter, r *http.Request, p engine.Principal) {
		vs, e := s.Store.LocalClients(p)
		if e != nil {
			fail(w, e)
			return
		}
		out := make([]LocalView, 0, len(vs))
		for _, v := range vs {
			out = append(out, s.localView(r, v))
		}
		write(w, 200, out)
	}))
	mux.HandleFunc("POST /api/v1/integrations/local", s.auth(func(w http.ResponseWriter, r *http.Request, p engine.Principal) {
		if !p.Admin {
			fail(w, engine.ErrDenied)
			return
		}
		var req struct {
			Name      string               `json:"name"`
			Workspace string               `json:"workspace"`
			Provider  string               `json:"provider"`
			Grants    *engine.ClientGrants `json:"grants,omitempty"`
			AutoGrant bool                 `json:"auto_grant,omitempty"`
		}
		if e := decode(w, r, &req); e != nil {
			fail(w, e)
			return
		}
		wsName := req.Workspace
		if wsName == "" {
			var wsErr error
			wsName, wsErr = s.ensureDefaultWorkspace(p, "")
			if wsErr != nil {
				fail(w, wsErr)
				return
			}
		}
		grants := engine.OpenClientGrants()
		if req.Grants != nil {
			grants = *req.Grants
		}
		v, e := s.Store.CreateLocalClientWithGrants(p, req.Name, wsName, req.Provider, grants)
		if e != nil {
			fail(w, e)
			return
		}
		if req.AutoGrant {
			autoGrantDefaultCapabilities(s.Store, v.Name)
		}
		lv := s.localView(r, v)
		s.wireLocalAgent(lv)
		lv = s.localView(r, v)
		write(w, 200, lv)
	}))
	// Reapply the existing client without rotating its identity or grants.
	mux.HandleFunc("POST /api/v1/integrations/local/{name}/rewire", s.auth(func(w http.ResponseWriter, r *http.Request, p engine.Principal) {
		if !p.Admin {
			fail(w, engine.ErrDenied)
			return
		}
		vs, e := s.Store.LocalClients(p)
		if e != nil {
			fail(w, e)
			return
		}
		for _, item := range vs {
			if item.Name == r.PathValue("name") && !item.Revoked {
				s.wireLocalAgent(s.localView(r, item))
				write(w, 200, s.localView(r, item))
				return
			}
		}
		fail(w, engine.ErrNotFound)
	}))
	mux.HandleFunc("POST /api/v1/integrations/local/{name}/restart", s.auth(func(w http.ResponseWriter, r *http.Request, p engine.Principal) {
		if !p.Admin {
			fail(w, engine.ErrDenied)
			return
		}
		vs, e := s.Store.LocalClients(p)
		if e != nil {
			fail(w, e)
			return
		}
		for _, item := range vs {
			if item.Name == r.PathValue("name") {
				ctx, cancel := context.WithTimeout(r.Context(), 25*time.Second)
				defer cancel()
				lv := s.localView(r, item)
				if err := s.restartLocalAgentApp(ctx, lv); err != nil {
					fail(w, err)
					return
				}
				write(w, 200, s.localView(r, item))
				return
			}
		}
		fail(w, engine.ErrNotFound)
	}))
	mux.HandleFunc("POST /api/v1/integrations/local/seen", s.auth(func(w http.ResponseWriter, r *http.Request, p engine.Principal) {
		e := s.Store.LocalSeen(p)
		respond(w, map[string]bool{"ok": e == nil}, e)
	}))
}
