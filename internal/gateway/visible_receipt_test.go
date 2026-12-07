package gateway

import (
	"context"
	"encoding/json"
	"magterm/internal/engine"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

func TestVisibleReceiptRequiresCapability(t *testing.T) {
	for _, act := range []string{"visible", "wait-input"} {
		if _, e := verifyVisibleReceipt(ToolReply{Text: "no active sessions"}, act); e == nil {
			t.Fatal("legacy response accepted")
		}
	}
	if _, e := verifyVisibleReceipt(ToolReply{Structured: map[string]any{"visible_session_v1": true}}, "visible"); e != nil {
		t.Fatal(e)
	}
}

func TestContinuousInteractionReceipt(t *testing.T) {
	old := ToolReply{Structured: map[string]any{"visible_wait_v1": true}}
	if _, e := verifyVisibleReceipt(old, "wait-input"); e == nil {
		t.Fatal("one-shot wait accepted")
	}
	if _, e := verifyInteractionReceipt(old); e == nil {
		t.Fatal("old endpoint accepted as interaction")
	}
	v := ToolReply{Structured: map[string]any{"visible_interaction_v1": true, "stream": "interaction"}, Text: "state=running id=abc node=win"}
	if rep, e := verifyVisibleReceipt(v, "wait-input"); e != nil {
		t.Fatal(e)
	} else if !strings.Contains(rep.Text, "continue io using next_cursor") || !strings.Contains(rep.Text, "AI chooses its own wait budget") || !strings.Contains(rep.Text, "No automatic host wake") {
		t.Fatal("missing live assistance contract", rep.Text)
	}
	if _, e := verifyInteractionReceipt(v); e != nil {
		t.Fatal(e)
	}
	if got := axResumeIO(v, "abc", 12, true); got != `io(node="win",id="abc",stream="interaction",cursor=12)` {
		t.Fatal(got)
	}
}

func TestLiveIOHintEveryRead(t *testing.T) {
	for _, state := range []bool{true, false} {
		r := ToolReply{Text: "state=running id=abc stream=interaction next_cursor=92 node=win", Structured: map[string]any{"visible_interaction_v1": true, "stream": "interaction", "wait_armed": state}}
		got, e := verifyInteractionReceipt(r)
		if e != nil {
			t.Fatal(e)
		}
		if state && (got.Structured["io_required"] != true || got.Structured["resume_io"] != `io(node="win",id="abc",stream="interaction",cursor=92,yield_ms=30000)` || !strings.Contains(got.Text, "No IO = background reception")) {
			t.Fatal(got)
		}
		if !state && got.Structured["io_required"] == true {
			t.Fatal("ended read asks to resume")
		}
	}
}

func TestLiveIOReminderAcrossOtherTools(t *testing.T) {
	s := &engine.Store{}
	p := engine.Principal{Name: "actor"}
	opened := ToolReply{Text: "session=abc state=running", Structured: map[string]any{"visible_interaction_v1": true, "wait_armed": true, "session": "abc"}}
	observeLiveAssistance(s, p, "worker", "win", "session", []byte(`{"action":"wait-input"}`), &opened)
	run := func(worker string) ToolReply {
		r := ToolReply{Text: "done"}
		observeLiveAssistance(s, p, worker, "local", "exec", []byte(`{}`), &r)
		return r
	}
	if !strings.Contains(run("worker").Text, "live assistance has no pending IO") || strings.Contains(run("other").Text, "live assistance") {
		t.Fatal("scope or missing reminder")
	}
	// A host may render only structuredContent. Generated IO reminder
	// metadata must not hide stdout, process exit or the continuation.
	exit := 0
	rep := ToolReply{Text: "stdout sentinel", ProcessExit: &exit}
	observeLiveAssistance(s, p, "worker", "local", "exec", []byte(`{}`), &rep)
	// HTTP gateway forwarding preserves provenance.
	raw, e := json.Marshal(rep)
	if e != nil {
		t.Fatal(e)
	}
	var forwarded ToolReply
	if e = json.Unmarshal(raw, &forwarded); e != nil {
		t.Fatal(e)
	}
	wire := forwarded.MCPResult()
	st := wire.StructuredContent.(map[string]any)
	if st["text"] != rep.Text || st["process_exit"] != 0 || st["live_io_pending"] == nil {
		t.Fatal(st)
	}
	if _, ok := rep.Structured["text"]; ok {
		t.Fatal("conversion mutated original")
	}
	typed := ToolReply{Text: "typed fallback", ProcessExit: &exit, Structured: map[string]any{"text": "business value", "id": "1"}}
	observeLiveAssistance(s, p, "worker", "local", "exec", []byte(`{}`), &typed)
	if got := typed.MCPResult().StructuredContent.(map[string]any); got["text"] != "business value" || got["process_exit"] != nil {
		t.Fatal(got)
	}
	done := s.BeginLiveIO("actor", "worker", "win", "abc")
	if strings.Contains(run("worker").Text, "live assistance") {
		t.Fatal("read already pending")
	}
	done()
	if !strings.Contains(run("worker").Text, "live assistance") {
		t.Fatal("reader ended without reminder")
	}
	closeRep := ToolReply{Text: "closed"}
	observeLiveAssistance(s, p, "worker", "win", "session", []byte(`{"action":"close","id":"abc"}`), &closeRep)
	if strings.Contains(run("worker").Text, "live assistance") {
		t.Fatal("closed session reminder")
	}
}

func TestLiveIOTransportLimitDoesNotChangeRound(t *testing.T) {
	raw := json.RawMessage(`{"id":"abc","stream":"interaction","yield_ms":60000}`)
	got := LimitInteractionTransport("io", raw, 18000)
	if interactionTransport(got) != 18000 {
		t.Fatal(string(got))
	}
	var v IOArgs
	if e := json.Unmarshal(got, &v); e != nil || v.YieldMs == nil || *v.YieldMs != 60000 {
		t.Fatal(v, e)
	}
	if string(LimitInteractionTransport("exec", raw, 18000)) != string(raw) {
		t.Fatal("ordinary execution changed")
	}
	if interactionTransport(LimitInteractionTransport("io", got, 30000)) != 18000 {
		t.Fatal("nested transport widened")
	}
}

func TestLiveIOClearedOnTaskTerminationAndSignalReply(t *testing.T) {
	s := &engine.Store{}
	p := engine.Principal{Name: "actor"}
	opened := ToolReply{Text: "session=abc state=running", Structured: map[string]any{"visible_interaction_v1": true, "wait_armed": true, "session": "abc"}}
	observeLiveAssistance(s, p, "worker", "local", "session", []byte(`{"action":"wait-input"}`), &opened)
	if len(s.PendingLiveIO("actor", "worker")) != 1 {
		t.Fatal("expected pending live IO")
	}
	s.ClearLiveIOForTask("local", "abc")
	if len(s.PendingLiveIO("actor", "worker")) != 0 {
		t.Fatal("ClearLiveIOForTask did not clear local task reminder")
	}

	openedWin := ToolReply{Text: "session=xyz state=running node=win", Structured: map[string]any{"visible_interaction_v1": true, "wait_armed": true, "session": "xyz"}}
	observeLiveAssistance(s, p, "worker", "win", "session", []byte(`{"action":"wait-input"}`), &openedWin)
	cancelledRep := ToolReply{Text: "state=cancelled exit=-1 id=xyz node=win"}
	observeLiveAssistance(s, p, "worker", "win", "io", []byte(`{"id":"xyz","signal":"SIGKILL"}`), &cancelledRep)
	if len(s.PendingLiveIO("actor", "worker")) != 0 {
		t.Fatal("terminal io reply did not clear remote live IO reminder")
	}
}

func TestRemoteWaitInputSkipsRedundantHealthzPreflight(t *testing.T) {
	var healthCalls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/healthz" {
			healthCalls.Add(1)
			_ = json.NewEncoder(w).Encode(map[string]any{"status": "ok", "visible_terminal_v1": true})
			return
		}
		http.NotFound(w, r)
	}))
	defer srv.Close()

	rem := NewRemote(srv.URL, "fixture-token")
	relayNode := engine.Node{Name: "win", Mode: "relay"}
	if err := precheckRemoteVisibleOpen(context.Background(), rem, relayNode, "visible"); err != nil {
		t.Fatal(err)
	}
	if healthCalls.Load() != 1 {
		t.Fatalf("expected 1 /healthz preflight when opening visible session, got %d", healthCalls.Load())
	}
	if err := precheckRemoteVisibleOpen(context.Background(), rem, relayNode, "wait-input"); err != nil {
		t.Fatal(err)
	}
	if healthCalls.Load() != 1 {
		t.Fatalf("expected 0 extra /healthz roundtrips on wait-input, got total %d", healthCalls.Load())
	}
	mapped := normalizeRemoteVisibleDispatchError(engine.WithEffect(http.ErrNotSupported, engine.EffectNone), "wait-input")
	if mapped == nil {
		t.Fatal("expected non-nil error")
	}
	legacyErr := normalizeRemoteVisibleDispatchError(engine.WithEffect(&osErrorString{"unknown session action"}, engine.EffectNone), "wait-input")
	if legacyErr == nil || !strings.Contains(legacyErr.Error(), "请升级受控端") || engine.ErrorEffect(legacyErr) != engine.EffectNone {
		t.Fatalf("unexpected normalized legacy error: %v (effect=%s)", legacyErr, engine.ErrorEffect(legacyErr))
	}
}

type osErrorString struct{ s string }

func (e *osErrorString) Error() string { return e.s }
