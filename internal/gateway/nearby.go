package gateway

import (
	"magterm/internal/engine"
	"net/http"
)

// Nearby discovery adds address hints for paired devices, never permission.
func (s Server) registerNearby(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/v1/nearby", s.auth(func(w http.ResponseWriter, r *http.Request, p engine.Principal) {
		if !p.Admin {
			fail(w, engine.ErrDenied)
			return
		}
		write(w, 200, map[string]bool{"enabled": s.Store.NearbyEnabled()})
	}))
	mux.HandleFunc("PUT /api/v1/nearby", s.auth(func(w http.ResponseWriter, r *http.Request, p engine.Principal) {
		if !p.Admin {
			fail(w, engine.ErrDenied)
			return
		}
		var v struct {
			Enabled bool `json:"enabled"`
		}
		if e := decode(w, r, &v); e != nil {
			fail(w, e)
			return
		}
		e := s.Store.SetNearbyEnabled(v.Enabled)
		respond(w, map[string]bool{"enabled": s.Store.NearbyEnabled()}, e)
	}))
}
