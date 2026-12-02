package gateway

import (
	"context"
	"encoding/json"
	"fmt"
	"magterm/internal/relay"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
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

func TestNearbyFirstPairOwnerLease(t *testing.T) {
	if os.Getenv("MAGTERM_TEST_MDNS") != "1" {
		t.Skip("set MAGTERM_TEST_MDNS=1 for host multicast test")
	}
	srv := candidateFreeRelay(t)
	defer srv.Close()
	dir := t.TempDir()
	ctrl, e := engine.Open(t.TempDir())
	if e != nil {
		t.Fatal(e)
	}
	defer ctrl.Close()
	ep, e := engine.Open(dir)
	if e != nil {
		t.Fatal(e)
	}
	defer func() {
		if ep != nil {
			ep.Close()
		}
	}()
	if e = ctrl.SetRelayAddress(srv.URL); e != nil {
		t.Fatal(e)
	}
	for _, s := range []*engine.Store{ctrl, ep} {
		if e = s.SetNearbyEnabled(true); e != nil {
			t.Fatal(e)
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	m := NewNearbyPairing(ctx, ep)
	defer m.Close()
	raw, _, e := m.Open()
	if e != nil {
		t.Fatal(e)
	}
	code, e := decodePairCode(raw, time.Now())
	if e != nil {
		t.Fatal(e)
	}
	if code.Secret == "" {
		t.Fatal("empty code")
	}
	// Opening the window does not create any execution grant.
	if _, e = os.Stat(joinedStatePath(dir)); !os.IsNotExist(e) {
		t.Fatal("discovery created an owner binding")
	}
	found := false
	for attempt := 0; attempt < 3 && !found; attempt++ {
		for _, offer := range relay.DiscoverNearbyOffers(ctx) {
			if offer.Node == code.Node && offer.Pin == code.Pin {
				found = true
			}
		}
	}
	if !found {
		t.Fatal("pair offer not found on real multicast")
	}
	bad := code
	bad.Secret = strings.Repeat("00", 32)
	if _, e = (Server{Store: ctrl}).PairNearby(ctx, encodePairCode(bad), "wrong"); e == nil {
		t.Fatal("invalid secret authorized")
	}
	if _, e = os.Stat(joinedStatePath(dir)); !os.IsNotExist(e) {
		t.Fatal("wrong secret bound endpoint")
	}
	n, e := (Server{Store: ctrl}).PairNearby(ctx, raw, "paired")
	if e != nil {
		t.Fatal(e)
	}
	if n.SSHIdentity != code.Pin || n.SSHConfig != code.Node {
		t.Fatal("paired identity changed")
	}
	b, e := os.ReadFile(joinedStatePath(dir))
	if e != nil {
		t.Fatal(e)
	}
	var jb JoinBundle
	if e = json.Unmarshal(b, &jb); e != nil || !jb.NearbyPass {
		t.Fatal("missing local joined pass")
	}
	if !ep.CheckNearbyPass(jb.Ticket, time.Now()) {
		t.Fatal("missing owner pass")
	}
	if _, _, e = m.Open(); e == nil {
		t.Fatal("existing owner could be replaced")
	}
	done := make(chan struct{})
	go func() { defer close(done); RunJoinedRelayAgent(ctx, ep) }()
	defer func() { cancel(); <-done }()
	for {
		v := ctrl.ProbeOneNode(ctx, n)
		if v.Online && v.Path.Transport == "direct" {
			break
		}
		select {
		case <-ctx.Done():
			t.Fatalf("paired node did not go online: %+v", v)
		case <-time.After(30 * time.Millisecond):
		}
	}
	rep, e := Local(ctrl, engine.Admin)(ctx, "exec", json.RawMessage(fmt.Sprintf(`{"node":%q,"command":"printf owner-pair-ok"}`, n.Name)))
	if e != nil || rep.IsError || !strings.Contains(rep.Text, "owner-pair-ok") {
		t.Fatalf("actual execution failed: %+v %v", rep, e)
	}
	if bound, exp := m.Binding(); !bound || exp <= time.Now().Unix() {
		t.Fatal("missing binding status")
	}
	if e = m.Unbind(); e != nil {
		t.Fatal(e)
	}
	if ep.CheckNearbyPass(jb.Ticket, time.Now()) {
		t.Fatal("unbind retained lease")
	}
	if bound, _ := m.Binding(); bound {
		t.Fatal("unbind retained binding")
	}

	// New requests must be rejected before the watcher closes existing streams.
	rep, e = Local(ctrl, engine.Admin)(ctx, "exec", json.RawMessage(fmt.Sprintf(`{"node":%q,"command":"printf should-not-execute"}`, n.Name)))
	if e == nil && !rep.IsError {
		t.Fatalf("revoked owner could execute: %+v", rep)
	}
	t.Log("real discovery, wrong-secret rejection, stable identity, owner pairing, real command and revoked execution passed")
}

func TestNearbyScriptEndToEnd(t *testing.T) {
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
	if e = ctrl.SetRelayAddress(srv.URL); e != nil {
		t.Fatal(e)
	}
	if e = ctrl.SetNearbyEnabled(true); e != nil {
		t.Fatal(e)
	}
	for _, tc := range []struct{ name, key string }{{"py-mdns", "python_cmd"}, {"node-mdns", "node_cmd"}} {
		t.Run(tc.name, func(t *testing.T) {
			minted, e := (Server{Store: ctrl}).MintRelayJoin(engine.Admin, tc.name, tc.name, "", "")
			if e != nil {
				t.Fatal(e)
			}
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			proc := exec.CommandContext(ctx, "/bin/sh", "-c", minted[tc.key].(string))
			proc.Env = append(os.Environ(), "MAGTERM_NEARBY=1")
			proc.Stderr = os.Stderr
			if e = proc.Start(); e != nil {
				t.Fatal(e)
			}
			done := make(chan error, 1)
			go func() { done <- proc.Wait() }()
			defer func() {
				cancel()
				select {
				case <-done:
				case <-time.After(2 * time.Second):
					t.Error("script did not stop")
				}
			}()
			n, e := ctrl.Node(tc.name)
			if e != nil {
				t.Fatal(e)
			}
			for {
				v := ctrl.ProbeOneNode(ctx, n)
				if v.Online && v.Path.Transport == "direct" {
					t.Logf("%s authenticated mDNS path: %+v", tc.name, v.Path)
					break
				}
				select {
				case <-ctx.Done():
					t.Fatalf("no mDNS direct path: %+v", v)
				case <-time.After(50 * time.Millisecond):
				}
			}
			rep, e := Local(ctrl, engine.Admin)(ctx, "exec", json.RawMessage(fmt.Sprintf(`{"node":%q,"command":"printf mdns-script-ok"}`, n.Name)))
			if e != nil || rep.IsError || !strings.Contains(rep.Text, "mdns-script-ok") {
				t.Fatalf("real execution: %+v %v", rep, e)
			}
			if got := ctrl.Paths.Path(n.URL, n.SSHConfig, n.SSHIdentity); got.Transport != "direct" {
				t.Fatalf("command not direct: %+v", got)
			}
			if e = ctrl.DeleteNode(engine.Admin, n.Name); e != nil {
				t.Fatal(e)
			}
			select {
			case e = <-done:
				if e != nil {
					t.Fatal(e)
				}
				done <- nil
			case <-time.After(3 * time.Second):
				t.Fatal("revoke did not stop script")
			}
		})
	}
}

func TestNearbyOfflineColdStart(t *testing.T) {
	if os.Getenv("MAGTERM_TEST_MDNS") != "1" {
		t.Skip("explicit multicast acceptance")
	}
	for _, mode := range []string{"no-relay", "unreachable-relay"} {
		t.Run(mode, func(t *testing.T) {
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
			if mode == "unreachable-relay" {
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { http.Error(w, "unavailable", 503) }))
				addr := srv.URL
				srv.Close()
				if e = ctrl.SetRelayAddress(addr); e != nil {
					t.Fatal(e)
				}
			}
			for _, s := range []*engine.Store{ctrl, ep} {
				if e = s.SetNearbyEnabled(true); e != nil {
					t.Fatal(e)
				}
			}
			ctx, cancel := context.WithTimeout(context.Background(), 12*time.Second)
			defer cancel()
			m := NewNearbyPairing(ctx, ep)
			defer m.Close()
			code, _, e := m.Open()
			if e != nil {
				t.Fatal(e)
			}
			n, e := (Server{Store: ctrl}).PairNearby(ctx, code, "offline")
			if e != nil {
				t.Fatal(e)
			}
			raw, e := os.ReadFile(joinedStatePath(ep.Dir))
			if e != nil {
				t.Fatal(e)
			}
			var jb JoinBundle
			if e = json.Unmarshal(raw, &jb); e != nil {
				t.Fatal(e)
			}
			if mode == "no-relay" && n.URL != "" {
				t.Fatal("unexpected relay")
			}
			done := make(chan struct{})
			go func() { defer close(done); RunJoinedRelayAgent(ctx, ep) }()
			defer func() { cancel(); <-done }()
			for {
				v := ctrl.ProbeOneNode(ctx, n)
				if v.Online && v.Path.Transport == "direct" {
					break
				}
				select {
				case <-ctx.Done():
					t.Fatalf("offline cold start failed: %+v", v)
				case <-time.After(25 * time.Millisecond):
				}
			}
			rep, e := Local(ctrl, engine.Admin)(ctx, "exec", json.RawMessage(fmt.Sprintf(`{"node":%q,"command":"printf offline-lan-ok"}`, n.Name)))
			if e != nil || rep.IsError || !strings.Contains(rep.Text, "offline-lan-ok") {
				t.Fatalf("offline execution: %+v %v", rep, e)
			}
			if e = ctrl.DeleteNode(engine.Admin, n.Name); e != nil {
				t.Fatal(e)
			}
			if ep.CheckNearbyPass(jb.Ticket, time.Now()) {
				t.Fatal("offline revoke retained authorization")
			}
			t.Log("real cold start, direct execution and owner revoke without usable relay")
		})
	}
}
