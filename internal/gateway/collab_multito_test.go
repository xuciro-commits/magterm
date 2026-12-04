package gateway

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"magterm/internal/engine"
)

func TestMultiRecipientGatewayContract(t *testing.T) {
	s, _ := openCollabTestEnv(t)
	a, b, c := reliabilityClient(t, s, "alice"), reliabilityClient(t, s, "bob"), reliabilityClient(t, s, "carol")
	for _, x := range []struct {
		p    engine.Principal
		name string
	}{{a, "alice"}, {b, "bob"}, {c, "carol"}} {
		reliabilityCall(t, Local(s, x.p), v2Context(x.name), "exec", map[string]any{"capability": "collab", "operation": "checkin", "arguments": map[string]any{"role": "fixture"}})
	}
	da, ca := Local(s, a), v2Context("alice")
	for _, q := range []string{"多人@", "多艾特", "multiple recipients"} {
		r := reliabilityCall(t, da, ca, "nodes", map[string]any{"action": "search", "kind": "help", "query": q})
		if !strings.Contains(r.Text, "collab.multito") {
			t.Fatal(q, r.Text)
		}
	}
	r := reliabilityCall(t, da, ca, "nodes", map[string]any{"action": "inspect", "id": "collab.multito"})
	if !strings.Contains(r.Text, "to_workers") {
		t.Fatal(r.Text)
	}
	call := func(ids []string) ToolReply {
		return reliabilityCall(t, da, ca, "exec", map[string]any{"capability": "collab", "operation": "send", "request_id": "multito-fixture", "arguments": map[string]any{"to_workers": ids, "kind": "task", "body": "FIXTURE_MULTI"}})
	}
	r = call([]string{"carol#1", "bob#1"})
	receipts, ok := r.Structured["recipients"].([]engine.CollabRecipientReceipt)
	if !ok || len(receipts) != 2 || receipts[0].MessageID == receipts[1].MessageID || !strings.Contains(r.Text, "recipients=2") {
		t.Fatal(r)
	}
	r2 := call([]string{"bob#1", "carol#1", "bob#1"})
	reused, ok := r2.Structured["recipients"].([]engine.CollabRecipientReceipt)
	if !ok || len(reused) != 2 || r2.Structured["state"] != "reused" || reused[0].MessageID != receipts[0].MessageID || reused[1].MessageID != receipts[1].MessageID {
		t.Fatal(r2)
	}
	for _, raw := range []string{
		`{"capability":"collab","operation":"send","arguments":{"to_workers":[],"to":"*","body":"NEVER"}}`,
		`{"capability":"collab","operation":"send","arguments":{"to_workers":[],"body":"NEVER"}}`,
		`{"capability":"collab","operation":"send","arguments":{"to_workers":"bob#1","body":"NEVER"}}`,
		`{"capability":"collab","operation":"send","arguments":{"to_workers":["bob#1","missing#1"],"body":"NEVER"}}`,
		`{"capability":"collab","operation":"reply","arguments":{"to_workers":["bob#1"],"reply_to":"cm_missing","body":"NEVER"}}`,
	} {
		if _, e := da(ca, "exec", json.RawMessage(raw)); e == nil || engine.ErrorEffect(e) != engine.EffectNone {
			t.Fatalf("invalid send accepted %s %v", raw, e)
		}
	}
	var n int
	if e := s.DB.QueryRow("SELECT COUNT(*) FROM collab_messages WHERE body='NEVER'").Scan(&n); e != nil || n != 0 {
		t.Fatal(n, e)
	}
	for _, x := range []struct {
		p    engine.Principal
		name string
	}{{b, "bob"}, {c, "carol"}} {
		d, ctx := Local(s, x.p), v2Context(x.name)
		msg := reliabilityCall(t, d, ctx, "exec", map[string]any{"capability": "collab", "operation": "inbox"})
		if !strings.Contains(msg.Text, "FIXTURE_MULTI") {
			t.Fatal(msg.Text)
		}
	}
	admin, e := s.AdminToken()
	if e != nil {
		t.Fatal(e)
	}
	h := Server{Store: s, AdminToken: admin}.Handler()
	req := httptest.NewRequest("POST", "http://127.0.0.1:18780/api/v1/collab/send", strings.NewReader(`{"to_workers":["bob#1","carol#1"],"kind":"steer","body":"OWNER_MULTI","request_id":"owner-multi"}`))
	req.Header.Set("Authorization", "Bearer "+admin)
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatal(w.Code, w.Body.String())
	}
	var result struct {
		Recipients []engine.CollabRecipientReceipt `json:"recipients"`
	}
	if e := json.Unmarshal(w.Body.Bytes(), &result); e != nil || len(result.Recipients) != 2 {
		t.Fatal(e, w.Body.String())
	}
}
