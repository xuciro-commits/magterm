package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"magterm/internal/engine"
	"magterm/internal/mcp"
)

func installMockCuaBinary(t *testing.T) (binPath, logPath string) {
	t.Helper()
	dir := t.TempDir()
	logPath = filepath.Join(dir, "cua.log")
	binPath = filepath.Join(dir, "mock-cua")
	script := `#!/usr/bin/env python3
import json, os, sys, time

log_file = os.environ.get("MOCK_CUA_LOG", "")
def log_event(ev):
    if log_file:
        with open(log_file, "a", encoding="utf-8") as f:
            f.write(json.dumps(ev) + "\n")

if len(sys.argv) >= 2 and sys.argv[1] == "--version":
    print("cua-driver 0.68.0-mock")
    sys.exit(0)

if len(sys.argv) >= 3 and sys.argv[1] == "agent_display":
    log_event({"cli": "agent_display", "arg": sys.argv[2]})
    print('{"ok":true}')
    sys.exit(0)

if len(sys.argv) < 2 or sys.argv[1] != "mcp":
    sys.exit(1)

tools = [
    {"name": "list_windows", "description": "List windows", "inputSchema": {"type": "object", "properties": {"on_screen_only": {"type": "boolean"}}}},
    {"name": "get_window_state", "description": "Snapshot window", "inputSchema": {"type": "object", "properties": {"pid": {"type": "integer"}, "window_id": {"type": "integer"}}}},
    {"name": "run_steps", "description": "Run batched steps with observe diff", "inputSchema": {"type": "object", "properties": {"steps": {"type": "array"}, "observe": {"type": "object"}, "delay_ms": {"type": "integer"}}}},
    {"name": "agent_display", "description": "Create/list/remove virtual display", "inputSchema": {"type": "object", "properties": {"action": {"type": "string"}, "display_id": {"type": "integer"}, "session": {"type": "string"}}}},
    {"name": "kill_app", "description": "Force-terminate process", "inputSchema": {"type": "object", "properties": {"pid": {"type": "integer"}}}},
    {"name": "set_value", "description": "Set value", "inputSchema": {"type": "object", "properties": {"element_token": {"type": "string"}, "value": {"type": "string"}}}},
    {"name": "type_text", "description": "Type text", "inputSchema": {"type": "object", "properties": {"element_token": {"type": "string"}, "text": {"type": "string"}, "delivery_mode": {"type": "string"}}}},
    {"name": "get_accessibility_tree", "description": "DEPRECATED", "inputSchema": {"type": "object"}}
]

for raw in sys.stdin:
    raw = raw.strip()
    if not raw:
        continue
    msg = json.loads(raw)
    method = msg.get("method", "")
    mid = msg.get("id")
    if method == "initialize":
        resp = {"jsonrpc": "2.0", "id": mid, "result": {"protocolVersion": "2025-03-26", "capabilities": {"tools": {}}, "serverInfo": {"name": "mock-cua", "version": "0.68.0"}}}
        print(json.dumps(resp), flush=True)
    elif method == "notifications/initialized":
        continue
    elif method == "tools/list":
        resp = {"jsonrpc": "2.0", "id": mid, "result": {"tools": tools}}
        print(json.dumps(resp), flush=True)
    elif method == "tools/call":
        params = msg.get("params", {})
        name = params.get("name", "")
        args = params.get("arguments", {}) or {}
        log_event({"mcp_call": name, "args": args})
        if name == "get_window_state":
            txt = 'snapshot_id: s00000042\n[3] AXTextField "Username" value="ciro"\n[7] AXSecureTextField "Password" value="topsecret123"'
            res = {"content": [{"type": "text", "text": txt}]}
        elif name == "agent_display":
            act = args.get("action")
            if act == "create":
                res = {"content": [{"type": "text", "text": json.dumps({"display_id": 77, "session": args.get("session", "")})}], "structuredContent": {"display_id": 77, "session": args.get("session", "")}}
            else:
                res = {"content": [{"type": "text", "text": json.dumps({"removed": args.get("display_id", 0)})}]}
        elif name == "run_steps":
            delay = int(args.get("delay_ms", 0) or 0)
            if delay > 0:
                time.sleep(delay / 1000.0)
            res = {"content": [{"type": "text", "text": json.dumps({"ok": True, "steps_ran": len(args.get("steps", [])), "diff": "changed:+1"})}]}
        else:
            res = {"content": [{"type": "text", "text": json.dumps({"op": name, "args": args})}]}
        print(json.dumps({"jsonrpc": "2.0", "id": mid, "result": res}), flush=True)
`
	if err := os.WriteFile(binPath, []byte(script), 0755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("MAGTERM_CUA_BIN", binPath)
	t.Setenv("MOCK_CUA_LOG", logPath)
	return binPath, logPath
}

func TestCapabilityDiscoveryAndAuthorization(t *testing.T) {
	_, logPath := installMockCuaBinary(t)
	s, e := engine.Open(t.TempDir())
	if e != nil {
		t.Fatal(e)
	}
	defer s.Close()
	for _, w := range []engine.Workspace{{Name: "shell", Root: t.TempDir()}, {Name: "restricted", Root: t.TempDir()}} {
		if _, e = s.AddWorkspace(engine.Admin, w); e != nil {
			t.Fatal(e)
		}
	}
	for _, x := range []struct{ name, ws string }{{"agent", "shell"}, {"restricted", "restricted"}} {
		if _, e = s.NewClient(engine.Admin, x.name, x.ws); e != nil {
			t.Fatal(e)
		}
	}
	agent := engine.Principal{Name: "agent", Workspace: "shell", Grants: engine.ClientGrants{AllowedNodes: []string{"local"}}}
	ctx := context.Background()
	call := func(p engine.Principal, name, raw string) (ToolReply, error) {
		return Local(s, p)(ctx, name, json.RawMessage(raw))
	}

	r, e := call(agent, "nodes", `{"action":"discover"}`)
	if e != nil || !strings.Contains(r.Text, "cua-driver") {
		t.Fatal(r, e)
	}
	views, ok := r.Structured["capabilities"].([]capabilityView)
	if !ok {
		t.Fatalf("unexpected capability discovery: %+v", r.Structured)
	}
	found := false
	for _, view := range views {
		if view.ID != "cua-driver" {
			continue
		}
		found = true
		if view.ProxyAllowed {
			t.Fatal("CUA proxy granted by default")
		}
	}
	if !found {
		t.Fatal("CUA missing from discovery")
	}
	if _, e = call(agent, "exec", `{"capability":"cua-driver","operation":"list_windows"}`); !errors.Is(e, engine.ErrDenied) {
		t.Fatal("unauthorized proxy", e)
	}

	if e = s.SetCapabilityGrant(engine.Admin, "agent", "cua-driver", "local", true); e != nil {
		t.Fatal(e)
	}

	// Dynamic tool catalog discovery filters deprecated ops while exposing full capabilities.
	desc, e := call(agent, "nodes", `{"action":"describe","node":"local","capability":"cua-driver"}`)
	if e != nil {
		t.Fatal(e)
	}
	if !strings.Contains(desc.Text, "run_steps") || !strings.Contains(desc.Text, "agent_display") || !strings.Contains(desc.Text, "kill_app") {
		t.Fatalf("expected unlocked operations in describe, got: %s", desc.Text)
	}
	if strings.Contains(desc.Text, "get_accessibility_tree") {
		t.Fatalf("deprecated operation leaked into describe: %s", desc.Text)
	}

	// Reject shell-option mixing and deprecated tools with effect=none.
	for _, bad := range []string{
		`{"capability":"cua-driver","operation":"list_windows","command":"echo test"}`,
		`{"capability":"cua-driver","operation":"get_accessibility_tree"}`,
	} {
		if _, err := call(agent, "exec", bad); err == nil || !strings.Contains(err.Error(), "effect=none") {
			t.Fatalf("expected effect=none rejection for %s, got %v", bad, err)
		}
	}

	// Password guard: redacts plaintext AXSecureTextField values on read and blocks plaintext writes by token or role.
	snap, e := call(agent, "exec", `{"capability":"cua-driver","operation":"get_window_state","arguments":{"pid":10,"window_id":1}}`)
	if e != nil {
		t.Fatal(e)
	}
	if strings.Contains(snap.Text, "topsecret123") || !strings.Contains(snap.Text, "[REDACTED]") {
		t.Fatalf("expected password value redaction, got: %s", snap.Text)
	}
	for _, pwWrite := range []string{
		`{"capability":"cua-driver","operation":"set_value","arguments":{"element_token":"s00000042:7","value":"hunter2"}}`,
		`{"capability":"cua-driver","operation":"type_text","arguments":{"element_token":"s00000042:7","text":"hunter2"}}`,
		`{"capability":"cua-driver","operation":"run_steps","arguments":{"steps":[{"set_value":{"role":"AXSecureTextField","name":"Password","value":"hunter2"}}]}}`,
	} {
		if _, err := call(agent, "exec", pwWrite); err == nil || !strings.Contains(err.Error(), "password") || !strings.Contains(err.Error(), "effect=none") {
			t.Fatalf("expected password guard rejection for %s, got %v", pwWrite, err)
		}
	}
	// Non-password token write succeeds, including foreground delivery.
	okWrite, e := call(agent, "exec", `{"capability":"cua-driver","operation":"type_text","arguments":{"element_token":"s00000042:3","text":"ciro","delivery_mode":"foreground"}}`)
	if e != nil || okWrite.IsError {
		t.Fatalf("expected non-password foreground write to succeed: %v %+v", e, okWrite)
	}

	// Async mcp_jobs yield + io continuation + RequestID idempotency deduplication.
	slowRaw := `{"capability":"cua-driver","operation":"run_steps","request_id":"req-batch-1","wait_ms":20,"arguments":{"delay_ms":180,"steps":[{"click":{"role":"button","name":"Save"}}],"observe":{}}}`
	y1, e := call(agent, "exec", slowRaw)
	if e != nil {
		t.Fatal(e)
	}
	jobID, _ := y1.Structured["job"].(string)
	if !strings.HasPrefix(jobID, "mcpjob-") || y1.Structured["state"] != "running" {
		t.Fatalf("expected running mcpjob yield, got: %+v", y1)
	}
	// Replay with identical request_id must return the exact same job without duplicate invocation.
	y2, e := call(agent, "exec", slowRaw)
	if e != nil || y2.Structured["job"] != jobID {
		t.Fatalf("expected idempotent job reuse (%s), got %v %+v", jobID, e, y2)
	}
	done, e := call(agent, "io", `{"id":"`+jobID+`","wait_ms":2000}`)
	if e != nil || done.IsError || !strings.Contains(done.Text, "steps_ran") {
		t.Fatalf("expected completed io read, got %v %+v", e, done)
	}

	// Virtual display lifecycle: create attaches session & tracks display; revoking grant cleans it up automatically.
	vd, e := call(agent, "exec", `{"capability":"cua-driver","operation":"agent_display","arguments":{"action":"create"}}`)
	if e != nil || vd.IsError {
		t.Fatalf("agent_display create failed: %v %+v", e, vd)
	}
	if len(ActiveVirtualDisplays()) != 1 || ActiveVirtualDisplays()[0].DisplayID != 77 {
		t.Fatalf("expected tracked virtual display 77, got %+v", ActiveVirtualDisplays())
	}

	adminTok, _ := s.AdminToken()
	h := httptest.NewServer(Server{Store: s, AdminToken: adminTok}.Handler())
	defer h.Close()

	// Revoke grant via HTTP API -> must auto-clean virtual display 77.
	req, _ := http.NewRequest(http.MethodPut, h.URL+"/api/v1/capabilities/grant", bytes.NewReader([]byte(`{"actor":"agent","node":"local","enabled":false}`)))
	req.Header.Set("Authorization", "Bearer "+adminTok)
	resp, e := http.DefaultClient.Do(req)
	if e != nil || resp.StatusCode != 200 {
		t.Fatalf("revoke grant HTTP failed: %v %v", e, resp)
	}
	resp.Body.Close()
	if len(ActiveVirtualDisplays()) != 0 {
		t.Fatalf("expected virtual display cleaned up on grant revoke, remaining: %+v", ActiveVirtualDisplays())
	}
	logBytes, _ := os.ReadFile(logPath)
	if !strings.Contains(string(logBytes), `"cli": "agent_display"`) {
		t.Fatalf("expected CLI agent_display remove on cleanup, log:\n%s", string(logBytes))
	}
	native := ToolReply{Native: &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: "AX"}, &mcp.ImageContent{Data: []byte{1, 2, 3}, MIMEType: "image/png"}}}}
	raw, e := json.Marshal(native)
	if e != nil {
		t.Fatal(e)
	}
	var decoded ToolReply
	if e = json.Unmarshal(raw, &decoded); e != nil {
		t.Fatal(e)
	}
	if got, ok := decoded.MCPResult().Content[1].(*mcp.ImageContent); !ok || len(got.Data) != 3 {
		t.Fatal("native image lost")
	}
}

func TestRemoteNodeCuaPassthrough(t *testing.T) {
	installMockCuaBinary(t)

	// Remote Mac daemon
	remoteStore, err := engine.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer remoteStore.Close()
	remoteAdmin, _ := remoteStore.AdminToken()
	remoteSrv := httptest.NewServer(Server{Store: remoteStore, AdminToken: remoteAdmin}.Handler())
	defer remoteSrv.Close()

	// Local gateway forwarding to remote-mac
	localStore, err := engine.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer localStore.Close()
	if _, err := localStore.AddWorkspace(engine.Admin, engine.Workspace{Name: "ws", Root: t.TempDir()}); err != nil {
		t.Fatal(err)
	}
	if _, err := localStore.AddNode(engine.Admin, engine.NodeCreate{
		Name:  "remote-mac",
		URL:   remoteSrv.URL,
		Token: remoteAdmin,
		Mode:  "direct",
	}); err != nil {
		t.Fatal(err)
	}
	if err := localStore.SetCapabilityBinding(engine.Admin, "cua-driver", "remote-mac", true); err != nil {
		t.Fatal(err)
	}
	if _, err := localStore.NewClientWithGrants(engine.Admin, "worker", "ws", engine.ClientGrants{
		AllowedNodes: []string{"remote-mac"},
	}); err != nil {
		t.Fatal(err)
	}
	if err := localStore.SetCapabilityGrant(engine.Admin, "worker", "cua-driver", "remote-mac", true); err != nil {
		t.Fatal(err)
	}

	worker := engine.Principal{Name: "worker", Workspace: "ws", Grants: engine.ClientGrants{AllowedNodes: []string{"remote-mac"}}}
	ctx := context.Background()

	desc, err := Local(localStore, worker)(ctx, "nodes", json.RawMessage(`{"action":"describe","node":"remote-mac","capability":"cua-driver"}`))
	if err != nil || !strings.Contains(desc.Text, "node=remote-mac") || !strings.Contains(desc.Text, "run_steps") {
		t.Fatalf("remote describe failed: %v %+v", err, desc)
	}

	rep, err := Local(localStore, worker)(ctx, "exec", json.RawMessage(`{"node":"remote-mac","capability":"cua-driver","operation":"run_steps","request_id":"rem-1","arguments":{"steps":[{"click":{"role":"button","name":"OK"}}],"observe":{}}}`))
	if err != nil || rep.IsError || !strings.Contains(rep.Text, "node=remote-mac") || !strings.Contains(rep.Text, "steps_ran") {
		t.Fatalf("remote run_steps failed: %v %+v", err, rep)
	}
}

func TestLiveCuaCapability(t *testing.T) {
	if os.Getenv("MAGTERM_TEST_CUA") != "1" {
		t.Skip("opt-in local driver test")
	}
	_ = os.Unsetenv("MAGTERM_CUA_BIN")
	if resolveCuaBinary() == "" {
		t.Fatal("Cua Driver unavailable")
	}
	s, e := engine.Open(t.TempDir())
	if e != nil {
		t.Fatal(e)
	}
	defer s.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 25*time.Second)
	defer cancel()

	// 1. Dynamic full catalog + schema describe
	descAll, e := Local(s, engine.Admin)(ctx, "nodes", json.RawMessage(`{"action":"describe","node":"local","capability":"cua-driver"}`))
	if e != nil || !strings.Contains(descAll.Text, "run_steps") || !strings.Contains(descAll.Text, "agent_display") {
		t.Fatalf("live catalog describe failed: %v %+v", e, descAll)
	}
	descOne, e := Local(s, engine.Admin)(ctx, "nodes", json.RawMessage(`{"action":"describe","node":"local","capability":"cua-driver","operation":"run_steps"}`))
	if e != nil || descOne.Structured["broker_schema"] == nil {
		t.Fatalf("live run_steps schema missing: %v %+v", e, descOne)
	}

	// 2. Idempotent list_windows via StartMCPJob
	for i := 0; i < 2; i++ {
		r, e := Local(s, engine.Admin)(ctx, "exec", json.RawMessage(`{"node":"local","capability":"cua-driver","operation":"list_windows","request_id":"live-lw-1","arguments":{"on_screen_only":true}}`))
		if e != nil || r.IsError || r.Native == nil || len(r.Native.Content) == 0 {
			t.Fatalf("proxy call %d: %v %+v", i, e, r)
		}
	}
	views := s.CapabilityRuntime.Snapshot()
	if len(views) != 1 || views[0].Resource != "cua-driver" || views[0].State != "idle" || views[0].Protocol == "" {
		t.Fatal("CUA runtime diagnostics missing", views)
	}

	// 3. Real macOS virtual display create + remove lifecycle
	vdCreate, e := Local(s, engine.Admin)(ctx, "exec", json.RawMessage(`{"node":"local","capability":"cua-driver","operation":"agent_display","arguments":{"action":"create","width":1280,"height":800,"name":"Magterm P0 Test"}}`))
	if e != nil || vdCreate.IsError {
		t.Fatalf("live agent_display create failed: %v %+v", e, vdCreate)
	}
	active := ActiveVirtualDisplays()
	if len(active) == 0 {
		t.Fatalf("expected active virtual display tracked, response was: %s", vdCreate.Text)
	}
	dispID := active[0].DisplayID
	rmRaw, _ := json.Marshal(map[string]any{
		"node":       "local",
		"capability": "cua-driver",
		"operation":  "agent_display",
		"arguments":  map[string]any{"action": "remove", "display_id": dispID},
	})
	vdRm, e := Local(s, engine.Admin)(ctx, "exec", rmRaw)
	if e != nil || vdRm.IsError || len(ActiveVirtualDisplays()) != 0 {
		t.Fatalf("live agent_display remove failed: %v %+v active=%+v", e, vdRm, ActiveVirtualDisplays())
	}
}
