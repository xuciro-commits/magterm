package gateway

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"magterm/internal/engine"
	"magterm/internal/testfixture"
)

// Exercise the production HTTP handler, real persisted jobs and real process
// launch behind an in-memory transport. Only the response is fault-injected.
func TestProductionExecutionLostReply(t *testing.T) {
	for _, fault := range []string{"drop", "truncate", "half-open"} {
		t.Run(fault, func(t *testing.T) {
			dir, root := t.TempDir(), t.TempDir()
			marker := filepath.Join(root, "marker")
			st, e := engine.Open(dir)
			if e != nil {
				t.Fatal(e)
			}
			defer func() {
				if st != nil {
					st.Close()
				}
			}()
			if _, e = st.AddWorkspace(engine.Admin, engine.Workspace{Name: "main", Root: root}); e != nil {
				t.Fatal(e)
			}
			token, e := st.AdminToken()
			if e != nil {
				t.Fatal(e)
			}
			handler := Server{Store: st, AdminToken: token}.Handler()
			var calls atomic.Int32
			delivered := make(chan struct{})
			release := make(chan struct{})
			endpoint := testfixture.NewMemoryHTTP(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				rec := httptest.NewRecorder()
				handler.ServeHTTP(rec, r)
				if rec.Code != 200 {
					t.Errorf("real dispatch failed: %d %s", rec.Code, rec.Body)
					http.Error(w, "fixture", 500)
					return
				}
				if fault == "half-open" {
					close(delivered)
					<-release
					return
				}
				c, rw, e := w.(http.Hijacker).Hijack()
				if e != nil {
					t.Error(e)
					return
				}
				defer c.Close()
				if fault == "truncate" {
					_, _ = rw.WriteString("HTTP/1.1 200 OK\r\nContent-Length: 100\r\n\r\n{\"text\":")
					_ = rw.Flush()
				}
			}))
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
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
			r := NewRemote("http://localhost", token)
			r.HTTP.Transport = &http.Transport{DialContext: endpoint.DialContext, DisableKeepAlives: true}
			raw, _ := json.Marshal(map[string]any{"workspace": "main", "command": "printf x >> " + strconvQuote(marker), "request_id": "lost-real-reply"})
			_, e = r.Dispatch(ctx, "exec", raw)
			close(release)
			endpoint.Close()
			if engine.ErrorEffect(e) != engine.EffectUnknown || calls.Load() != 1 {
				t.Fatalf("first dispatch err=%v effect=%s calls=%d", e, engine.ErrorEffect(e), calls.Load())
			}
			if b, e := os.ReadFile(marker); e != nil || string(b) != "x" {
				t.Fatalf("first effect %q %v", b, e)
			}
			jobs, e := st.Jobs(engine.Admin)
			if e != nil || len(jobs) != 1 {
				t.Fatalf("jobs=%v err=%v", jobs, e)
			}
			original := jobs[0].ID
			// Reopen the durable store, then retry over a separate memory connection.
			st.Close()
			st = nil
			st, e = engine.Open(dir)
			if e != nil {
				t.Fatal(e)
			}
			endpoint2 := testfixture.NewMemoryHTTP(Server{Store: st, AdminToken: token}.Handler())
			defer endpoint2.Close()
			r.HTTP.Transport = &http.Transport{DialContext: endpoint2.DialContext, DisableKeepAlives: true}
			rep, e := r.Dispatch(context.Background(), "exec", raw)
			if e != nil || rep.IsError {
				t.Fatalf("retry: %+v %v", rep, e)
			}
			if b, e := os.ReadFile(marker); e != nil || string(b) != "x" {
				t.Fatalf("replayed side effect %q %v", b, e)
			}
			jobs, e = st.Jobs(engine.Admin)
			if e != nil || len(jobs) != 1 || jobs[0].ID != original {
				t.Fatalf("job not reused: %v err=%v", jobs, e)
			}
			t.Logf("%s: real job survives store reopen; one process effect", fault)
		})
	}
}
