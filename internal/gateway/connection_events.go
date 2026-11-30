package gateway

import (
	"encoding/json"
	"fmt"
	"net/http"
	"time"

	"magterm/internal/engine"
	"magterm/internal/tunnel"
)

type ConnectionSnapshot struct {
	Protocols    map[string]ProtocolStatus        `json:"protocols"`
	At           int64                            `json:"at"`
	Available    bool                             `json:"available"`
	Tunnels      []tunnel.View                    `json:"tunnels"`
	Locals       []LocalView                      `json:"locals"`
	Observations map[string]engine.MCPObservation `json:"observations"`
	TunnelError  bool                             `json:"tunnel_error"`
	LocalError   bool                             `json:"local_error"`
}

func (s Server) connections(r *http.Request, p engine.Principal) ConnectionSnapshot {
	v := ConnectionSnapshot{At: time.Now().UnixMilli(), Tunnels: []tunnel.View{}, Locals: []LocalView{}, Observations: map[string]engine.MCPObservation{}, Protocols: map[string]ProtocolStatus{}}
	if s.Tunnels != nil {
		v.Available = s.Tunnels.Available()
		ts, e := s.Tunnels.List(p)
		if e != nil {
			v.TunnelError = true
		} else {
			v.Tunnels = ts
		}
	}
	ls, e := s.Store.LocalClients(p)
	if e != nil {
		v.LocalError = true
	} else {
		for _, l := range ls {
			v.Locals = append(v.Locals, s.localView(r, l))
		}
	}
	// Include generic authenticated clients as well as managed integrations.
	cs, e := s.Store.Clients(p)
	if e == nil {
		for _, c := range cs {
			if !c.Revoked {
				v.Observations[c.Name] = s.Store.MCP.Get(c.Name)
				v.Protocols[c.Name] = protocolStatus(s.Store, c.Name, c.Grants.ConfirmBeforeExec)
			}
		}
	}
	return v
}
func (s Server) registerConnectionEvents(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/v1/integrations/status/events", s.auth(func(w http.ResponseWriter, r *http.Request, p engine.Principal) {
		if !p.Admin {
			fail(w, engine.ErrDenied)
			return
		}
		flusher, ok := w.(http.Flusher)
		if !ok {
			http.Error(w, "stream unavailable", 500)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("X-Accel-Buffering", "no")
		// Bounded snapshot stream, renew periodically, no idle background poller.
		ticker := time.NewTicker(4 * time.Second)
		defer ticker.Stop()
		deadline := time.NewTimer(40 * time.Second)
		defer deadline.Stop()
		for {
			watch := s.Store.MCP.Watch()
			b, e := json.Marshal(s.connections(r, p))
			if e != nil {
				return
			}
			if _, e = fmt.Fprintf(w, "event: connections\ndata: %s\n\n", b); e != nil {
				return
			}
			flusher.Flush()
			select {
			case <-r.Context().Done():
				return
			case <-deadline.C:
				return
			case <-ticker.C:
			case <-watch:
				// Coalesce bursts of calls; do not spawn health probes for every RPC.
				delay := time.NewTimer(time.Second)
				select {
				case <-r.Context().Done():
					delay.Stop()
					return
				case <-deadline.C:
					delay.Stop()
					return
				case <-delay.C:
				}
			}
		}
	}))
}
