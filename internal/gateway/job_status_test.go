package gateway

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"magterm/internal/engine"
)

func assertJobStatusOnly(t *testing.T, s *engine.Store, node, workspace string) {
	t.Helper()
	d := Local(s, engine.Admin)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	call := func(name string, args map[string]any) ToolReply {
		t.Helper()
		args["node"] = node
		b, _ := json.Marshal(args)
		r, e := d(ctx, name, b)
		if e != nil || r.IsError {
			t.Fatalf("%s: %v %s", name, e, r.Text)
		}
		return r
	}
	r := call("exec", map[string]any{"workspace": workspace, "command": "printf AX_FIRST; sleep 0.35; printf AX_LAST; exit 7", "yield_ms": 0})
	id := extractMutualJobID(r.Text)
	if id == "" {
		t.Fatal(r.Text)
	}
	// A status read never signals or advances the output cursor.
	b, _ := json.Marshal(map[string]any{"node": node, "id": id, "stream": "status", "signal": "SIGTERM"})
	invalid, e := d(ctx, "io", b)
	if e == nil && !invalid.IsError {
		t.Fatal("status accepted signal", invalid.Text)
	}
	start := time.Now()
	r = call("io", map[string]any{"id": id, "stream": "status"})
	if time.Since(start) > 300*time.Millisecond || strings.Contains(r.Text, "AX_FIRST") || !strings.Contains(r.Text, "output=not_read") {
		t.Fatal(r.Text)
	}
	r = call("io", map[string]any{"id": id, "stream": "status", "yield_ms": 2000})
	if !strings.Contains(r.Text, "state=failed") || !strings.Contains(r.Text, "exit=7") || strings.Contains(r.Text, "AX_LAST") {
		t.Fatal(r.Text)
	}
	if node == "local" {
		want := "[magterm.control] read_failure=io(id=\"" + id + "\")"
		if !strings.Contains(r.Text, want) {
			t.Fatalf("failure status missing direct tail read %q: %s", want, r.Text)
		}
		tail := call("io", map[string]any{"id": id})
		if !strings.Contains(tail.Text, "AX_LAST") {
			t.Fatal("direct failure read did not return the log tail", tail.Text)
		}
	}
	r = call("io", map[string]any{"id": id, "cursor": 0, "yield_ms": 0})
	if !strings.Contains(r.Text, "AX_FIRSTAX_LAST") {
		t.Fatal("status consumed output", r.Text)
	}
}
func TestJobStatusLocalAndPoly(t *testing.T) {
	// This fixture owns its store, listeners and child processes.
	t.Parallel()
	t.Run("local", func(t *testing.T) {
		s, e := engine.Open(t.TempDir())
		if e != nil {
			t.Fatal(e)
		}
		defer s.Close()
		if _, e = s.AddWorkspace(engine.Admin, engine.Workspace{Name: "work", Root: t.TempDir()}); e != nil {
			t.Fatal(e)
		}
		assertJobStatusOnly(t, s, "local", "work")
	})
	for _, kind := range []string{"python_cmd", "node_cmd"} {
		t.Run(kind, func(t *testing.T) {
			s, node, cleanup := startMutualPolyAgent(t, kind)
			defer cleanup()
			assertJobStatusOnly(t, s, node, "remote")
		})
	}
}
func TestJobStatusRPCDoesNotConsumeResult(t *testing.T) {
	s, e := engine.Open(t.TempDir())
	if e != nil {
		t.Fatal(e)
	}
	defer s.Close()
	ctx := context.Background()
	j, _, _, e := s.StartHumanAsk(engine.Admin, engine.HumanAskSpec{Node: "local", Kind: "ask", Prompt: "private question", AllowInput: true, TTLS: 60})
	if e != nil {
		t.Fatal(e)
	}
	d := Local(s, engine.Admin)
	raw, _ := json.Marshal(map[string]any{"id": j.ID, "stream": "status"})
	r, e := d(ctx, "io", raw)
	if e != nil || !strings.Contains(r.Text, "state=waiting_for_human") || strings.Contains(r.Text, "private question") {
		t.Fatal(r.Text, e)
	}
	if _, won, e := ResolveHumanAsk(s, j.ID, true, "private reply", "console"); e != nil || !won {
		t.Fatal(won, e)
	}
	r, e = d(ctx, "io", raw)
	if e != nil || !strings.Contains(r.Text, "state=succeeded") || strings.Contains(r.Text, "private reply") {
		t.Fatal(r.Text, e)
	}
	ordinary, _ := json.Marshal(map[string]any{"id": j.ID, "cursor": 0, "yield_ms": 0})
	r, e = d(ctx, "io", ordinary)
	if e != nil || !strings.Contains(r.Text, "private reply") {
		t.Fatal("RPC result not recovered", r.Text, e)
	}
}

func TestJobStatusLegacyReplyFailsClosed(t *testing.T) {
	if _, err := checkRemoteStatusReply(ToolReply{Text: "state=running id=legacy\nold endpoint stdout output=not_read"}); engine.ErrorEffect(err) != engine.EffectNone {
		t.Fatalf("legacy output misclassified: %v", err)
	}
	want := ToolReply{Text: "state=succeeded exit=0 id=modern output=not_read", Effect: engine.EffectNone}
	if got, err := checkRemoteStatusReply(want); err != nil || got.Text != want.Text {
		t.Fatalf("modern status rejected: %+v %v", got, err)
	}
	if err := validateStatusIO(IOArgs{Stream: "status", Signal: "SIGTERM"}); engine.ErrorEffect(err) != engine.EffectNone {
		t.Fatalf("mutating status not rejected: %v", err)
	}
}
