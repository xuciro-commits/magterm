package gateway

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"

	"magterm/internal/engine"
	"magterm/internal/testfixture"
)

func TestGatewayChildDirectoryRealSSH(t *testing.T) {
	port, key, config, root := testfixture.StartEphemeralSSHD(t)
	remote, e := engine.Open(t.TempDir())
	if e != nil {
		t.Fatal(e)
	}
	defer remote.Close()
	remoteToken, e := remote.AdminToken()
	if e != nil {
		t.Fatal(e)
	}
	remoteHTTP := httptest.NewServer(Server{Store: remote, AdminToken: remoteToken, AllowRemote: true}.Handler())
	defer remoteHTTP.Close()
	hub, e := engine.Open(t.TempDir())
	if e != nil {
		t.Fatal(e)
	}
	defer hub.Close()
	hubToken, e := hub.AdminToken()
	if e != nil {
		t.Fatal(e)
	}
	if _, e = hub.AddWorkspace(engine.Admin, engine.Workspace{Name: "localws", Root: t.TempDir(), Shell: true}); e != nil {
		t.Fatal(e)
	}
	clientToken, e := hub.NewClientWithGrants(engine.Admin, "tree-agent", "localws", engine.ClientGrants{AllowedNodes: []string{"local", "edge-gateway"}})
	if e != nil {
		t.Fatal(e)
	}
	if _, e = hub.AddNode(engine.Admin, engine.NodeCreate{Name: "edge-gateway", Mode: "direct", URL: remoteHTTP.URL, Token: remoteToken}); e != nil {
		t.Fatal(e)
	}
	hubHTTP := Server{Store: hub, AdminToken: hubToken}.Handler()
	remoteHandler := Server{Store: remote, AdminToken: remoteToken}.Handler()
	call := func(h http.Handler, method, path, token string, v any, want int) *httptest.ResponseRecorder {
		t.Helper()
		var body string
		if v != nil {
			b, e := json.Marshal(v)
			if e != nil {
				t.Fatal(e)
			}
			body = string(b)
		}
		r := httptest.NewRequest(method, "http://127.0.0.1"+path, strings.NewReader(body))
		r.Header.Set("Authorization", "Bearer "+token)
		r.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != want {
			t.Fatalf("%s %s got %d want %d: %s", method, path, w.Code, want, w.Body.String())
		}
		return w
	}
	path := "/api/v1/nodes/edge-gateway/children"
	call(hubHTTP, "GET", path, clientToken, nil, 403)
	call(hubHTTP, "POST", path, hubToken, engine.NodeCreate{Name: "bad", Mode: "direct", URL: remoteHTTP.URL, Token: "not-a-real-token"}, 400)
	child := engine.NodeCreate{Name: "ssh-child", Label: "SSH child", Mode: "ssh", SSHTarget: "testbox", SSHPort: port, SSHIdentity: key, SSHConfig: config, DefaultCwd: root}
	w := call(hubHTTP, "POST", path, hubToken, child, 200)
	var view engine.NodeView
	if e = json.Unmarshal(w.Body.Bytes(), &view); e != nil || !view.Online {
		t.Fatal(view, e)
	}
	if _, e = hub.Node(child.Name); e != engine.ErrNotFound {
		t.Fatal("child must not be a local node", e)
	}
	w = call(hubHTTP, "GET", path, hubToken, nil, 200)
	var views []engine.NodeView
	if e = json.Unmarshal(w.Body.Bytes(), &views); e != nil || len(views) != 2 {
		t.Fatal(views, e)
	}
	w = call(remoteHandler, "POST", "/api/v1/tools/exec", remoteToken, map[string]any{"node": child.Name, "workspace": "remote", "argv": []string{"printf", "GATEWAY_CHILD_OK"}}, 200)
	var reply ToolReply
	if e = json.Unmarshal(w.Body.Bytes(), &reply); e != nil || reply.IsError || !strings.Contains(reply.Text, "GATEWAY_CHILD_OK") {
		t.Fatal(reply, e)
	}
	route := "edge-gateway/ssh-child"
	args := json.RawMessage(`{"node":"edge-gateway/ssh-child","argv":["printf","ROUTED_OK"]}`)
	parentOnly, e := hub.Auth(clientToken, hubToken)
	if e != nil {
		t.Fatal(e)
	}
	if _, e = LocalWithBase(hub, parentOnly, "")(context.Background(), "exec", args); e != engine.ErrDenied {
		t.Fatal("parent grant leaked", e)
	}
	routeToken, e := hub.NewClientWithGrants(engine.Admin, "route-agent", "localws", engine.ClientGrants{AllowedNodes: []string{route}, AllowPTY: true})
	if e != nil {
		t.Fatal(e)
	}
	actor, e := hub.Auth(routeToken, hubToken)
	if e != nil {
		t.Fatal(e)
	}
	if actor.AllowsNode("edge-gateway") || !actor.AllowsNode(route) {
		t.Fatal("route grant lost or expanded")
	}
	run := LocalWithBase(hub, actor, "")
	rep, e := run(context.Background(), "nodes", json.RawMessage(`{}`))
	if e != nil || !strings.Contains(rep.Text, "node="+route) {
		t.Fatal(rep, e)
	}
	rep, e = run(context.Background(), "exec", args)
	if e != nil || rep.IsError || !strings.Contains(rep.Text, "ROUTED_OK") {
		t.Fatal(rep, e)
	}
	traces := hub.Routes.Snapshot()
	if len(traces) == 0 || len(traces[len(traces)-1].Hops) != 1 || traces[len(traces)-1].Hops[0] != "edge-gateway" {
		t.Fatal("missing selected hop", traces)
	}
	jobID := regexp.MustCompile(`job=([0-9a-f]{32})`).FindStringSubmatch(rep.Text)
	if len(jobID) != 2 {
		t.Fatal(rep.Text)
	}
	ioArgs, _ := json.Marshal(map[string]any{"node": route, "id": jobID[1], "cursor": 0})
	rep, e = run(context.Background(), "io", ioArgs)
	if e != nil || !strings.Contains(rep.Text, "ROUTED_OK") {
		t.Fatal(rep, e)
	}
	rep, e = run(context.Background(), "jobs", json.RawMessage(`{"node":"edge-gateway/ssh-child","state":"all"}`))
	if e != nil || !strings.Contains(rep.Text, jobID[1]) {
		t.Fatal(rep, e)
	}
	// Direct parent shell is denied for an explicitly child-only actor.
	if _, e = run(context.Background(), "exec", json.RawMessage(`{"node":"edge-gateway","argv":["pwd"]}`)); e != engine.ErrDenied {
		t.Fatal("parent shell allowed", e)
	}
	child.Label = "Updated SSH child"
	call(hubHTTP, "PATCH", path+"/"+child.Name, hubToken, child, 200)
	if n, e := remote.Node(child.Name); e != nil || n.Label != child.Label || n.SSHConfig != config {
		t.Fatal(n, e)
	}
	call(hubHTTP, "DELETE", path+"/local", hubToken, nil, 403)
	call(hubHTTP, "DELETE", path+"/"+child.Name, hubToken, nil, 200)
	if _, e = remote.Node(child.Name); e != engine.ErrNotFound {
		t.Fatal("remote child not removed", e)
	}
	call(hubHTTP, "POST", path, hubToken, child, 200)
	if _, e = run(context.Background(), "exec", args); e == nil {
		t.Fatal("same-name child inherited prior grant")
	}

}
