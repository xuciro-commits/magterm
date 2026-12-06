package gateway

import (
	"magterm/internal/engine"
	"net/http"
)

func (s Server) registerTerminalSettings(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/v1/terminal-settings", s.auth(func(w http.ResponseWriter, r *http.Request, p engine.Principal) {
		if !p.Admin {
			fail(w, engine.ErrDenied)
			return
		}
		write(w, 200, map[string]int{"wait_timeout_s": s.Store.TerminalWaitSeconds()})
	}))
	mux.HandleFunc("PUT /api/v1/terminal-settings", s.auth(func(w http.ResponseWriter, r *http.Request, p engine.Principal) {
		var req struct {
			Timeout int `json:"wait_timeout_s"`
		}
		if e := decode(w, r, &req); e != nil {
			fail(w, e)
			return
		}
		if e := s.Store.SetTerminalWaitSeconds(p, req.Timeout); e != nil {
			fail(w, e)
			return
		}
		write(w, 200, map[string]int{"wait_timeout_s": s.Store.TerminalWaitSeconds()})
	}))
}
