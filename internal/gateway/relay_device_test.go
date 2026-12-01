package gateway

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"magterm/internal/engine"
	"magterm/internal/relay"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestRelayDeviceEndToEnd(t *testing.T) {
	for _, https := range []bool{false, true} {
		name := "loopback-http"
		if https {
			name = "managed-https"
		}
		t.Run(name, func(t *testing.T) { testRelayDeviceEndToEnd(t, https) })
	}
}
func testRelayDeviceEndToEnd(t *testing.T, https bool) {
	hub, e := engine.Open(t.TempDir())
	if e != nil {
		t.Fatal(e)
	}
	defer hub.Close()
	target, e := engine.Open(t.TempDir())
	if e != nil {
		t.Fatal(e)
	}
	defer target.Close()
	tok, e := target.AdminToken()
	if e != nil {
		t.Fatal(e)
	}
	rs := httptest.NewServer(Server{Store: target, AdminToken: tok}.Handler())
	defer rs.Close()
	relayHub := relay.NewHub()
	proxy := httptest.NewUnstartedServer(relayHub.HTTPHandler(engine.Version))
	pin := ""
	if https {
		managed, e := relay.OpenManagedTLS(filepath.Join(t.TempDir(), "identity"))
		if e != nil {
			t.Fatal(e)
		}
		proxy.Listener = tls.NewListener(proxy.Listener, managed.Config())
		proxy.Start()
		proxy.URL = strings.Replace(proxy.URL, "http:", "https:", 1)
		pin = "#" + managed.Pin()
	} else {
		proxy.Start()
	}
	defer proxy.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 25*time.Second)
	defer cancel()
	s := Server{Store: hub}
	inv, bundle, e := s.makeRelayInvite(ctx, engine.Admin, "relay-test", "加密终端", "terminal", proxy.URL+pin)
	if e != nil {
		t.Fatal(e)
	}
	before, e := hub.RelayDevice(inv.Name)
	if e != nil {
		t.Fatal(e)
	}
	if _, e = hub.ClaimDevice(inv.Name, inv.Code, strings.Repeat("a", 64), inv.Role); e != engine.ErrDenied {
		t.Fatal("plaintext claim bypass", e)
	}
	if e = EnrollDeviceLink(ctx, target.Dir, bundle, inv.Name, inv.Role, inv.Code); e != nil {
		t.Fatal(e)
	}
	controllerDone := make(chan struct{})
	go func() { defer close(controllerDone); RunRelayEnrollment(ctx, hub) }()
	start := func() (context.CancelFunc, <-chan struct{}) {
		c, stop := context.WithCancel(ctx)
		done := make(chan struct{})
		go func() { defer close(done); RunDeviceLinks(c, target, rs.URL, tok) }()
		return stop, done
	}
	stop, done := start()
	defer func() { stop(); <-done; cancel(); <-controllerDone }()
	wait := func() {
		t.Helper()
		for i := 0; i < 60; i++ {
			if n, e := hub.Node(inv.Name); e == nil && hub.ProbeOneNode(ctx, n).Online {
				return
			}
			if ctx.Err() != nil {
				break
			}
			time.Sleep(150 * time.Millisecond)
		}
		t.Fatal("relay did not register/connect")
	}
	wait()
	after, e := hub.RelayDevice(inv.Name)
	if e != nil || after.Binding == "" || before.EndpointPin == after.EndpointPin {
		t.Fatal("device-generated key did not replace bootstrap", e)
	}
	d := LocalWithBase(hub, engine.Admin, "http://127.0.0.1")
	exec := func() {
		t.Helper()
		v, e := d(ctx, "exec", json.RawMessage(`{"node":"relay-test","argv":["printf","RELAY_EXEC_OK"]}`))
		if e != nil || !strings.Contains(v.Text, "RELAY_EXEC_OK") {
			t.Fatal("relay exec failed", v.Text, e)
		}
	}
	exec()
	stop()
	<-done
	stop, done = start()
	wait()
	exec()
	if e = hub.DeleteNode(engine.Admin, inv.Name); e != nil {
		t.Fatal(e)
	}
	if _, e = hub.RelayDevice(inv.Name); e != engine.ErrNotFound {
		t.Fatal("relay key not revoked", e)
	}
	if _, e = hub.Node(inv.Name); e != engine.ErrNotFound {
		t.Fatal("device not revoked", e)
	}
}

// Exercise the real owner gateway invitation endpoint and the same topology
// projection used by the UI and MCP, through independent outbound links.
func TestRelayChildTopology(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 35*time.Second)
	defer cancel()
	open := func() *engine.Store {
		s, e := engine.Open(t.TempDir())
		if e != nil {
			t.Fatal(e)
		}
		t.Cleanup(func() { s.Close() })
		return s
	}
	root, edge, leaf := open(), open(), open()
	serve := func(s *engine.Store) *httptest.Server {
		tok, e := s.AdminToken()
		if e != nil {
			t.Fatal(e)
		}
		h := httptest.NewServer(Server{Store: s, AdminToken: tok}.Handler())
		t.Cleanup(h.Close)
		return h
	}
	rootHTTP, edgeHTTP, leafHTTP := serve(root), serve(edge), serve(leaf)
	managed, e := relay.OpenManagedTLS(filepath.Join(t.TempDir(), "identity"))
	if e != nil {
		t.Fatal(e)
	}
	proxy := httptest.NewUnstartedServer(relay.NewHub().HTTPHandler(engine.Version))
	proxy.Listener = tls.NewListener(proxy.Listener, managed.Config())
	proxy.Start()
	proxy.URL = strings.Replace(proxy.URL, "http:", "https:", 1) + "#" + managed.Pin()
	defer proxy.Close()
	if e := os.WriteFile(filepath.Join(root.Dir, "device-relay"), []byte(proxy.URL), 0600); e != nil {
		t.Fatal(e)
	}
	start := func(f func(context.Context)) func() {
		c, stop := context.WithCancel(ctx)
		done := make(chan struct{})
		go func() { defer close(done); f(c) }()
		return func() { stop(); <-done }
	}
	stopRoot := start(func(c context.Context) { RunRelayEnrollment(c, root) })
	defer stopRoot()
	stopEdgeEnroll := start(func(c context.Context) { RunRelayEnrollment(c, edge) })
	defer stopEdgeEnroll()
	link := func(s *engine.Store, h *httptest.Server) func() {
		tok, e := s.AdminToken()
		if e != nil {
			t.Fatal(e)
		}
		return start(func(c context.Context) { RunDeviceLinks(c, s, h.URL, tok) })
	}
	inv, bundle, e := (Server{Store: root}).makeRelayInvite(ctx, engine.Admin, "factory", "工厂", "gateway", proxy.URL)
	if e != nil {
		t.Fatal(e)
	}
	if e = EnrollDeviceLink(ctx, edge.Dir, bundle, inv.Name, inv.Role, inv.Code); e != nil {
		t.Fatal(e)
	}
	stopEdge := link(edge, edgeHTTP)
	defer stopEdge()
	wait := func(s *engine.Store, id string) {
		t.Helper()
		for ctx.Err() == nil {
			if n, e := s.Node(id); e == nil && s.ProbeOneNode(ctx, n).Online {
				return
			}
			time.Sleep(100 * time.Millisecond)
		}
		t.Fatal("not online", id)
	}
	wait(root, "factory")
	tok, _ := root.AdminToken()
	req, _ := http.NewRequestWithContext(ctx, "POST", rootHTTP.URL+"/api/v1/nodes/factory/invites", strings.NewReader(`{"name":"leaf","label":"产线","role":"terminal","transport":"relay"}`))
	req.Header.Set("Authorization", "Bearer "+tok)
	req.Header.Set("Content-Type", "application/json")
	resp, e := http.DefaultClient.Do(req)
	if e != nil {
		t.Fatal(e)
	}
	var invite struct {
		engine.DeviceInvite
		Invitation string `json:"invitation"`
	}
	e = json.NewDecoder(resp.Body).Decode(&invite)
	resp.Body.Close()
	if e != nil || resp.StatusCode != 200 {
		t.Fatal("invite", resp.StatusCode, e)
	}
	v, e := DecodeInvitation(invite.Invitation, time.Now())
	if e != nil || !strings.HasPrefix(v.Hub, relayBundlePrefix) || v.Name != invite.Name || v.Code != invite.Code {
		t.Fatal("delegated unified invitation missing", e)
	}
	if e = EnrollDeviceLink(ctx, leaf.Dir, v.Hub, v.Name, v.Role, v.Code); e != nil {
		t.Fatal(e)
	}
	stopLeaf := link(leaf, leafHTTP)
	defer stopLeaf()
	wait(edge, "leaf")
	if _, e = root.AddWorkspace(engine.Admin, engine.Workspace{Name: "ws", Root: t.TempDir(), Shell: true}); e != nil {
		t.Fatal(e)
	}
	grants := engine.DefaultClientGrants()
	grants.AllowedNodes = []string{"factory/leaf"}
	RefreshTopology(ctx, root, rootHTTP.URL)
	if _, e = (Server{Store: root}).topology(ctx, engine.Admin); e != nil {
		t.Fatal(e)
	}
	token, e := root.NewClientWithGrants(engine.Admin, "child-only", "ws", grants)
	if e != nil {
		t.Fatal(e)
	}
	p, e := root.Auth(token, "")
	if e != nil {
		t.Fatal(e)
	}
	topology, e := (Server{Store: root}).topology(ctx, p)
	if e != nil || len(topology.Routed) != 1 || topology.Routed[0].Name != "factory/leaf" || !topology.Routed[0].Online {
		t.Fatal("child topology", topology, e)
	}
	dispatch := LocalWithBase(root, p, rootHTTP.URL)
	result, e := dispatch(ctx, "exec", json.RawMessage(`{"node":"factory/leaf","argv":["printf","RELAY_CHILD_OK"]}`))
	if e != nil || result.IsError || !strings.Contains(result.Text, "RELAY_CHILD_OK") {
		t.Fatal("child execution", result, e)
	}
	if _, e = dispatch(ctx, "exec", json.RawMessage(`{"node":"factory","argv":["pwd"]}`)); e != engine.ErrDenied {
		t.Fatal("parent grant bypass", e)
	}
	topology, e = (Server{Store: root}).topology(ctx, engine.Admin)
	if e != nil || topology.RelayByNode["factory"] != proxy.URL {
		t.Fatal("relay grouping", e)
	}
	stopEdge()
	time.Sleep(200 * time.Millisecond)
	RefreshTopology(ctx, root, rootHTTP.URL)
	topology, e = (Server{Store: root}).topology(ctx, p)
	if e != nil || len(topology.Routed) != 1 || topology.Routed[0].Online {
		t.Fatal("offline child cache", topology, e)
	}
}

func TestRelayOfflineRevocationSurvivesRestart(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 35*time.Second)
	defer cancel()
	root := t.TempDir()
	hub, e := engine.Open(root)
	if e != nil {
		t.Fatal(e)
	}
	defer func() { hub.Close() }()
	target, e := engine.Open(t.TempDir())
	if e != nil {
		t.Fatal(e)
	}
	defer target.Close()
	admin, e := target.AdminToken()
	if e != nil {
		t.Fatal(e)
	}
	app := httptest.NewServer(Server{Store: target, AdminToken: admin}.Handler())
	defer app.Close()
	rh := relay.NewHub()
	proxy := httptest.NewServer(rh.HTTPHandler(engine.Version))
	defer proxy.Close()
	inv, bundle, e := (Server{Store: hub}).makeRelayInvite(ctx, engine.Admin, "offline-test", "test", "terminal", proxy.URL)
	if e != nil {
		t.Fatal(e)
	}
	if e = EnrollDeviceLink(ctx, target.Dir, bundle, inv.Name, inv.Role, inv.Code); e != nil {
		t.Fatal(e)
	}
	c, stopEnroll := context.WithCancel(ctx)
	edone := make(chan struct{})
	go func() { defer close(edone); RunRelayEnrollment(c, hub) }()
	defer stopEnroll()
	startTarget := func() (context.CancelFunc, chan struct{}) {
		c, stop := context.WithCancel(ctx)
		done := make(chan struct{})
		go func() { defer close(done); RunDeviceLinks(c, target, app.URL, admin) }()
		return stop, done
	}
	stop, done := startTarget()
	defer func() { stop(); <-done }()
	wait := func(label string, p func() bool) {
		t.Helper()
		for ctx.Err() == nil {
			if p() {
				return
			}
			time.Sleep(100 * time.Millisecond)
		}
		t.Fatal(label)
	}
	wait("device never online", func() bool { n, e := hub.Node(inv.Name); return e == nil && hub.ProbeOneNode(ctx, n).Online })
	old, e := hub.RelayDevice(inv.Name)
	if e != nil {
		t.Fatal(e)
	}
	file, _ := linkPath(target.Dir, inv.Name)
	link, e := readDeviceLink(file)
	if e != nil {
		t.Fatal(e)
	}
	stop()
	<-done
	wait("device never offline", func() bool { return rh.TotalOnlineAgents() == 0 })
	if e = hub.DeleteNode(engine.Admin, inv.Name); e != nil {
		t.Fatal(e)
	}
	if p, e := hub.DueRelayRevocations(time.Now()); e != nil || len(p) != 1 || p[0].Device.EndpointID != old.EndpointID {
		t.Fatal("durable revoke missing", e, len(p))
	}
	stopEnroll()
	<-edone
	if e = hub.Close(); e != nil {
		t.Fatal(e)
	}
	hub, e = engine.Open(root)
	if e != nil {
		t.Fatal(e)
	}
	if p, e := hub.DueRelayRevocations(time.Now()); e != nil || len(p) != 1 {
		t.Fatal("revoke lost on restart", e, len(p))
	}
	c, stopRevoke := context.WithCancel(ctx)
	rdone := make(chan struct{})
	go func() { defer close(rdone); RunRelayRevocations(c, hub) }()
	defer func() { stopRevoke(); <-rdone }()
	stop, done = startTarget()
	wait("no authenticated revoke acknowledgment", func() bool {
		p, e := hub.DueRelayRevocations(time.Now().Add(time.Hour))
		return e == nil && len(p) == 0 && linkRevoked(target.Dir, link) && rh.TotalOnlineAgents() == 0
	})
	stop()
	<-done
	stop, done = startTarget()
	time.Sleep(2200 * time.Millisecond)
	if rh.TotalOnlineAgents() != 0 {
		t.Fatal("revoked endpoint reconnected after restart")
	}
	if _, e = hub.Node(inv.Name); e != engine.ErrNotFound {
		t.Fatal("revoked node resurrected", e)
	}
	if _, e = old.Exchange(ctx, engine.CallbackRequest{ID: "old", Method: "GET", Path: "/api/v1/runtime"}); e == nil {
		t.Fatal("revoked identity still accessible")
	}
	// The same display name, with a different credential, is not revoked.
	newLink := link
	newLink.Secret = strings.Repeat("c", 64)
	if linkRevoked(target.Dir, newLink) {
		t.Fatal("revocation leaked across identity")
	}
}
