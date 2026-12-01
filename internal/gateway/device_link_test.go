package gateway

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"magterm/internal/engine"
)

func TestDeviceInvitationAndOutboundLink(t *testing.T) {
	hub, e := engine.Open(t.TempDir())
	if e != nil {
		t.Fatal(e)
	}
	defer hub.Close()
	remote, e := engine.Open(t.TempDir())
	if e != nil {
		t.Fatal(e)
	}
	defer remote.Close()
	tok, e := hub.AdminToken()
	if e != nil {
		t.Fatal(e)
	}
	rtok, e := remote.AdminToken()
	if e != nil {
		t.Fatal(e)
	}
	hs := httptest.NewServer(NewScopedMCPHandler(hub, "http://127.0.0.1"))
	defer hs.Close()
	rs := httptest.NewServer(Server{Store: remote, AdminToken: rtok}.Handler())
	defer rs.Close()
	invite, e := hub.CreateDeviceInvite(engine.Admin, "invite-target", "测试终端", "terminal")
	if e != nil {
		t.Fatal(e)
	}
	if _, e = hub.ClaimDevice(invite.Name, invite.Code, strings.Repeat("a", 64), "gateway"); e != engine.ErrDenied {
		t.Fatal("wrong role", e)
	}
	if _, e = hub.CreateDeviceInvite(engine.Principal{Name: "untrusted"}, "bad", "", "terminal"); e != engine.ErrDenied {
		t.Fatal(e)
	}
	revoked, e := hub.CreateDeviceInvite(engine.Admin, "revoked", "", "terminal")
	if e != nil {
		t.Fatal(e)
	}
	if e = hub.RevokeDeviceInvite(engine.Admin, revoked.Name); e != nil {
		t.Fatal(e)
	}
	if _, e = hub.ClaimDevice(revoked.Name, revoked.Code, strings.Repeat("a", 64), "terminal"); e != engine.ErrDenied {
		t.Fatal("revoked", e)
	}
	expired, e := hub.CreateDeviceInvite(engine.Admin, "expired", "", "terminal")
	if e != nil {
		t.Fatal(e)
	}
	if _, e = hub.DB.Exec("UPDATE device_invites SET expires=0 WHERE name=?", expired.Name); e != nil {
		t.Fatal(e)
	}
	if _, e = hub.ClaimDevice(expired.Name, expired.Code, strings.Repeat("a", 64), "terminal"); e != engine.ErrDenied {
		t.Fatal("expired", e)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 25*time.Second)
	defer cancel()
	if e = EnrollDeviceLink(ctx, remote.Dir, hs.URL, invite.Name, invite.Role, invite.Code); e != nil {
		t.Fatal(e)
	}
	if _, e = hub.ClaimDevice(invite.Name, invite.Code, strings.Repeat("b", 64), "terminal"); e != engine.ErrDenied {
		t.Fatal("replay", e)
	}
	n, e := hub.Node(invite.Name)
	if e != nil || !n.IsCallback() || n.IsGateway() {
		t.Fatal(n, e)
	}
	start := func() (context.CancelFunc, <-chan struct{}) {
		cctx, cc := context.WithCancel(ctx)
		done := make(chan struct{})
		go func() { defer close(done); RunDeviceLinks(cctx, remote, rs.URL, rtok) }()
		return cc, done
	}
	stop, done := start()
	defer func() { stop(); <-done }()
	ready := func() {
		t.Helper()
		deadline := time.Now().Add(8 * time.Second)
		for time.Now().Before(deadline) {
			v := hub.ProbeOneNode(ctx, n)
			if v.Online {
				return
			}
			time.Sleep(50 * time.Millisecond)
		}
		t.Fatal("device not online")
	}
	ready()
	// Only an explicitly authorized caller can route execution.
	if _, e = hub.AddWorkspace(engine.Admin, engine.Workspace{Name: "ws", Root: t.TempDir(), Shell: true}); e != nil {
		t.Fatal(e)
	}
	dispatch := LocalWithBase(hub, engine.Admin, "http://127.0.0.1")
	execArgs := json.RawMessage(`{"node":"invite-target","argv":["printf","OUTBOUND_OK"]}`)
	r, e := dispatch(ctx, "exec", execArgs)
	if e != nil || r.IsError || !strings.Contains(r.Text, "OUTBOUND_OK") {
		t.Fatal(r, e)
	}
	p := engine.Principal{Name: "untrusted", Workspace: "ws", Grants: engine.DefaultClientGrants()}
	if _, e = LocalWithBase(hub, p, "")(ctx, "exec", execArgs); e != engine.ErrDenied {
		t.Fatal(e)
	}
	client := hub.NodeHTTPClient(n, 2*time.Second)
	res, e := client.Get("http://callback.invalid/api/v1/nodes")
	if e != nil {
		t.Fatal(e)
	}
	res.Body.Close()
	if res.StatusCode != 403 {
		t.Fatal("terminal exposed gateway directory", res.StatusCode)
	}
	req, _ := http.NewRequest("POST", hs.URL+deviceLinkPrefix+invite.Name+"/pull", nil)
	req.Header.Set("Authorization", "Bearer "+tok)
	res, e = http.DefaultClient.Do(req)
	if e != nil {
		t.Fatal(e)
	}
	res.Body.Close()
	if res.StatusCode != 403 {
		t.Fatal("admin used as device credential", res.StatusCode)
	}
	// The device can leave and later rejoin using its durable device credential.
	stop()
	<-done
	stop, done = start()
	ready()
	r, e = dispatch(ctx, "exec", execArgs)
	if e != nil || r.IsError || !strings.Contains(r.Text, "OUTBOUND_OK") {
		t.Fatal(r, e)
	}
	if e = hub.DeleteNode(engine.Admin, n.Name); e != nil {
		t.Fatal(e)
	}
	if _, e = client.Get("http://callback.invalid/api/v1/runtime"); e == nil {
		t.Fatal("revoked device still routes")
	}
}

func TestDeviceLinkAllowedPaths(t *testing.T) {
	for _, x := range []struct {
		role, method, path, body string
		allow                    bool
	}{
		{"terminal", "POST", "/api/v1/tools/exec", `{"argv":["printf"]}`, true},
		{"terminal", "GET", "/api/v1/nodes/telemetry?node=local", "", true},
		{"terminal", "GET", "/api/v1/nodes", "", false},
		{"terminal", "POST", "/api/v1/tools/exec", `{"node":"elsewhere","command":"pwd"}`, false},
		{"terminal", "GET", "/api/v1/jobs?node=elsewhere", "", false},
		{"gateway", "GET", "/api/v1/nodes", "", true},
		{"gateway", "POST", "/api/v1/nodes", `{"name":"a","mode":"ssh"}`, true},
		{"gateway", "GET", "/api/v1/clients", "", false},
		{"gateway", "GET", "/api/v1/../v1/clients", "", false},
		{"gateway", "POST", "/api/v1/nodes/a/sudo", "{}", false},
		{"gateway", "GET", "//127.0.0.1/api/v1/runtime", "", false},
	} {
		got := allowedLinkRequest(x.role, engine.CallbackRequest{Method: x.method, Path: x.path, Body: []byte(x.body)})
		if got != x.allow {
			t.Errorf("%+v got %v", x, got)
		}
	}
}
