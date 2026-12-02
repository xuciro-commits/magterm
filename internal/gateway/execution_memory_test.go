package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"sync"
	"testing"
	"time"

	"magterm/internal/engine"
	"magterm/internal/testfixture"
)

// Exercise the production HTTP dispatch/Effect boundary without executing a
// shell. A single in-memory fake endpoint survives all path switches.
func TestExecutionMemoryFaultMatrix(t *testing.T) {
	for _, fault := range []string{"preconnect", "drop-reply", "truncated-reply", "half-open"} {
		t.Run(fault, func(t *testing.T) {
			var mu sync.Mutex
			jobs := map[string]string{}
			deliveries, effects := 0, 0
			injected := false
			delivered := make(chan struct{})
			release := make(chan struct{})
			defer close(release)
			endpoint := testfixture.NewMemoryHTTP(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var in struct {
					RequestID string `json:"request_id"`
				}
				if e := json.NewDecoder(r.Body).Decode(&in); e != nil || in.RequestID == "" {
					http.Error(w, "invalid", 400)
					return
				}
				mu.Lock()
				deliveries++
				id, exists := jobs[in.RequestID]
				if !exists {
					effects++
					id = fmt.Sprintf("job-%d", effects)
					jobs[in.RequestID] = id
				}
				first := !injected
				injected = true
				mu.Unlock()
				if first && fault != "preconnect" {
					switch fault {
					case "drop-reply", "truncated-reply":
						c, rw, e := w.(http.Hijacker).Hijack()
						if e != nil {
							t.Error(e)
							return
						}
						defer c.Close()
						if fault == "truncated-reply" {
							_, _ = rw.WriteString("HTTP/1.1 200 OK\r\nContent-Length: 100\r\n\r\n{\"text\":")
							_ = rw.Flush()
						}
						return
					case "half-open":
						close(delivered)
						select {
						case <-r.Context().Done():
						case <-release:
						}
						return
					}
				}
				write(w, 200, ToolReply{Text: id})
			}))
			defer endpoint.Close()
			dial := endpoint.DialContext
			if fault == "preconnect" {
				dial = func(context.Context, string, string) (net.Conn, error) {
					return nil, errors.New("injected dial failure")
				}
			}
			r := NewRemote("http://fake.endpoint", "")
			r.HTTP.Transport = &http.Transport{DialContext: dial, DisableKeepAlives: true}
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			if fault == "half-open" {
				go func() {
					select {
					case <-delivered:
						cancel()
					case <-ctx.Done():
					}
				}()
			}
			raw := json.RawMessage(`{"request_id":"one-operation"}`)
			_, e := r.Dispatch(ctx, "exec", raw)
			want := engine.EffectUnknown
			expected := 1
			if fault == "preconnect" {
				want = engine.EffectNone
				expected = 0
			}
			if got := engine.ErrorEffect(e); got != want {
				t.Fatalf("effect=%q want=%q err=%v", got, want, e)
			}
			mu.Lock()
			n, x := deliveries, effects
			mu.Unlock()
			if n != expected || x != expected {
				t.Fatalf("unexpected automatic replay: deliveries=%d effects=%d", n, x)
			}
			// Reconnect with an independent transport, retaining exactly the same
			// RequestID. Only this explicit retry is allowed to reach the fake endpoint.
			r.HTTP.Transport = &http.Transport{DialContext: endpoint.DialContext, DisableKeepAlives: true}
			rep, e := r.Dispatch(context.Background(), "exec", raw)
			if e != nil || rep.Text != "job-1" {
				t.Fatalf("retry reply=%+v err=%v", rep, e)
			}
			mu.Lock()
			defer mu.Unlock()
			if deliveries != expected+1 || effects != 1 {
				t.Fatalf("after reconnect deliveries=%d effects=%d", deliveries, effects)
			}
		})
	}
}
