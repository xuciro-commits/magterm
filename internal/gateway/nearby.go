package gateway

import (
	"context"
	"magterm/internal/engine"
	"magterm/internal/relay"
	"net/http"
	"time"
)

// Nearby discovery adds address hints for paired devices, never permission.
func (s Server) registerNearby(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/v1/nearby", s.auth(func(w http.ResponseWriter, r *http.Request, p engine.Principal) {
		if !p.Admin {
			fail(w, engine.ErrDenied)
			return
		}
		write(w, 200, s.nearbyState())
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
		if e == nil && !v.Enabled && s.Pairing != nil {
			s.Pairing.Close()
		}
		respond(w, s.nearbyState(), e)
	}))
	if s.Pairing == nil {
		return
	}
	mux.HandleFunc("DELETE /api/v1/nearby/binding", s.auth(func(w http.ResponseWriter, r *http.Request, p engine.Principal) {
		if !p.Admin {
			fail(w, engine.ErrDenied)
			return
		}
		e := s.Pairing.Unbind()
		respond(w, s.nearbyState(), e)
	}))
	mux.HandleFunc("POST /api/v1/nearby/pair-window", s.auth(func(w http.ResponseWriter, r *http.Request, p engine.Principal) {
		if !p.Admin {
			fail(w, engine.ErrDenied)
			return
		}
		code, expires, e := s.Pairing.Open()
		w.Header().Set("Cache-Control", "no-store")
		respond(w, map[string]any{"code": code, "expires": expires}, e)
	}))
	mux.HandleFunc("DELETE /api/v1/nearby/pair-window", s.auth(func(w http.ResponseWriter, r *http.Request, p engine.Principal) {
		if !p.Admin {
			fail(w, engine.ErrDenied)
			return
		}
		s.Pairing.Close()
		write(w, 200, map[string]bool{"closed": true})
	}))
	mux.HandleFunc("GET /api/v1/nearby/offers", s.auth(func(w http.ResponseWriter, r *http.Request, p engine.Principal) {
		if !p.Admin || !s.Store.NearbyEnabled() {
			fail(w, engine.ErrDenied)
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), time.Second)
		defer cancel()
		write(w, 200, relay.DiscoverNearbyOffers(ctx))
	}))
	mux.HandleFunc("POST /api/v1/nearby/pair", s.auth(func(w http.ResponseWriter, r *http.Request, p engine.Principal) {
		if !p.Admin {
			fail(w, engine.ErrDenied)
			return
		}
		var req struct {
			Code  string `json:"code"`
			Label string `json:"label"`
		}
		if e := decode(w, r, &req); e != nil {
			fail(w, e)
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), 12*time.Second)
		defer cancel()
		n, e := s.PairNearby(ctx, req.Code, req.Label)
		respond(w, n, e)
	}))

}

func (s Server) nearbyState() map[string]any {
	v := map[string]any{"enabled": s.Store.NearbyEnabled()}
	if s.Pairing != nil {
		bound, expires := s.Pairing.Binding()
		v["bound"] = bound
		v["expires"] = expires
	}
	return v
}
