package gateway

import (
	"context"
	"encoding/json"
	"magterm/internal/engine"
	"strings"
	"testing"
)

func TestIdentityAdmissionLegacyRecoveryDoesNotAdopt(t *testing.T) {
	st, _ := openCollabTestEnv(t)
	p := reliabilityClient(t, st, "legacy-recovery")
	old, e := st.Start(p, engine.Spec{Workspace: "main", Command: "printf OLD_JOB"})
	if e != nil {
		t.Fatal(e)
	}
	if _, e = st.Wait(context.Background(), p, old.ID, 3000); e != nil {
		t.Fatal(e)
	}
	ctx := engine.WithCollabStatelessHTTP(context.Background())
	d := Local(st, p)
	r := reliabilityCall(t, d, ctx, "io", map[string]any{"id": old.ID, "cursor": 0})
	if !strings.Contains(r.Text, "OLD_JOB") || strings.Contains(r.Text, "worker=") {
		t.Fatal(r.Text)
	}
	r = reliabilityCall(t, d, ctx, "exec", map[string]any{"capability": "collab", "operation": "checkin", "arguments": map[string]any{"role": "resume"}})
	h := extractHeaderToken(r.Text, "handle=")
	r = reliabilityCall(t, d, ctx, "io", map[string]any{"id": old.ID, "cursor": 0, "handle": h})
	if !strings.Contains(r.Text, "OLD_JOB") {
		t.Fatal(r.Text)
	}
	var n int
	if e = st.DB.QueryRow("SELECT count(*) FROM collab_task_bindings WHERE task_id=?", old.ID).Scan(&n); e != nil || n != 0 {
		t.Fatal(n, e)
	}
	// An existing task handle cannot substitute for enrollment when writing.
	b, _ := json.Marshal(map[string]any{"id": old.ID, "stdin": "NEVER"})
	if _, e = d(ctx, "io", b); e == nil || engine.ErrorEffect(e) != engine.EffectNone {
		t.Fatal(e)
	}
	// A valid handle can be reused across a retry/reconnect without duplication.
	r = reliabilityCall(t, d, ctx, "exec", map[string]any{"capability": "collab", "operation": "checkin", "handle": h})
	if extractHeaderToken(r.Text, "handle=") != h {
		t.Fatal(r.Text)
	}
	if e = st.DB.QueryRow("SELECT count(*) FROM collab_workers WHERE actor=?", p.Name).Scan(&n); e != nil || n != 1 {
		t.Fatal(n, e)
	}
}

func TestIdentityAdmissionWithoutPeerPermission(t *testing.T) {
	st, _ := openCollabTestEnv(t)
	g := engine.DefaultClientGrants()
	g.DisallowCollab = true
	tok, e := st.NewClientWithGrants(engine.Admin, "isolated-identity", "main", g)
	if e != nil {
		t.Fatal(e)
	}
	p, e := st.Auth(tok, "")
	if e != nil {
		t.Fatal(e)
	}
	ctx := engine.WithCollabStatelessHTTP(context.Background())
	d := Local(st, p)
	r := reliabilityCall(t, d, ctx, "exec", map[string]any{"capability": "collab", "operation": "checkin", "arguments": map[string]any{"role": "solo work"}})
	h := extractHeaderToken(r.Text, "handle=")
	if h == "" {
		t.Fatal(r.Text)
	}
	r = reliabilityCall(t, d, ctx, "exec", map[string]any{"command": "printf SOLO_OK", "handle": h})
	if !strings.Contains(r.Text, "SOLO_OK") || strings.Contains(r.Text, "identity=unbound") {
		t.Fatal(r.Text)
	}
	b, _ := json.Marshal(map[string]any{"capability": "collab", "operation": "board", "handle": h})
	if _, e = d(ctx, "exec", b); e == nil {
		t.Fatal("registration enabled peer permission")
	}
}

func TestIdentityAdmissionIssueMemoWrites(t *testing.T) {
	st, _ := openCollabTestEnv(t)
	p := reliabilityClient(t, st, "write-identity")
	ctx := engine.WithCollabStatelessHTTP(context.Background())
	d := Local(st, p)
	for _, pair := range [][2]string{{"issue", "create"}, {"memo", "add"}} {
		b, _ := json.Marshal(map[string]any{"capability": pair[0], "operation": pair[1], "arguments": map[string]any{"title": "fixture", "body": "must enroll"}})
		if _, e := d(ctx, "exec", b); e == nil || !strings.Contains(e.Error(), "identity=unbound") || engine.ErrorEffect(e) != engine.EffectNone {
			t.Fatal(e)
		}
	}
	feedback := json.RawMessage(`{"capability":"feedback","operation":"submit","arguments":{"body":"must enroll"}}`)
	if _, e := d(ctx, "exec", feedback); e == nil || engine.ErrorEffect(e) != engine.EffectNone {
		t.Fatal(e)
	}
	var n int
	if e := st.DB.QueryRow("SELECT count(*) FROM memos").Scan(&n); e != nil || n != 0 {
		t.Fatal(n, e)
	}
	r := reliabilityCall(t, d, ctx, "exec", map[string]any{"capability": "collab", "operation": "checkin", "arguments": map[string]any{"role": "fixture"}})
	h := extractHeaderToken(r.Text, "handle=")
	for _, pair := range [][2]string{{"issue", "create"}, {"memo", "add"}} {
		reliabilityCall(t, d, ctx, "exec", map[string]any{"capability": pair[0], "operation": pair[1], "handle": h, "arguments": map[string]any{"title": pair[0], "body": "registered"}})
	}
	if e := st.DB.QueryRow("SELECT count(*) FROM memos").Scan(&n); e != nil || n != 2 {
		t.Fatal(n, e)
	}
}
