package gateway

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"magterm/internal/engine"
)

func TestAXGatewayReadOnlySelfAndRejectedCatalog(t *testing.T) {
	s, _ := openCollabTestEnv(t)
	p := reliabilityClient(t, s, "axprobe")
	d := Local(s, p)
	ctx := v2Context("axprobe")
	_, err := d(ctx, "exec", json.RawMessage(`{"capability":"catalog","operation":"search","arguments":{"query":"wake"},"task":"SHOULD_NOT_REGISTER"}`))
	if err == nil || !strings.Contains(err.Error(), "checkin") || engine.ErrorEffect(err) != engine.EffectNone {
		t.Fatalf("unexpected rejection: %v", err)
	}
	var n int
	if e := s.DB.QueryRow("SELECT COUNT(*) FROM collab_workers WHERE actor=?", "axprobe").Scan(&n); e != nil || n != 0 {
		t.Fatalf("rejected call changed worker state: %d %v", n, e)
	}
	r := reliabilityCall(t, d, ctx, "nodes", map[string]any{"action": "inspect", "id": "self"})
	if !strings.Contains(r.Text, `"identity_state":"unresolved"`) {
		t.Fatal(r.Text)
	}
	reliabilityCall(t, d, ctx, "exec", map[string]any{"capability": "collab", "operation": "checkin", "arguments": map[string]any{"role": "self test"}})
	var before, after int64
	if e := s.DB.QueryRow("SELECT call_seq FROM collab_workers WHERE id=?", "axprobe#1").Scan(&before); e != nil {
		t.Fatal(e)
	}
	msg, _, e := s.SendCollabMessage(engine.Admin, "owner", engine.CollabSendSpec{To: "axprobe#1", Kind: "question", Body: "DO_NOT_CONSUME"})
	if e != nil {
		t.Fatal(e)
	}
	for _, x := range []struct {
		tool string
		args map[string]any
	}{
		{"nodes", map[string]any{"action": "inspect", "id": "self"}},
		{"exec", map[string]any{"capability": "collab", "operation": "self"}},
	} {
		r := reliabilityCall(t, d, ctx, x.tool, x.args)
		if !strings.Contains(r.Text, `"worker_id":"axprobe#1"`) || !strings.Contains(r.Text, `"unread_count":1`) || strings.Contains(r.Text, "DO_NOT_CONSUME") {
			t.Fatal(r.Text)
		}
	}
	if e := s.DB.QueryRow("SELECT call_seq FROM collab_workers WHERE id=?", "axprobe#1").Scan(&after); e != nil || before != after {
		t.Fatalf("self advanced call seq %d -> %d, %v", before, after, e)
	}
	if st := reliabilityState(t, s, msg.ID); st.State != "queued" {
		t.Fatal(st.State)
	}
	_, err = d(ctx, "exec", json.RawMessage(`{"capability":"collab","operation":"self","arguments":{"worker":"victim#1"}}`))
	if !errors.Is(err, engine.ErrDenied) {
		t.Fatalf("expected denied: %v", err)
	}
}
func TestAXGatewayWakeDiscoveryAndInspectRecovery(t *testing.T) {
	s, _ := openCollabTestEnv(t)
	p := reliabilityClient(t, s, "axprobe")
	d := Local(s, p)
	ctx := v2Context("axprobe")
	r := reliabilityCall(t, d, ctx, "nodes", map[string]any{"action": "search", "query": "wake", "kind": "help"})
	if !strings.Contains(r.Text, "collab.wake") {
		t.Fatal(r.Text)
	}
	_, e := d(ctx, "nodes", json.RawMessage(`{"action":"inspect","id":"nonexistent"}`))
	if !errors.Is(e, engine.ErrNotFound) || !strings.Contains(e.Error(), "exact returned result ID") {
		t.Fatalf("missing recovery: %v", e)
	}
}
func TestAXGatewayStructuredMailAndJobsHUD(t *testing.T) {
	s, ws := openCollabTestEnv(t)
	p := reliabilityClient(t, s, "axprobe")
	d := Local(s, p)
	ctx := v2Context("axprobe")
	reliabilityCall(t, d, ctx, "exec", map[string]any{"cwd": ws, "command": "true", "task": "probe"})
	m, _, e := s.SendCollabMessage(engine.Admin, "owner", engine.CollabSendSpec{To: "axprobe#1", Kind: "steer", Body: "OWNER_BODY_PROBE"})
	if e != nil {
		t.Fatal(e)
	}
	r := reliabilityCall(t, d, ctx, "exec", map[string]any{"capability": "collab", "operation": "board"})
	mail, ok := r.Structured["mail"].([]engine.CollabMessage)
	if !ok || len(mail) != 1 || mail[0].ID != m.ID || mail[0].Body != "OWNER_BODY_PROBE" {
		t.Fatalf("structured mail absent: %+v", r.Structured)
	}
	r = reliabilityCall(t, d, ctx, "exec", map[string]any{"cwd": ws, "command": "sleep 8", "background": true})
	id := extractHeaderToken(r.Text, "job=")
	if id == "" {
		t.Fatal(r.Text)
	}
	defer d(ctx, "io", json.RawMessage(`{"id":"`+id+`","signal":"SIGTERM","wait_ms":200}`))
	r = reliabilityCall(t, d, ctx, "jobs", map[string]any{"state": "active", "limit": 5})
	if !strings.Contains(r.Text, "bg_jobs=") || strings.Contains(r.Text, "job_yielded=") {
		t.Fatal(r.Text)
	}
}
