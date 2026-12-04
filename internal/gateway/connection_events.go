package gateway

import (
	"bytes"
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"time"

	"magterm/internal/engine"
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
	MobileStamp  string                           `json:"mobile_stamp,omitempty"`
	CollabSeq    uint64                           `json:"collab_seq,omitempty"`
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
	cSeq, _ := s.Store.CollabBoardWatch()
	v := ConnectionSnapshot{At: time.Now().UnixMilli(), RelaySeq: relaySeq, MobileStamp: MobileSnapshotStamp(s.Store.Dir), CollabSeq: cSeq, Tunnels: []tunnel.View{}, Locals: []LocalView{}, Observations: map[string]engine.MCPObservation{}, Protocols: map[string]ProtocolStatus{}}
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

		sub := s.Store.SubscribeRelays()
		defer sub.Close()

		modern := r.URL.Query().Get("console") == "1"
		var console *engine.ConsoleSubscription
		if modern {
			console = s.Store.SubscribeConsole(s.consoleProjection)
			defer console.Close()
		}
		ticker := time.NewTicker(4 * time.Second)
		defer ticker.Stop()
		rc := http.NewResponseController(w)
		var deadline <-chan time.Time
		if !modern || rc.SetWriteDeadline(time.Now().Add(10*time.Second)) != nil {
			timer := time.NewTimer(40 * time.Second)
			defer timer.Stop()
			deadline = timer.C
		}
		var previous []byte
		refreshConnections := true
		var sent map[string]json.RawMessage
		var sentRoute uint64
		routeInitialized := false
		send := func(event string, b []byte) bool {
			if modern && deadline == nil {
				if rc.SetWriteDeadline(time.Now().Add(10*time.Second)) != nil {
					return false
				}
			}
			if _, e := fmt.Fprintf(w, "event: %s\ndata: %s\n\n", event, b); e != nil {
				return false
			}
			flusher.Flush()
			return true
		}
		for {
			live, e := s.principal(r)
			if e != nil || !live.Admin {
				return
			}
			relaySeq, relayWake := s.Store.RelayEvents.Snapshot()
			mobWake := mobileWatch()
			_, collabWake := s.Store.CollabBoardWatch()
			watch := s.Store.MCP.Watch()
			if refreshConnections {
				sub.Update(s.relayWatchURLs())
				snapshot := s.connections(r, p, relaySeq)
				compare := snapshot
				compare.At = 0
				key, e := json.Marshal(compare)
				if e != nil {
					return
				}
				if !modern || !bytes.Equal(previous, key) {
					b, e := json.Marshal(snapshot)
					if e != nil || !send("connections", b) {
						return
					}
					previous = key
				} else if !send("heartbeat", []byte("{}")) {
					return
				}
			}
			refreshConnections = true
			var consoleWake, routeWake <-chan struct{}
			if modern {
				routeSeq, wakeRoute := s.Store.Routes.Watch()
				routeWake = wakeRoute
				if !routeInitialized || routeSeq != sentRoute {
					raw, _ := json.Marshal(map[string]uint64{"revision": routeSeq})
					if !send("route", raw) {
						return
					}
					sentRoute = routeSeq
					routeInitialized = true
				}
				seq, state, wake := console.Snapshot()
				consoleWake = wake
				delta := map[string]json.RawMessage{}
				for k, v := range state {
					if !bytes.Equal(sent[k], v) {
						if len(v) > 768<<10 {
							delta[k] = json.RawMessage("null")
						} else {
							delta[k] = v
						}
					}
				}
				if len(delta) > 0 {
					raw, e := json.Marshal(struct {
						Revision uint64                     `json:"revision"`
						Sections map[string]json.RawMessage `json:"sections"`
					}{seq, delta})
					if e != nil {
						return
					}
					if len(raw) > 900<<10 {
						for k, v := range delta {
							one, e := json.Marshal(map[string]any{"revision": seq, "sections": map[string]json.RawMessage{k: v}})
							if e != nil || !send("console", one) {
								return
							}
						}
					} else if !send("console", raw) {
						return
					}
					sent = maps.Clone(state)
				}
			}
			select {
			case <-r.Context().Done():
				return
			case <-deadline:
				return
			case <-relayWake:
			case <-mobWake:
			case <-collabWake:
			case <-ticker.C:
			case <-consoleWake:
				refreshConnections = false
			case <-routeWake:
				refreshConnections = false
			case <-watch:
				delay := time.NewTimer(time.Second)
				select {
				case <-r.Context().Done():
					delay.Stop()
					return
				case <-deadline:
					delay.Stop()
					return
				case <-relayWake:
				case <-consoleWake:
				case <-delay.C:
				}
				delay.Stop()
			}
		}
	}))
}
