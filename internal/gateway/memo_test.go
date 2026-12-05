package gateway

import (
	"encoding/json"
	"errors"
	"net/http/httptest"
	"strings"
	"testing"

	"magterm/internal/engine"
)

func TestMemoDynamicDispatchAndOwnerHTTP(t *testing.T) {
	s, ws := openCollabTestEnv(t)
	p := reliabilityClient(t, s, "memoagent")
	d, ctx := Local(s, p), v2Context("memoagent")
	call := func(op string, args map[string]any) ToolReply {
		t.Helper()
		return reliabilityCall(t, d, ctx, "exec", map[string]any{"capability": "memo", "operation": op, "arguments": args})
	}
	v := call("list", map[string]any{})
	if !strings.Contains(v.Text, `"items":[]`) {
		t.Fatal(v.Text)
	}
	var n int
	if e := s.DB.QueryRow("SELECT COUNT(*) FROM collab_workers WHERE actor=?", "memoagent").Scan(&n); e != nil || n != 0 {
		t.Fatal(n, e)
	}
	discovery := reliabilityCall(t, d, ctx, "nodes", map[string]any{"action": "search", "query": "随身备忘", "kind": "help"})
	if !strings.Contains(discovery.Text, "memo.add") {
		t.Fatal(discovery.Text)
	}
	help := reliabilityCall(t, d, ctx, "nodes", map[string]any{"action": "inspect", "id": "memo.add"})
	if !strings.Contains(help.Text, "request_id") {
		t.Fatal(help.Text)
	}
	reliabilityCall(t, d, ctx, "exec", map[string]any{"command": "true", "cwd": ws, "task": "memo fixture"})
	m, _, e := s.SendCollabMessage(engine.Admin, "owner", engine.CollabSendSpec{To: "memoagent#1", Kind: "steer", Body: "DO_NOT_CONSUME_MEMO"})
	if e != nil {
		t.Fatal(e)
	}
	a := map[string]any{"request_id": "memo-runner-real-case", "title": "CI runner busy", "kind": "ops", "body": "full context unique marker", "node": "local"}
	created := call("add", a)
	id := created.Structured["result"].(map[string]any)["memo"].(engine.Memo).ID
	if id == "" || !strings.Contains(created.Text, `"source_worker":"memoagent#1"`) {
		t.Fatal(created.Text)
	}
	retry := call("add", a)
	if !strings.Contains(retry.Text, `"reused":true`) || !strings.Contains(retry.Text, id) {
		t.Fatal(retry.Text)
	}
	v = call("list", map[string]any{"query": "full context unique marker"})
	if !strings.Contains(v.Text, id) || strings.Contains(v.Text, "full context unique marker") {
		t.Fatal(v.Text)
	}
	v = call("get", map[string]any{"id": id})
	if !strings.Contains(v.Text, "full context unique marker") || v.Effect != engine.EffectNone {
		t.Fatal(v.Text)
	}
	// A host that echoes its conversation handle on every call must still
	// be able to read the actor/workspace-scoped memo. No mailbox claim.
	withHandle := reliabilityCall(t, d, ctx, "exec", map[string]any{"capability": "memo", "operation": "list", "handle": "ch_unused_identity_hint", "arguments": map[string]any{"query": "full context unique marker"}})
	if !strings.Contains(withHandle.Text, id) {
		t.Fatal(withHandle.Text)
	}
	for _, op := range memoOperations {
		help := reliabilityCall(t, d, ctx, "nodes", map[string]any{"action": "inspect", "id": op.help.key})
		if help.Structured["read_only"] != op.readOnly || help.Structured["input_schema"] == nil {
			t.Fatalf("memo operation not projected from registry: %s", op.help.key)
		}
	}
	if reliabilityState(t, s, m.ID).State != "queued" {
		t.Fatal("memo consumed collaboration mail")
	}
	for _, raw := range []string{
		`{"capability":"memo","operation":"add","command":"true","arguments":{"title":"should fail"}}`,
		`{"capability":"memo","operation":"add","arguments":{"title":"should fail","author_actor":"owner"}}`,
		`{"capability":"memo","operation":"add","request_id":"a","arguments":{"request_id":"b","title":"should fail"}}`,
		`{"capability":"memo","operation":"delete","arguments":{"id":"` + id + `"}}`,
		`{"capability":"memo","operation":"list","ack_ids":["` + m.ID + `"]}`,
	} {
		if _, e = d(ctx, "exec", json.RawMessage(raw)); e == nil || engine.ErrorEffect(e) != engine.EffectNone {
			t.Fatal("invalid memo accepted", raw, e)
		}
	}
	tok, e := s.AdminToken()
	if e != nil {
		t.Fatal(e)
	}
	handler := Server{Store: s, AdminToken: tok}.Handler()
	httpCall := func(method, path, token, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, "http://127.0.0.1:18780"+path, strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Content-Type", "application/json")
		out := httptest.NewRecorder()
		handler.ServeHTTP(out, req)
		return out
	}
	if r := httpCall("GET", "/api/v1/memos", "invalid", ""); r.Code != 401 {
		t.Fatal(r.Code, r.Body.String())
	}
	otherTok, e := s.NewClientWithGrants(engine.Admin, "memoother", "main", engine.DefaultClientGrants())
	if e != nil {
		t.Fatal(e)
	}
	if r := httpCall("GET", "/api/v1/memos", otherTok, ""); r.Code != 403 {
		t.Fatal(r.Code, r.Body.String())
	}
	if r := httpCall("GET", "/api/v1/memos?status=active", tok, ""); r.Code != 200 || !strings.Contains(r.Body.String(), id) || r.Header().Get("Cache-Control") != "no-store" {
		t.Fatal(r.Code, r.Body.String())
	}
	if r := httpCall("PATCH", "/api/v1/memos/"+id, tok, `{"status":"triaged"}`); r.Code != 200 || !strings.Contains(r.Body.String(), `"status":"triaged"`) {
		t.Fatal(r.Code, r.Body.String())
	}
	v = call("done", map[string]any{"id": id, "resolution": "verified"})
	if !strings.Contains(v.Text, `"status":"done"`) || !strings.Contains(v.Text, `"resolution":"verified"`) {
		t.Fatal(v.Text)
	}
	if r := httpCall("GET", "/api/v1/memos?status=done", tok, ""); r.Code != 200 || !strings.Contains(r.Body.String(), id) {
		t.Fatal(r.Code, r.Body.String())
	}
	if r := httpCall("GET", "/api/v1/memos?status=active", tok, ""); r.Code != 200 || strings.Contains(r.Body.String(), id) {
		t.Fatal(r.Code, r.Body.String())
	}
	if r := httpCall("POST", "/api/v1/memos", tok, `{"title":"owner memo","author_source":"fake"}`); r.Code != 400 {
		t.Fatal(r.Code, r.Body.String())
	}
	if _, e = d(ctx, "exec", json.RawMessage(`{"capability":"memo","operation":"get","arguments":{"id":"missing"}}`)); !errors.Is(e, engine.ErrNotFound) {
		t.Fatal(e)
	}
}
