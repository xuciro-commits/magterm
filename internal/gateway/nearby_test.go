package gateway

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"magterm/internal/engine"
)

func TestNearbySettingOwnerAndPersistence(t *testing.T) {
	dir := t.TempDir()
	st, e := engine.Open(dir)
	if e != nil {
		t.Fatal(e)
	}
	token, e := st.AdminToken()
	if e != nil {
		t.Fatal(e)
	}
	if st.NearbyEnabled() {
		t.Fatal("discovery enabled by default")
	}
	handler := Server{Store: st, AdminToken: token}.Handler()
	request := func(tok string, enabled bool) int {
		raw, _ := json.Marshal(map[string]bool{"enabled": enabled})
		req := httptest.NewRequest(http.MethodPut, "http://localhost/api/v1/nearby", strings.NewReader(string(raw)))
		req.Header.Set("Authorization", "Bearer "+tok)
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, req)
		return w.Code
	}
	if got := request("invalid", true); got != 401 || st.NearbyEnabled() {
		t.Fatalf("unauthorized toggle status=%d", got)
	}
	if got := request(token, true); got != 200 || !st.NearbyEnabled() {
		t.Fatalf("owner toggle status=%d", got)
	}
	st.Close()
	st, e = engine.Open(dir)
	if e != nil {
		t.Fatal(e)
	}
	defer st.Close()
	if !st.NearbyEnabled() {
		t.Fatal("setting not persisted")
	}
	if e = st.SetNearbyEnabled(false); e != nil || st.NearbyEnabled() {
		t.Fatalf("disable: %v", e)
	}
}

func TestNearbyPairedEndToEnd(t *testing.T) {
	if os.Getenv("MAGTERM_TEST_MDNS") != "1" {
		t.Skip("set MAGTERM_TEST_MDNS=1 for host multicast test")
	}
	srv := candidateFreeRelay(t)
	defer srv.Close()
	ctrl, e := engine.Open(t.TempDir())
	if e != nil {
		t.Fatal(e)
	}
	defer ctrl.Close()
	ep, e := engine.Open(t.TempDir())
	if e != nil {
		t.Fatal(e)
	}
	defer ep.Close()
	if e = ep.SetNearbyEnabled(true); e != nil {
		t.Fatal(e)
	}
	minted, e := (Server{Store: ctrl}).MintRelayJoin(engine.Admin, "nearby-box", "nearby-box", srv.URL, "")
	if e != nil {
		t.Fatal(e)
	}
	jb, _, _, e := DecodeJoinBundle(minted["bundle"].(string))
	if e != nil {
		t.Fatal(e)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 12*time.Second)
	done := make(chan struct{})
	go func() { defer close(done); _ = ServeRelayBundle(ctx, ep, jb, nil) }()
	defer func() { cancel(); <-done }()
	n, e := ctrl.Node("nearby-box")
	if e != nil {
		t.Fatal(e)
	}
	for {
		v := ctrl.ProbeOneNode(ctx, n)
		if v.Online {
			if v.Path.Transport != "relay" {
				t.Fatalf("disabled discovery path=%+v", v.Path)
			}
			break
		}
		select {
		case <-ctx.Done():
			t.Fatal("relay not online")
		case <-time.After(25 * time.Millisecond):
		}
	}
	if e = ctrl.SetNearbyEnabled(true); e != nil {
		t.Fatal(e)
	}
	for {
		v := ctrl.ProbeOneNode(ctx, n)
		if v.Online && v.Path.Transport == "direct" {
			t.Logf("mDNS authenticated path with no relay candidates: %+v", v.Path)
			break
		}
		select {
		case <-ctx.Done():
			t.Fatalf("never found paired endpoint: %+v", v)
		case <-time.After(50 * time.Millisecond):
		}
	}
	rep, e := Local(ctrl, engine.Admin)(ctx, "exec", json.RawMessage(`{"node":"nearby-box","command":"printf nearby-execution-ok"}`))
	if e != nil || rep.IsError || !strings.Contains(rep.Text, "nearby-execution-ok") {
		t.Fatalf("real execution failed: %+v %v", rep, e)
	}
	if path := ctrl.Paths.Path(n.URL, n.SSHConfig, n.SSHIdentity); path.Transport != "direct" {
		t.Fatalf("execution path=%+v", path)
	}
	if e = ctrl.SetNearbyEnabled(false); e != nil {
		t.Fatal(e)
	}
	if v := ctrl.ProbeOneNode(ctx, n); !v.Online || v.Path.Transport != "relay" {
		t.Fatalf("disabled discovery did not fall back: %+v", v)
	}
}
