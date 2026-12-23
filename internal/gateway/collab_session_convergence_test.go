package gateway

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"magterm/internal/engine"
)

func TestStreamableHTTPSessionConvergenceZeroGhostAndReloadPersistence(t *testing.T) {
	dir := t.TempDir()
	wsDir := t.TempDir()
	s, err := engine.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	closed := false
	defer func() {
		if !closed {
			_ = s.Close()
		}
	}()
	if _, err = s.AddWorkspace(engine.Admin, engine.Workspace{Name: "main", Root: wsDir}); err != nil {
		t.Fatal(err)
	}
	grants := engine.DefaultClientGrants()
	grants.AllowRemoteIngress = true
	token, err := s.NewClientWithGrants(engine.Admin, "remote-mcp", "main", grants)
	if err != nil {
		t.Fatal(err)
	}

	newHandler := func(st *engine.Store) http.Handler {
		return NewScopedMCPHandler(st, "")
	}
	h := newHandler(s)

	type rpcOut struct {
		Result struct {
			Content []struct {
				Type string `json:"type"`
				Text string `json:"text"`
			} `json:"content"`
			IsError bool `json:"isError"`
		} `json:"result"`
		Error json.RawMessage `json:"error"`
	}

	initSession := func(handler http.Handler) string {
		t.Helper()
		body := `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-03-26","capabilities":{},"clientInfo":{"name":"gemini-cloud","version":"1.0"}}}`
		req := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:18781/mcp", strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("initialize HTTP %d: %s", rec.Code, rec.Body.String())
		}
		sid := rec.Header().Get("Mcp-Session-Id")
		if !engine.VerifyStatelessMCPSessionID(dir, sid) {
			t.Fatalf("expected valid HMAC-signed Mcp-Session-Id, got %q", sid)
		}
		return sid
	}

	callTool := func(handler http.Handler, sid, tool string, args map[string]any) (string, bool) {
		t.Helper()
		payload, _ := json.Marshal(map[string]any{
			"jsonrpc": "2.0",
			"id":      2,
			"method":  "tools/call",
			"params": map[string]any{
				"name":      tool,
				"arguments": args,
			},
		})
		req := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:18781/mcp", strings.NewReader(string(payload)))
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("MCP-Protocol-Version", "2025-03-26")
		if sid != "" {
			req.Header.Set("Mcp-Session-Id", sid)
		}
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("tools/call %s HTTP %d: %s", tool, rec.Code, rec.Body.String())
		}
		var out rpcOut
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil || out.Error != nil {
			t.Fatalf("tools/call %s decode err=%v rpcErr=%s body=%s", tool, err, string(out.Error), rec.Body.String())
		}
		var parts []string
		for _, c := range out.Result.Content {
			if c.Type == "text" {
				parts = append(parts, c.Text)
			}
		}
		return strings.Join(parts, "\n"), out.Result.IsError
	}

	countTotalWorkers := func(st *engine.Store) int {
		t.Helper()
		var n int
		if err := st.DB.QueryRow(`SELECT COUNT(*) FROM collab_workers WHERE actor='remote-mcp'`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}

	// 1. Turn-1 parallel read-only discovery on separate initial connections must create ZERO ghost workers.
	sidDiscoveryA := initSession(h)
	sidMain := initSession(h)
	for _, call := range []struct {
		sid  string
		tool string
		args map[string]any
	}{
		{sidDiscoveryA, "nodes", map[string]any{}},
		{sidDiscoveryA, "jobs", map[string]any{"state": "active"}},
		{sidDiscoveryA, "exec", map[string]any{"capability": "catalog", "operation": "search", "arguments": map[string]any{"query": "collab"}}},
		{sidDiscoveryA, "exec", map[string]any{"capability": "collab", "operation": "board", "arguments": map[string]any{}}},
		{"", "nodes", map[string]any{}},
	} {
		txt, isErr := callTool(h, call.sid, call.tool, call.args)
		if isErr {
			t.Fatalf("unbound discovery %s failed: %s", call.tool, txt)
		}
	}
	if got := countTotalWorkers(s); got != 0 {
		t.Fatalf("unbound Turn-1 discovery calls created %d ghost workers, want 0", got)
	}

	// 2. Enroll on sidMain via checkin -> allocates remote-mcp#1, then confirm its handle on Turn 2.
	checkinTxt, isErr := callTool(h, sidMain, "exec", map[string]any{
		"capability": "collab",
		"operation":  "checkin",
		"arguments":  map[string]any{"role": "第一阶段架构实现"},
	})
	if isErr {
		t.Fatalf("checkin failed: %s", checkinTxt)
	}
	w1 := extractHeaderToken(checkinTxt, "worker=")
	h1 := extractHeaderToken(checkinTxt, "handle=")
	if w1 != "remote-mcp#1" || !strings.HasPrefix(h1, "ch_") {
		t.Fatalf("unexpected initial checkin worker=%q handle=%q:\n%s", w1, h1, checkinTxt)
	}

	execConfirmedTxt, isErr := callTool(h, sidMain, "exec", map[string]any{
		"command": "printf TURN2_CONFIRMED",
		"handle":  h1,
		"task":    "确认句柄",
	})
	if isErr || extractHeaderToken(execConfirmedTxt, "worker=") != w1 {
		t.Fatalf("turn 2 confirmed exec mismatch:\n%s", execConfirmedTxt)
	}

	// 3. Same Mcp-Session-Id omits handle (e.g. context compaction / forgotten handle) across exec, jobs, collab/self, and even a second checkin:
	// MUST converge to remote-mcp#1 with the exact same handle, never splitting into #2!
	for _, step := range []struct {
		label string
		tool  string
		args  map[string]any
	}{
		{"exec-no-handle", "exec", map[string]any{"command": "printf COMPACTED_EXEC", "task": "上下文压缩后漏传handle"}},
		{"jobs-no-handle", "jobs", map[string]any{}},
		{"self-no-handle", "exec", map[string]any{"capability": "collab", "operation": "self", "arguments": map[string]any{}}},
		{"re-checkin-no-handle", "exec", map[string]any{"capability": "collab", "operation": "checkin", "arguments": map[string]any{"role": "压缩后重新登记阶段二"}}},
	} {
		txt, bad := callTool(h, sidMain, step.tool, step.args)
		if bad {
			t.Fatalf("%s unexpectedly failed:\n%s", step.label, txt)
		}
		if gotW := extractHeaderToken(txt, "worker="); gotW != w1 && !strings.Contains(txt, `"worker_id":"`+w1+`"`) {
			t.Fatalf("%s split worker identity: got worker=%q want %q:\n%s", step.label, gotW, w1, txt)
		}
	}
	if got := countTotalWorkers(s); got != 1 {
		t.Fatalf("same Mcp-Session-Id split into %d workers, want strictly 1", got)
	}

	// 4. Simulate gateway hot-reload (close and reopen SQLite Store on same dir):
	// BoundConnID -> worker mapping must survive restart so handle-omitted calls on sidMain STILL hit remote-mcp#1!
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	closed = true
	s2, err := engine.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer s2.Close()
	h2 := newHandler(s2)

	postReloadTxt, isErr := callTool(h2, sidMain, "exec", map[string]any{
		"command": "printf AFTER_RELOAD_OK",
		"task":    "网关热更新后漏传handle继续执行",
	})
	if isErr || extractHeaderToken(postReloadTxt, "worker=") != w1 || extractHeaderToken(postReloadTxt, "handle=") != h1 {
		t.Fatalf("post-reload session lost worker identity: want %s/%s, got:\n%s", w1, h1, postReloadTxt)
	}
	selfAfterReload, isErr := callTool(h2, sidMain, "exec", map[string]any{
		"capability": "collab",
		"operation":  "self",
		"arguments":  map[string]any{},
	})
	if isErr || !strings.Contains(selfAfterReload, `"worker_id":"`+w1+`"`) {
		t.Fatalf("post-reload collab/self failed to resolve HMAC Mcp-Session-Id:\n%s", selfAfterReload)
	}
	if got := countTotalWorkers(s2); got != 1 {
		t.Fatalf("post-reload call created duplicate worker: total=%d, want 1", got)
	}

	// 5. Headerless write request (both Mcp-Session-Id and handle stripped) once actor has enrolled workers must fail closed with identity=unbound.
	strippedTxt, isErr := callTool(h2, "", "exec", map[string]any{"command": "printf STRIPPED"})
	if !isErr || !strings.Contains(strippedTxt, "identity=unbound") {
		t.Fatalf("expected headerless stripped-session write to reject with identity=unbound, got isErr=%v:\n%s", isErr, strippedTxt)
	}
	if got := countTotalWorkers(s2); got != 1 {
		t.Fatalf("stripped write minted phantom worker: total=%d, want 1", got)
	}

	// 5b. Cloud MCP Host opens a brand-new parallel/rotated Mcp-Session-Id for the SAME conversation and omits handle:
	// Because remote-mcp already operates in confirmed-handle mode, unbound write/exec/memo/collab calls on sidRotated
	// MUST reject with identity=unbound (instructing the model to pass its existing handle without re-checkin) and mint ZERO phantom workers!
	sidRotated := initSession(h2)
	for _, rot := range []struct {
		label string
		tool  string
		args  map[string]any
	}{
		{"rotated-exec-no-handle", "exec", map[string]any{"command": "printf ROTATED_NO_HANDLE", "task": "并发第二条连接漏传句柄"}},
		{"rotated-memo-no-handle", "exec", map[string]any{"capability": "memo", "operation": "add", "arguments": map[string]any{"title": "t", "body": "b"}}},
		{"rotated-collab-send-no-handle", "exec", map[string]any{"capability": "collab", "operation": "send", "arguments": map[string]any{"to": "owner", "body": "hi"}}},
	} {
		rotTxt, rotErr := callTool(h2, sidRotated, rot.tool, rot.args)
		if !rotErr || !strings.Contains(rotTxt, "identity=unbound") || !strings.Contains(rotTxt, "切勿重复调用 checkin") {
			t.Fatalf("%s expected identity=unbound anti-split hint, got isErr=%v:\n%s", rot.label, rotErr, rotTxt)
		}
	}
	if got := countTotalWorkers(s2); got != 1 {
		t.Fatalf("cloud rotated session without handle minted duplicate worker: total=%d, want 1", got)
	}

	// Invalid/foreign handle on sidRotated must also fail closed without minting a worker.
	badHandleTxt, badHandleErr := callTool(h2, sidRotated, "exec", map[string]any{
		"command": "printf BAD_HANDLE",
		"handle":  "ch_0000000000000000",
	})
	if !badHandleErr || !strings.Contains(badHandleTxt, "会话身份未绑定") {
		t.Fatalf("expected invalid handle to fail closed, got isErr=%v:\n%s", badHandleErr, badHandleTxt)
	}
	if got := countTotalWorkers(s2); got != 1 {
		t.Fatalf("invalid handle minted worker: total=%d, want 1", got)
	}

	// Once the model retries on sidRotated WITH its handle h1, sidRotated joins remote-mcp#1's connection pool,
	// so BOTH sidMain and sidRotated resolve subsequent handle-omitted calls to remote-mcp#1!
	rotBoundTxt, isErr := callTool(h2, sidRotated, "exec", map[string]any{
		"command": "printf ROTATED_BOUND_OK",
		"handle":  h1,
		"task":    "补传原handle绑定新连接",
	})
	if isErr || extractHeaderToken(rotBoundTxt, "worker=") != w1 {
		t.Fatalf("expected sidRotated with handle h1 to resolve to %s, got:\n%s", w1, rotBoundTxt)
	}
	for _, pooledSID := range []string{sidMain, sidRotated} {
		poolTxt, poolErr := callTool(h2, pooledSID, "exec", map[string]any{
			"command": "printf POOL_CONVERGED",
		})
		if poolErr || extractHeaderToken(poolTxt, "worker=") != w1 || extractHeaderToken(poolTxt, "handle=") != h1 {
			t.Fatalf("pooled connection %s lost convergence to %s/%s:\n%s", pooledSID, w1, h1, poolTxt)
		}
	}
	if got := countTotalWorkers(s2); got != 1 {
		t.Fatalf("pooled connections split worker count: total=%d, want 1", got)
	}

	// 6. A genuinely separate second chat window with its own initialize Mcp-Session-Id still isolates cleanly as remote-mcp#2.
	sidWindow2 := initSession(h2)
	win2Txt, isErr := callTool(h2, sidWindow2, "exec", map[string]any{
		"capability": "collab",
		"operation":  "checkin",
		"arguments":  map[string]any{"role": "独立第二个聊天窗口"},
	})
	if isErr || extractHeaderToken(win2Txt, "worker=") != "remote-mcp#2" {
		t.Fatalf("expected independent second window to allocate remote-mcp#2, got:\n%s", win2Txt)
	}
	if got := countTotalWorkers(s2); got != 2 {
		t.Fatalf("expected exactly 2 workers for 2 distinct windows, got %d", got)
	}
}
