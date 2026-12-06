package endpoint

import (
	"context"
	"encoding/json"
	"magterm/internal/ptycore"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestVisibleInteractionRearmAndResume(t *testing.T) {
	r := NewRunner(t.TempDir())
	j := &ManagedJob{ID: "fixture", Actor: "alice", Visible: true, State: "running", interactionStarted: true, interactionBuf: newChunkBuf(), buf: newChunkBuf()}
	r.jobs[j.ID] = j
	ctx := context.Background()
	type result struct {
		events []ptycore.InteractionEvent
		next   int64
		active bool
		err    error
	}
	received := make(chan result, 1)
	go func() {
		ev, _, next, _, active, e := r.WaitInteraction(ctx, "alice", j.ID, 0, 2000)
		received <- result{ev, next, active, e}
	}()
	j.buf.appendBytes([]byte("raw PTY output"))
	select {
	case v := <-received:
		t.Fatalf("raw output woke interaction: %+v", v)
	case <-time.After(30 * time.Millisecond):
	}
	j.publishInteraction(ptycore.InteractionEvent{State: "answered", Text: "第一行"})
	v := <-received
	if v.err != nil || !v.active || len(v.events) != 1 || v.events[0].Text != "第一行" {
		t.Fatal(v)
	}
	// User types while AI works; no additional wait or prompt is necessary.
	j.publishInteraction(ptycore.InteractionEvent{State: "answered", Text: "第二行"})
	j.publishInteraction(ptycore.InteractionEvent{State: "answered", Text: strings.Repeat("长中文", 1000)})
	ev, cur, next, more, active, e := r.WaitInteraction(ctx, "alice", j.ID, v.next, 0)
	if e != nil || cur != v.next || next <= cur || more || !active || len(ev) != 2 || ev[0].Text != "第二行" || len(ev[1].Text) != 9000 {
		t.Fatal(len(ev), cur, next, more, active, e)
	}
	if _, _, _, _, _, e = r.WaitInteraction(ctx, "bob", j.ID, 0, 0); e == nil {
		t.Fatal("cross actor read")
	}
	// A lost HTTP response can be replayed from the same cursor.
	replay, _, same, _, _, e := r.WaitInteraction(ctx, "alice", j.ID, v.next, 0)
	if e != nil || len(replay) != 2 || same != next {
		t.Fatal("replay", e)
	}
	empty, _, same, _, active, e := r.WaitInteraction(ctx, "alice", j.ID, next, 15)
	if e != nil || len(empty) != 0 || same != next || !active {
		t.Fatal("idle must preserve input", e)
	}
	j.publishInteraction(ptycore.InteractionEvent{State: "canceled"})
	ev, _, next, _, active, e = r.WaitInteraction(ctx, "alice", j.ID, next, 0)
	if e != nil || active || len(ev) != 1 || ev[0].State != "canceled" {
		t.Fatal("cancel", ev, e)
	}
	ev, _, _, _, active, e = r.WaitInteraction(ctx, "alice", j.ID, next, 2000)
	if e != nil || active || len(ev) != 0 {
		t.Fatal("closed wait", e)
	}
}

func TestInteractionIOReceipt(t *testing.T) {
	r := NewRunner(t.TempDir())
	j := &ManagedJob{ID: "fixture", Actor: "alice", interactionStarted: true, interactionBuf: newChunkBuf()}
	r.jobs[j.ID] = j
	j.publishInteraction(ptycore.InteractionEvent{State: "answered", Text: "一二三"})
	call := func(actor, body string) (int, ToolReply) {
		w := httptest.NewRecorder()
		dispatchExecTool(w, httptest.NewRequest("POST", "/api/v1/tools/io", strings.NewReader(body)), r, actor, true, "io")
		var rep ToolReply
		_ = json.Unmarshal(w.Body.Bytes(), &rep)
		return w.Code, rep
	}
	if code, _ := call("bob", `{"id":"fixture","stream":"interaction"}`); code != 404 {
		t.Fatal(code)
	}
	if code, _ := call("alice", `{"id":"fixture","stream":"interaction","stdin":"oops"}`); code != 400 {
		t.Fatal(code)
	}
	code, rep := call("alice", `{"id":"fixture","stream":"interaction","cursor":0,"yield_ms":0}`)
	if code != 200 || rep.Structured["wait_armed"] != true || rep.Structured["visible_interaction_v1"] != true || !strings.Contains(rep.Text, "一二三") {
		t.Fatal(code, rep)
	}
}

func TestInteractionPagedWholeMessages(t *testing.T) {
	r := NewRunner(t.TempDir())
	j := &ManagedJob{ID: "fixture", Actor: "alice", interactionStarted: true, interactionBuf: newChunkBuf()}
	r.jobs[j.ID] = j
	const n = 50
	for i := 0; i < n; i++ {
		j.publishInteraction(ptycore.InteractionEvent{State: "answered", Text: strings.Repeat("中", 4096)})
	}
	var cursor int64
	count := 0
	for {
		ev, cur, next, more, active, e := r.WaitInteraction(context.Background(), "alice", j.ID, cursor, 0)
		if e != nil || cur != cursor || !active || next <= cursor {
			t.Fatal(cur, next, e)
		}
		for _, v := range ev {
			if v.Text != strings.Repeat("中", 4096) {
				t.Fatal("partial record")
			}
			count++
		}
		cursor = next
		if !more {
			break
		}
	}
	if count != n {
		t.Fatal(count)
	}
}

func TestInteractionExtensionDoesNotEndRead(t *testing.T) {
	r := NewRunner(t.TempDir())
	j := &ManagedJob{ID: "fixture", Actor: "alice", Visible: true, State: "running", interactionStarted: true, interactionBuf: newChunkBuf(), buf: newChunkBuf()}
	r.jobs[j.ID] = j
	done := make(chan []ptycore.InteractionEvent, 1)
	go func() {
		ev, _, _, _, _, e := r.WaitInteraction(context.Background(), "alice", j.ID, 0, 2000)
		if e != nil {
			done <- nil
			return
		}
		done <- ev
	}()
	j.publishInteraction(ptycore.InteractionEvent{State: "extended", RemainingS: 8})
	select {
	case ev := <-done:
		t.Fatalf("extension ended IO: %+v", ev)
	case <-time.After(50 * time.Millisecond):
	}
	j.publishInteraction(ptycore.InteractionEvent{State: "answered", Text: "完整句子"})
	select {
	case ev := <-done:
		if len(ev) != 2 || ev[0].State != "extended" || ev[1].Text != "完整句子" {
			t.Fatal(ev)
		}
	case <-time.After(time.Second):
		t.Fatal("answer didn't wake read")
	}
}
