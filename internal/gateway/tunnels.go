package gateway

import (
	"errors"
	"net/http"
	"quickrun/internal/engine"
)

func (s Server) registerTunnels(mux *http.ServeMux) {
	admin := func(next func(http.ResponseWriter, *http.Request, engine.Principal)) http.HandlerFunc {
		return s.auth(func(w http.ResponseWriter, r *http.Request, p engine.Principal) {
			if !p.Admin {
				fail(w, engine.ErrDenied)
				return
			}
			if s.Tunnels == nil {
				fail(w, errors.New("当前服务未启用隧道管理"))
				return
			}
			next(w, r, p)
		})
	}
	mux.HandleFunc("GET /api/v1/integrations/chatgpt", admin(func(w http.ResponseWriter, r *http.Request, p engine.Principal) {
		v, e := s.Tunnels.List(p)
		if e != nil {
			fail(w, e)
			return
		}
		write(w, 200, map[string]any{"available": s.Tunnels.Available(), "tunnels": v})
	}))
	mux.HandleFunc("POST /api/v1/integrations/chatgpt", admin(func(w http.ResponseWriter, r *http.Request, p engine.Principal) {
		var v engine.TunnelCreate
		if e := decode(w, r, &v); e != nil {
			fail(w, e)
			return
		}
		out, e := s.Tunnels.Create(p, v)
		respond(w, out, e)
	}))
	mux.HandleFunc("POST /api/v1/integrations/chatgpt/{name}/rotate", admin(func(w http.ResponseWriter, r *http.Request, p engine.Principal) {
		var v struct {
			RuntimeKey string `json:"runtime_key"`
		}
		if e := decode(w, r, &v); e != nil {
			fail(w, e)
			return
		}
		out, e := s.Tunnels.Rotate(p, r.PathValue("name"), v.RuntimeKey)
		respond(w, out, e)
	}))
	for _, action := range []string{"start", "stop"} {
		mux.HandleFunc("POST /api/v1/integrations/chatgpt/{name}/"+action, admin(func(w http.ResponseWriter, r *http.Request, p engine.Principal) {
			v, e := s.Tunnels.Set(p, r.PathValue("name"), action == "start")
			respond(w, v, e)
		}))
	}
}
