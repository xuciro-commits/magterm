package gateway

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"magterm/internal/engine"
)

func TestHTTPCallClockRealGateway(t *testing.T) {
	st, _ := openCollabTestEnv(t)
	token, e := st.AdminToken()
	if e != nil {
		t.Fatal(e)
	}
	srv := httptest.NewServer(Server{Store: st, AdminToken: token}.Handler())
	defer srv.Close()
	ctx, c := WithHTTPCallClock(context.Background())
	r, e := NewRemote(srv.URL, token).Dispatch(ctx, "exec", json.RawMessage(`{"workspace":"main","command":"printf TIMING_OK"}`))
	if e != nil || r.IsError {
		t.Fatal(r, e)
	}
	v := c.Snapshot()
	if v.ConnUs < 0 || v.WriteUs < 0 || v.FirstByteUs < 0 || v.HeadersUs < v.FirstByteUs || v.BodyUs < v.HeadersUs || v.GatewayUs < 0 || v.GatewayUs > v.BodyUs {
		t.Fatal(v)
	}
}
func TestHTTPCallClockMissingHeaderAndFailure(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write([]byte(`{"text":"legacy"}`)) }))
	r := NewRemote(srv.URL, "fixture")
	ctx, c := WithHTTPCallClock(context.Background())
	if _, e := r.Dispatch(ctx, "exec", json.RawMessage(`{}`)); e != nil {
		t.Fatal(e)
	}
	if v := c.Snapshot(); v.GatewayUs != -1 || v.BodyUs < 0 {
		t.Fatal(v)
	}
	srv.Close()
	ctx, c = WithHTTPCallClock(context.Background())
	if _, e := r.Dispatch(ctx, "exec", json.RawMessage(`{}`)); e == nil || engine.ErrorEffect(e) != engine.EffectNone {
		t.Fatal(e)
	}
	if v := c.Snapshot(); v.ConnUs != -1 || v.FirstByteUs != -1 || v.BodyUs != -1 || v.GatewayUs != -1 {
		t.Fatal(v)
	}
}
