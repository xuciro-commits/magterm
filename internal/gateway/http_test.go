package gateway

import (
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"magterm/internal/engine"
)

func TestHTTPBoundary(t *testing.T) {
	s, e := engine.Open(t.TempDir())
	if e != nil {
		t.Fatal(e)
	}
	defer s.Close()
	token, e := s.AdminToken()
	if e != nil {
		t.Fatal(e)
	}
	h := Server{Store: s, AdminToken: token}.Handler()
	cases := []struct {
		method, path, host, origin, key, body string
		want                                  int
	}{
		{"GET", "/healthz", "127.0.0.1:18780", "", "", "", 200},
		{"GET", "/api/v1/jobs", "127.0.0.1:18780", "", "", "", 401},
		{"GET", "/api/v1/jobs", "evil.example", "", "", "", 403},
		{"GET", "/api/v1/jobs", "100.64.0.8:18780", "", token, "", 403},
		{"GET", "/api/v1/jobs", "127.0.0.1:18780", "https://evil.example", token, "", 403},
		{"GET", "/api/v1/jobs", "127.0.0.1:18780", "", token, "", 200},
		{"POST", "/api/v1/jobs", "127.0.0.1:18780", "", token, `{"workspace":"missing","argv":["printf"]}`, 404},
		{"POST", "/api/v1/workspaces", "127.0.0.1:18780", "", token, `{"name":"x","root":"/"}`, 400},
	}
	for _, c := range cases {
		r := httptest.NewRequest(c.method, "http://"+c.host+c.path, strings.NewReader(c.body))
		r.Host = c.host
		if c.origin != "" {
			r.Header.Set("Origin", c.origin)
		}
		if c.key != "" {
			r.Header.Set("Authorization", "Bearer "+c.key)
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != c.want {
			t.Fatalf("%s %s: got %d want %d: %s", c.method, c.path, w.Code, c.want, w.Body.String())
		}
	}

	hRemote := Server{Store: s, AdminToken: token, AllowRemote: true}.Handler()
	for _, tsHost := range []string{"100.64.0.8:18780", "mac-mini.tailnet.ts.net"} {
		r := httptest.NewRequest("GET", "http://"+tsHost+"/api/v1/jobs", nil)
		r.Host = tsHost
		r.Header.Set("Authorization", "Bearer "+token)
		w := httptest.NewRecorder()
		hRemote.ServeHTTP(w, r)
		if w.Code != 200 {
			t.Fatalf("AllowRemote host %s: got %d: %s", tsHost, w.Code, w.Body.String())
		}
	}

	for _, asset := range []string{"/", "/style.css", "/modules/status.css", "/app.js", "/modules/api.js", "/modules/collab-state.js", "/modules/events.js", "/modules/device-metrics.js", "/modules/projection.js", "/modules/dom.js", "/modules/agents.js", "/modules/library.js", "/favicon.svg"} {
		r := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:18780"+asset, nil)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != 200 || w.Body.Len() == 0 {
			t.Fatalf("embedded asset %s unavailable: %d", asset, w.Code)
		}
	}
}

func TestScopedMCPIngressAndRemoteEquivalence(t *testing.T) {
	remStore, err := engine.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer remStore.Close()
	remAdmin, _ := remStore.AdminToken()
	remRoot := t.TempDir()
	if _, err := remStore.AddWorkspace(engine.Admin, engine.Workspace{Name: "edge", Root: remRoot}); err != nil {
		t.Fatal(err)
	}
	remSrv := httptest.NewServer(Server{Store: remStore, AdminToken: remAdmin, AllowRemote: true}.Handler())
	defer remSrv.Close()

	hubStore, err := engine.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer hubStore.Close()
	hubAdmin, _ := hubStore.AdminToken()
	hubRoot := t.TempDir()
	if _, err := hubStore.AddWorkspace(engine.Admin, engine.Workspace{Name: "localws", Root: hubRoot}); err != nil {
		t.Fatal(err)
	}

	localOnlyTok, err := hubStore.NewClientWithGrants(engine.Admin, "local-only", "localws", engine.ClientGrants{
		AllowPTY:           true,
		AllowedNodes:       []string{"local"},
		AllowRemoteIngress: false,
	})
	if err != nil {
		t.Fatal(err)
	}

	fleetTok, err := hubStore.NewClientWithGrants(engine.Admin, "aperture-fleet", "localws", engine.ClientGrants{
		AllowPTY:           true,
		AllowedNodes:       []string{"local", "mac-mini"},
		AllowRemoteIngress: true,
	})
	if err != nil {
		t.Fatal(err)
	}

	hubSrv := httptest.NewServer(Server{Store: hubStore, AdminToken: hubAdmin, BaseURL: "http://127.0.0.1:18780"}.Handler())
	defer hubSrv.Close()

	addBody, _ := json.Marshal(engine.NodeCreate{
		Name:  "mac-mini",
		Label: "Mac mini Node",
		Mode:  "direct",
		URL:   remSrv.URL,
		Token: remAdmin,
	})
	pairReq, _ := http.NewRequest("POST", hubSrv.URL+"/api/v1/nodes", strings.NewReader(string(addBody)))
	pairReq.Header.Set("Authorization", "Bearer "+hubAdmin)
	pairReq.Header.Set("Content-Type", "application/json")
	pairResp, err := http.DefaultClient.Do(pairReq)
	if err != nil || pairResp.StatusCode != 200 {
		t.Fatalf("pair node failed: %v", err)
	}
	pairResp.Body.Close()

	scoped := NewScopedMCPHandler(hubStore, hubSrv.URL)
	initRPC := `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"t","version":"1"}}}`
	for _, tc := range []struct {
		tok  string
		want int
	}{
		{hubAdmin, 403},
		{localOnlyTok, 403},
		{fleetTok, 200},
	} {
		r := httptest.NewRequest("POST", "http://127.0.0.1:18781/mcp", strings.NewReader(initRPC))
		r.Header.Set("Authorization", "Bearer "+tc.tok)
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("Accept", "application/json, text/event-stream")
		w := httptest.NewRecorder()
		scoped.ServeHTTP(w, r)
		if w.Code != tc.want {
			t.Fatalf("scoped MCP token check got %d want %d: %s", w.Code, tc.want, w.Body.String())
		}
	}

	listRPC := `{"jsonrpc":"2.0","id":2,"method":"tools/list","params":{}}`
	rList := httptest.NewRequest("POST", "http://127.0.0.1:18781/mcp", strings.NewReader(listRPC))
	rList.Header.Set("Authorization", "Bearer "+fleetTok)
	rList.Header.Set("Content-Type", "application/json")
	rList.Header.Set("Accept", "application/json, text/event-stream")
	wList := httptest.NewRecorder()
	scoped.ServeHTTP(wList, rList)
	var listRes struct {
		Result struct {
			Tools []struct {
				Name string `json:"name"`
			} `json:"tools"`
		} `json:"result"`
	}
	if err := json.Unmarshal(wList.Body.Bytes(), &listRes); err != nil {
		t.Fatal(err)
	}
	if len(listRes.Result.Tools) != 5 {
		t.Fatalf("expected exactly 5 pure MCP primitives, got %d: %+v", len(listRes.Result.Tools), listRes.Result.Tools)
	}

	callTool := func(tok, tool, argsJSON string) (int, ToolReply) {
		req, _ := http.NewRequest("POST", hubSrv.URL+"/api/v1/tools/"+tool, strings.NewReader(argsJSON))
		req.Header.Set("Authorization", "Bearer "+tok)
		req.Header.Set("Content-Type", "application/json")
		resp, e := http.DefaultClient.Do(req)
		if e != nil {
			t.Fatal(e)
		}
		defer resp.Body.Close()
		raw, _ := io.ReadAll(resp.Body)
		var rep ToolReply
		_ = json.Unmarshal(raw, &rep)
		return resp.StatusCode, rep
	}

	code, _ := callTool(localOnlyTok, "exec", `{"node":"mac-mini","workspace":"edge","command":"pwd"}`)
	if code != 403 {
		t.Fatalf("localOnlyTok must be denied cross-node routing: got %d", code)
	}

	code, rep := callTool(fleetTok, "exec", `{"node":"mac-mini","workspace":"edge","command":"printf 'out-ok\n'; printf 'err-ok' >&2"}`)
	if code != 200 || rep.IsError || !strings.HasPrefix(rep.Text, "exit=0 ") || !strings.Contains(rep.Text, "node=mac-mini") || !strings.Contains(rep.Text, "\nout-ok\n[stderr]\nerr-ok") {
		t.Fatalf("remote exec output mismatch: code=%d rep=%+v", code, rep)
	}

	binSample := []byte{0x00, 0xde, 0xad, 0xbe, 0xef, 0xff}
	b64In := base64.StdEncoding.EncodeToString(binSample)
	code, binRep := callTool(fleetTok, "exec", `{"node":"mac-mini","workspace":"edge","command":"cat","stdin_base64":"`+b64In+`","encoding":"base64"}`)
	if code != 200 || !strings.Contains(binRep.Text, "stdout_base64="+b64In) {
		t.Fatalf("remote binary roundtrip failed: code=%d text=%q", code, binRep.Text)
	}

	code, openRep := callTool(fleetTok, "session", `{"node":"mac-mini","workspace":"edge","action":"open","pty":true}`)
	if code != 200 || !strings.HasPrefix(openRep.Text, "session=") {
		t.Fatalf("remote session open failed: %d %+v", code, openRep)
	}
	firstField := strings.Fields(openRep.Text)[0]
	remSessID := strings.TrimPrefix(firstField, "session=")

	code, cdRep := callTool(fleetTok, "session", `{"node":"mac-mini","action":"exec","id":"`+remSessID+`","command":"mkdir -p rdir && cd rdir && export R_TOKEN=ok_remote_pty && echo $R_TOKEN"}`)
	if code != 200 || !strings.Contains(cdRep.Text, "ok_remote_pty") || !strings.Contains(cdRep.Text, "/rdir ") {
		t.Fatalf("remote persistent PTY session state mismatch: %d %q", code, cdRep.Text)
	}
	_, _ = callTool(fleetTok, "session", `{"node":"mac-mini","action":"close","id":"`+remSessID+`"}`)
}

func TestScopedMCPModernPreflight(t *testing.T) {
	s, err := engine.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	h := NewScopedMCPHandler(s, "")
	req := httptest.NewRequest(http.MethodOptions, "http://127.0.0.1:18781/mcp", nil)
	req.Header.Set("Origin", "https://client.example")
	req.Header.Set("Access-Control-Request-Method", "POST")
	req.Header.Set("Access-Control-Request-Headers", "authorization,content-type,mcp-protocol-version,mcp-method,mcp-name")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	if w.Code != http.StatusNoContent {
		t.Fatal(w.Code, w.Body.String())
	}
	allowed := map[string]bool{}
	for _, key := range strings.Split(w.Header().Get("Access-Control-Allow-Headers"), ",") {
		allowed[strings.ToLower(strings.TrimSpace(key))] = true
	}
	for _, key := range strings.Split(req.Header.Get("Access-Control-Request-Headers"), ",") {
		if !allowed[key] {
			t.Fatalf("modern MCP browser header %q denied by preflight", key)
		}
	}
	// Preflight permits headers, not unauthorized tool invocations.
	post := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:18781/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/list","params":{}}`))
	post.Header.Set("Origin", "https://client.example")
	post.Header.Set("MCP-Protocol-Version", "2026-07-28")
	post.Header.Set("Mcp-Method", "tools/list")
	denied := httptest.NewRecorder()
	h.ServeHTTP(denied, post)
	if denied.Code != http.StatusUnauthorized {
		t.Fatal(denied.Code, denied.Body.String())
	}
}
