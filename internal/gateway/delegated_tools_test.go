package gateway

import (
	"context"
	"encoding/json"
	"magterm/internal/engine"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"
)

func TestDelegatedCallerIsolationAndDeviceReplacement(t *testing.T) {
	ctx := context.Background()
	root, e := engine.Open(t.TempDir())
	if e != nil {
		t.Fatal(e)
	}
	defer root.Close()
	target, e := engine.Open(t.TempDir())
	if e != nil {
		t.Fatal(e)
	}
	defer target.Close()
	if _, e = target.AddWorkspace(engine.Admin, engine.Workspace{Name: "remote", Root: t.TempDir(), Shell: true}); e != nil {
		t.Fatal(e)
	}
	if _, e = root.AddWorkspace(engine.Admin, engine.Workspace{Name: "ws", Root: t.TempDir(), Shell: true}); e != nil {
		t.Fatal(e)
	}
	tok, _ := target.AdminToken()
	server := httptest.NewServer(Server{Store: target, AdminToken: tok}.Handler())
	defer server.Close()
	v := engine.NodeCreate{Name: "edge", Mode: "direct", URL: server.URL, Token: tok}
	n, e := root.AddNode(engine.Admin, v)
	if e != nil {
		t.Fatal(e)
	}
	add := func(name string) engine.Principal {
		token, e := root.NewClientWithGrants(engine.Admin, name, "ws", engine.ClientGrants{AllowedNodes: []string{"edge"}})
		if e != nil {
			t.Fatal(e)
		}
		p, e := root.Auth(token, "")
		if e != nil {
			t.Fatal(e)
		}
		return p
	}
	a, b := add("agent-a"), add("agent-b")
	call := Local(root, a)
	other := Local(root, b)
	r, e := call(ctx, "exec", json.RawMessage(`{"node":"edge","argv":["printf","private-a"],"request_id":"same"}`))
	if e != nil || r.IsError || !strings.Contains(r.Text, "private-a") {
		t.Fatal(r, e)
	}
	id := regexp.MustCompile(`job=([0-9a-f]{32})`).FindStringSubmatch(r.Text)
	if len(id) != 2 {
		t.Fatal(r)
	}
	r, e = other(ctx, "exec", json.RawMessage(`{"node":"edge","argv":["printf","private-b"],"request_id":"same"}`))
	if e != nil || r.IsError || !strings.Contains(r.Text, "private-b") {
		t.Fatal(r, e)
	}
	args, _ := json.Marshal(map[string]any{"node": "edge", "id": id[1], "cursor": 0})
	if _, e = other(ctx, "io", args); e == nil {
		t.Fatal("cross caller access")
	}
	r, e = other(ctx, "jobs", json.RawMessage(`{"node":"edge","state":"all"}`))
	if e != nil || strings.Contains(r.Text, id[1]) {
		t.Fatal("cross caller listing", r, e)
	}
	if _, e = call(ctx, "exec", json.RawMessage(`{"node":"edge","pty":true,"command":"pwd"}`)); e != engine.ErrDenied {
		t.Fatal("PTY grant ignored", e)
	}
	v.Label = "renamed"
	updated, e := root.UpdateNode(engine.Admin, v.Name, v)
	if e != nil || updated.Identity != n.Identity {
		t.Fatal("label edit rotated identity", e)
	}
	if e = root.DeleteNode(engine.Admin, v.Name); e != nil {
		t.Fatal(e)
	}
	replacement, e := root.AddNode(engine.Admin, v)
	if e != nil || replacement.Identity == n.Identity {
		t.Fatal("reused identity", e)
	}
	if _, e = call(ctx, "exec", json.RawMessage(`{"node":"edge","argv":["pwd"]}`)); e != engine.ErrDenied {
		t.Fatal("stale authorization", e)
	}
	fresh, e := root.CurrentCapabilityPrincipal(a)
	if e != nil || fresh.AllowsNode("edge") || fresh.AllowsNode("local") {
		t.Fatal("empty grant escalated", fresh, e)
	}
}
