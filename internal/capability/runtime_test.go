package capability

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"magterm/internal/mcp"
)

func TestRuntimeIdentityReuseAndInvalidation(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	var rt Runtime
	defer rt.Close()
	srv := mcp.NewServer(&mcp.Implementation{Name: "fixture", Version: "2.4"}, nil)
	entered, stopped := make(chan struct{}), make(chan struct{})
	mcp.AddTool(srv, &mcp.Tool{Name: "wait"}, func(c context.Context, _ *mcp.CallToolRequest, _ struct{}) (*mcp.CallToolResult, any, error) {
		close(entered)
		<-c.Done()
		close(stopped)
		return nil, nil, c.Err()
	})
	h := httptest.NewServer(mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return srv }, nil))
	defer h.Close()
	var connections atomic.Int32
	factory := func() (mcp.Transport, error) {
		connections.Add(1)
		return &mcp.StreamableClientTransport{Endpoint: h.URL, DisableStandaloneSSE: true, MaxRetries: -1}, nil
	}
	key := Identity{Actor: "agent", Resource: "resource", Node: "local", Transport: "http", Revision: "1", Generation: "private-generation"}
	use := func(k Identity) error {
		return rt.WithTransport(ctx, k, factory, nil, func(c context.Context, s *mcp.ClientSession) error { _, e := s.ListTools(c, nil); return e })
	}
	for i := 0; i < 2; i++ {
		if e := use(key); e != nil {
			t.Fatal(e)
		}
	}
	if connections.Load() != 1 {
		t.Fatal("connection not reused")
	}
	v := rt.Snapshot()
	if len(v) != 1 || v[0].State != "idle" || v[0].ServerVersion != "2.4" || v[0].ServerName != "fixture" || v[0].Protocol != "2025-06-18" || v[0].LastOutcome != "ok" {
		t.Fatal(v)
	}
	other := key
	other.Actor = "other"
	if e := use(other); e != nil {
		t.Fatal(e)
	}
	next := key
	next.Revision = "2"
	if e := use(next); e != nil {
		t.Fatal(e)
	}
	if connections.Load() != 3 {
		t.Fatal("identity or revision crossed")
	}
	done := make(chan error, 2)
	go func() {
		done <- rt.WithTransport(ctx, key, factory, nil, func(c context.Context, s *mcp.ClientSession) error {
			_, e := s.CallTool(c, &mcp.CallToolParams{Name: "wait"})
			return e
		})
	}()
	select {
	case <-entered:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	var queuedCalled atomic.Bool
	go func() {
		done <- rt.WithTransport(ctx, key, factory, nil, func(context.Context, *mcp.ClientSession) error { queuedCalled.Store(true); return nil })
	}()
	deadline := time.Now().Add(time.Second)
	for {
		found := false
		for _, v := range rt.Snapshot() {
			if v.Actor == key.Actor && v.Revision == key.Revision && v.State == "active" && v.Queued == 1 {
				found = true
			}
		}
		if found {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("queued request not observed")
		}
		time.Sleep(5 * time.Millisecond)
	}
	rt.Invalidate("agent", "resource")
	for i := 0; i < 2; i++ {
		select {
		case e := <-done:
			if e == nil {
				t.Fatal("invalidated call succeeded")
			}
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
	}
	select {
	case <-stopped:
	case <-ctx.Done():
		t.Fatal("downstream cancellation not observed")
	}
	if queuedCalled.Load() {
		t.Fatal("queued revoked request executed")
	}
	v = rt.Snapshot()
	if len(v) != 1 || v[0].Actor != "other" {
		t.Fatal("unrelated lease affected", v)
	}
	if e := use(other); e != nil || connections.Load() != 3 {
		t.Fatal("unrelated connection was not preserved", e)
	}
	if e := rt.WithTransport(ctx, key, factory, func() error { return errors.New("denied") }, func(context.Context, *mcp.ClientSession) error { t.Fatal("unauthorized callback"); return nil }); e == nil || connections.Load() != 3 {
		t.Fatal("connected before authorization", e)
	}
}

func TestRuntimeExecutableGenerationIsolation(t *testing.T) {
	var rt Runtime
	defer rt.Close()
	srv := mcp.NewServer(nil, nil)
	h := httptest.NewServer(mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return srv }, nil))
	defer h.Close()
	var count int
	factory := func() (mcp.Transport, error) {
		count++
		return &mcp.StreamableClientTransport{Endpoint: h.URL, DisableStandaloneSSE: true, MaxRetries: -1}, nil
	}
	key := Identity{Actor: "admin", Resource: "cua-driver", Node: "local", Transport: "stdio", Revision: "builtin", Generation: "old"}
	for _, g := range []string{"old", "old", "new"} {
		key.Generation = g
		if e := rt.WithTransport(context.Background(), key, factory, nil, func(c context.Context, s *mcp.ClientSession) error { _, e := s.ListTools(c, nil); return e }); e != nil {
			t.Fatal(e)
		}
	}
	if count != 2 {
		t.Fatal("replacement reused prior lease", count)
	}
}
