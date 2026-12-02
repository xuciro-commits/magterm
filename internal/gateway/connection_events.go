package gateway

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"sync/atomic"
	"time"

	"magterm/internal/engine"
	"magterm/internal/relay"
	"magterm/internal/tunnel"
)

type ConnectionSnapshot struct {
	Protocols    map[string]ProtocolStatus        `json:"protocols"`
	At           int64                            `json:"at"`
	RelaySeq     uint64                           `json:"relay_seq,omitempty"`
	Available    bool                             `json:"available"`
	Tunnels      []tunnel.View                    `json:"tunnels"`
	Locals       []LocalView                      `json:"locals"`
	Observations map[string]engine.MCPObservation `json:"observations"`
	TunnelError  bool                             `json:"tunnel_error"`
	LocalError   bool                             `json:"local_error"`
}

func (s Server) relayWatchURLs() []string {
	seen := map[string]bool{}
	var out []string
	add := func(u string) {
		if u != "" && !seen[u] {
			seen[u] = true
			out = append(out, u)
		}
	}
	add(s.Store.RelayAddress())
	if s.EmbeddedRelay != nil && s.EmbeddedRelay.Status().Enabled {
		add(s.EmbeddedRelay.Status().URL)
	}
	if nodes, err := s.Store.Nodes(); err == nil {
		for _, n := range nodes {
			if n.IsRelay() {
				add(n.URL)
			}
		}
	}
	return out
}

func (s Server) connections(r *http.Request, p engine.Principal, relaySeq uint64) ConnectionSnapshot {
	v := ConnectionSnapshot{At: time.Now().UnixMilli(), RelaySeq: relaySeq, Tunnels: []tunnel.View{}, Locals: []LocalView{}, Observations: map[string]engine.MCPObservation{}, Protocols: map[string]ProtocolStatus{}}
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
	cs, e := s.Store.Clients(p)
	if e == nil {
		for _, c := range cs {
			if !c.Revoked {
				v.Observations[c.Name] = s.Store.MCP.Get(c.Name)
				v.Protocols[c.Name] = protocolStatus(s.Store, c.Name)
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

		var relaySeq atomic.Uint64
		relaySeq.Store(1)
		relayWake := make(chan struct{}, 1)
		wctx, wcancel := context.WithCancel(r.Context())
		defer wcancel()

		if urls := s.relayWatchURLs(); len(urls) > 0 {
			if ctrlKey, err := s.Store.FabricKey(); err == nil {
				for _, relayURL := range urls {
					u := relayURL
					go func() {
						var curRev uint64
						for wctx.Err() == nil {
							_, rev, _, err := relay.WatchGatewayAgents(wctx, u, ctrlKey, curRev, 25000)
							if err != nil || rev == 0 {
								select {
								case <-wctx.Done():
									return
								case <-time.After(2 * time.Second):
									continue
								}
							}
							if curRev != 0 && rev != curRev {
								relaySeq.Add(1)
								select {
								case relayWake <- struct{}{}:
								default:
								}
							}
							curRev = rev
						}
					}()
				}
			}
		}

		ticker := time.NewTicker(4 * time.Second)
		defer ticker.Stop()
		deadline := time.NewTimer(40 * time.Second)
		defer deadline.Stop()
		for {
			watch := s.Store.MCP.Watch()
			b, e := json.Marshal(s.connections(r, p, relaySeq.Load()))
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
			case <-relayWake:
			case <-ticker.C:
			case <-watch:
				delay := time.NewTimer(time.Second)
				select {
				case <-r.Context().Done():
					delay.Stop()
					return
				case <-deadline.C:
					delay.Stop()
					return
				case <-relayWake:
					delay.Stop()
				case <-delay.C:
				}
			}
		}
	}))
}
