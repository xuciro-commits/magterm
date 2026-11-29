package gateway

import (
	"net"
	"net/http"
	"os"
	"strings"

	"quickrun/internal/engine"
)

type LocalView struct {
	engine.LocalClient
	Command    string   `json:"command"`
	Executable string   `json:"executable"`
	Args       []string `json:"args"`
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
	} else if addr, ok := r.Context().Value(http.LocalAddrContextKey).(net.Addr); ok {
		base = "http://" + addr.String()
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
	return LocalView{LocalClient: v, Command: cmd, Executable: exe, Args: args}
}

func (s Server) registerLocalClients(mux *http.ServeMux) {
	s.registerGeminiSetup(mux)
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
		}
		if e := decode(w, r, &req); e != nil {
			fail(w, e)
			return
		}
		grants := engine.DefaultClientGrants()
		if req.Grants != nil {
			grants = *req.Grants
		}
		v, e := s.Store.CreateLocalClientWithGrants(p, req.Name, req.Workspace, req.Provider, grants)
		if e != nil {
			fail(w, e)
			return
		}
		write(w, 200, s.localView(r, v))
	}))
	mux.HandleFunc("POST /api/v1/integrations/local/seen", s.auth(func(w http.ResponseWriter, r *http.Request, p engine.Principal) {
		e := s.Store.LocalSeen(p)
		respond(w, map[string]bool{"ok": e == nil}, e)
	}))
}
