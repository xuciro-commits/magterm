package gateway

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"magterm/internal/engine"
)

// Use the same test with the real Go, Python and Node endpoints, including
// the second hop. Verify list/read/signal/close and key namespaces.
func assertExecutionOwnership(t *testing.T, ctx context.Context, s *engine.Store, route string) {
	t.Helper()
	ws := fmt.Sprintf("ownership-%d", time.Now().UnixNano())
	if _, e := s.AddWorkspace(engine.Admin, engine.Workspace{Name: ws, Root: t.TempDir()}); e != nil {
		t.Fatal(e)
	}
	clients := make([]engine.Principal, 2)
	for i := range clients {
		name := fmt.Sprintf("owner-test-%d-%d", i, time.Now().UnixNano())
		tok, e := s.NewClientWithGrants(engine.Admin, name, ws, engine.ClientGrants{AllowedNodes: []string{route}, AllowPTY: true})
		if e != nil {
			t.Fatal(e)
		}
		clients[i], e = s.Auth(tok, "")
		if e != nil {
			t.Fatal(e)
		}
	}
	call := func(p engine.Principal, tool string, args map[string]any) (ToolReply, error) {
		args["node"] = route
		raw, _ := json.Marshal(args)
		return Local(s, p)(ctx, tool, raw)
	}
	require := func(p engine.Principal, tool string, args map[string]any) ToolReply {
		t.Helper()
		r, e := call(p, tool, args)
		if e != nil || r.IsError {
			t.Fatalf("%s %s: %+v %v", p.Name, tool, r, e)
		}
		return r
	}
	idFrom := func(r ToolReply, prefix string) string {
		t.Helper()
		for _, v := range strings.Fields(strings.SplitN(r.Text, "\n", 2)[0]) {
			if strings.HasPrefix(v, prefix) {
				return strings.TrimPrefix(v, prefix)
			}
		}
		t.Fatalf("no %s in %s", prefix, r.Text)
		return ""
	}
	a, b := clients[0], clients[1]
	owner := require(engine.Admin, "exec", map[string]any{"workspace": "remote", "command": "printf owner-secret; sleep 2", "yield_ms": 100})
	ownID := idFrom(owner, "job=")
	ra := require(a, "exec", map[string]any{"workspace": "remote", "command": "printf actor-a; sleep 2", "request_id": "same-key", "yield_ms": 100})
	aid := idFrom(ra, "job=")
	rb := require(b, "exec", map[string]any{"workspace": "remote", "command": "printf actor-b; sleep 2", "request_id": "same-key", "yield_ms": 100})
	bid := idFrom(rb, "job=")
	if aid == bid || aid == ownID || bid == ownID {
		t.Fatal("actor key collision")
	}
	defer func() {
		for _, x := range []struct {
			p  engine.Principal
			id string
		}{{a, aid}, {b, bid}, {engine.Admin, ownID}} {
			_, _ = call(x.p, "io", map[string]any{"id": x.id, "signal": "SIGTERM", "wait_ms": 0})
		}
	}()
	listed := require(b, "jobs", map[string]any{})
	if strings.Contains(listed.Text, aid) || strings.Contains(listed.Text, ownID) || !strings.Contains(listed.Text, bid) {
		t.Fatalf("cross-actor jobs: %s", listed.Text)
	}
	for _, id := range []string{aid, ownID} {
		for _, args := range []map[string]any{{"id": id, "wait_ms": 0}, {"id": id, "signal": "SIGKILL", "wait_ms": 0}} {
			r, e := call(b, "io", args)
			if e == nil && !r.IsError {
				t.Fatalf("cross-actor io succeeded: %+v", r)
			}
		}
		r, e := call(b, "session", map[string]any{"action": "close", "id": id})
		if e == nil && !r.IsError {
			t.Fatalf("cross-actor close succeeded: %+v", r)
		}
	}
	out := require(a, "io", map[string]any{"id": aid, "wait_ms": 2000, "cursor": 0})
	if !strings.Contains(out.Text, "actor-a") || strings.Contains(out.Text, "signal=SIGKILL") {
		t.Fatalf("own output lost: %s", out.Text)
	}
	sess := require(a, "session", map[string]any{"workspace": "remote", "action": "open", "request_id": "session-own"})
	sid := idFrom(sess, "session=")
	defer call(a, "session", map[string]any{"action": "close", "id": sid})
	sl := require(b, "session", map[string]any{"action": "list"})
	if strings.Contains(sl.Text, sid) {
		t.Fatal("other actor listed session")
	}
	r, e := call(b, "session", map[string]any{"action": "exec", "id": sid, "command": "printf denied"})
	if e == nil && !r.IsError {
		t.Fatal("other actor wrote to session")
	}
	t.Logf("%s: separate actor job/list/io/signal/session/RequestID", route)
}
func TestDirectExecutionOwnership(t *testing.T) {
	ep, e := engine.Open(t.TempDir())
	if e != nil {
		t.Fatal(e)
	}
	defer ep.Close()
	if _, e = ep.AddWorkspace(engine.Admin, engine.Workspace{Name: "remote", Root: t.TempDir()}); e != nil {
		t.Fatal(e)
	}
	token, e := ep.AdminToken()
	if e != nil {
		t.Fatal(e)
	}
	srv := httptest.NewServer(Server{Store: ep, AdminToken: token}.Handler())
	defer srv.Close()
	ctrl, e := engine.Open(t.TempDir())
	if e != nil {
		t.Fatal(e)
	}
	defer ctrl.Close()
	if _, e = ctrl.AddNode(engine.Admin, engine.NodeCreate{Name: "remote-box", Mode: "direct", URL: srv.URL, Token: token}); e != nil {
		t.Fatal(e)
	}
	assertExecutionOwnership(t, context.Background(), ctrl, "remote-box")
}

func TestLegacyRemoteDelegationDoesNotFallbackToAdmin(t *testing.T) {
	var adminCalls int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/api/v1/tools/") {
			adminCalls++
			write(w, 200, ToolReply{Text: "owner-task"})
			return
		}
		write(w, 200, map[string]string{"status": "ok"}) // older script endpoint
	}))
	defer srv.Close()
	r := NewRemote(srv.URL, "fixture")
	r.ExecutionActor = "delegate-" + strings.Repeat("a", 64)
	if _, e := r.Dispatch(context.Background(), "exec", json.RawMessage(`{"command":"printf forbidden"}`)); e == nil {
		t.Fatal("legacy response accepted")
	}
	if adminCalls != 0 {
		t.Fatal("delegated request fell back to admin")
	}
}
