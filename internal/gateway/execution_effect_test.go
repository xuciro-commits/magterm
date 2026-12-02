package gateway

import (
	"context"
	"errors"
	"magterm/internal/engine"
	"magterm/internal/mcp"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

func TestRemoteEffectBoundary(t *testing.T) {
	r := NewRemote("http://unused.invalid", "")
	r.HTTP.Transport = &http.Transport{DialContext: func(context.Context, string, string) (net.Conn, error) { return nil, errors.New("offline") }}
	_, e := r.Dispatch(context.Background(), "exec", []byte("{}"))
	if engine.ErrorEffect(e) != engine.EffectNone {
		t.Fatalf("preconnect effect=%s err=%v", engine.ErrorEffect(e), e)
	}
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		c, _, e := w.(http.Hijacker).Hijack()
		if e == nil {
			c.Close()
		}
	}))
	defer srv.Close()
	r = NewRemote(srv.URL, "")
	_, e = r.Dispatch(context.Background(), "exec", []byte("{}"))
	if engine.ErrorEffect(e) != engine.EffectUnknown || calls.Load() != 1 {
		t.Fatalf("after dispatch effect=%s calls=%d err=%v", engine.ErrorEffect(e), calls.Load(), e)
	}
	srv2 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fail(w, engine.WithEffect(errors.New("not started"), engine.EffectNone))
	}))
	defer srv2.Close()
	r = NewRemote(srv2.URL, "")
	_, e = r.Dispatch(context.Background(), "exec", []byte("{}"))
	if engine.ErrorEffect(e) != engine.EffectNone {
		t.Fatalf("downstream effect lost: %v", e)
	}
	res := (ToolReply{Text: "failed", Effect: engine.EffectUnknown, IsError: true}).MCPResult()
	if !res.IsError || !strings.Contains(res.Content[0].(*mcp.TextContent).Text, "effect=unknown") {
		t.Fatal("missing MCP effect")
	}
}
