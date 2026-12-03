package gateway

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"magterm/internal/engine"
)

func v2Context(actor string) context.Context {
	return engine.WithCollabCallMeta(engine.WithCollabSession(context.Background(), "mux_"+actor), map[string]any{"openai/session": "v2-" + actor})
}

func TestC16_ObservableProgressResetsIdleHopNotReplayedPolls(t *testing.T) {
	st, _ := openCollabTestEnv(t)
	a, b := reliabilityClient(t, st, "a"), reliabilityClient(t, st, "b")
	da, db := Local(st, a), Local(st, b)
	ca, cb := v2Context("a"), v2Context("b")
	aid := extractHeaderToken(reliabilityCall(t, da, ca, "exec", map[string]any{"command": "true"}).Text, "worker=")
	bid := extractHeaderToken(reliabilityCall(t, db, cb, "exec", map[string]any{"command": "true"}).Text, "worker=")
	send := func() (engine.CollabMessage, error) {
		m, _, e := st.SendCollabMessage(a, "", engine.CollabSendSpec{FromWorker: aid, To: bid, Body: "technical update"})
		return m, e
	}
	for i := 1; i <= engine.CollabMaxPeerHops; i++ {
		m, e := send()
		if e != nil || m.Hop != i {
			t.Fatalf("idle hop %d: %+v %v", i, m, e)
		}
	}
	if _, e := send(); e == nil {
		t.Fatal("idle loop not bounded")
	}
	reliabilityCall(t, da, ca, "exec", map[string]any{"command": "true"})
	if _, e := send(); e == nil {
		t.Fatal("no-op reset idle loop")
	}
	r := reliabilityCall(t, da, ca, "exec", map[string]any{"command": "printf progress", "request_id": "actual-job"})
	job := extractHeaderToken(r.Text, "job=")
	if job == "" {
		t.Fatal(r.Text)
	}
	m, e := send()
	if e != nil || m.Hop != 1 {
		t.Fatalf("genuine execution did not reset idle hop: %+v %v", m, e)
	}
	reliabilityCall(t, da, ca, "exec", map[string]any{"command": "printf progress", "request_id": "actual-job"})
	reliabilityCall(t, da, ca, "io", map[string]any{"id": job, "cursor": 0, "yield_ms": 0})
	m, e = send()
	if e != nil || m.Hop != 2 {
		t.Fatalf("replayed execution/cursor reset hop: %+v %v", m, e)
	}
}

func TestC17_ThreeDeliveryStatesAndWakeDedup(t *testing.T) {
	st, _ := openCollabTestEnv(t)
	a, b := reliabilityClient(t, st, "a"), reliabilityClient(t, st, "b")
	da, db := Local(st, a), Local(st, b)
	ca, cb := v2Context("a"), v2Context("b")
	aid := extractHeaderToken(reliabilityCall(t, da, ca, "exec", map[string]any{"command": "true"}).Text, "worker=")
	bid := extractHeaderToken(reliabilityCall(t, db, cb, "exec", map[string]any{"command": "true"}).Text, "worker=")
	send := func(body string) (engine.CollabMessage, string) {
		m, state, e := st.SendCollabMessage(a, "", engine.CollabSendSpec{FromWorker: aid, To: bid, Body: body})
		if e != nil {
			t.Fatal(e)
		}
		return m, state
	}
	m, state := send("first")
	if state != "dormant_queued" {
		t.Fatalf("recent call is not receive channel: %s", state)
	}
	end := st.BeginCollabInvocation(bid)
	_, state = send("second")
	if state != "inflight_opportunity" {
		t.Fatalf("expected possible delivery, got %s", state)
	}
	end()
	end()
	w := st.TouchWorker(b, engine.CollabTouchInput{CallMeta: map[string]any{"openai/session": "v2-b"}, Tool: "fixture"})
	ready, unreg, _ := st.RegisterCollabWaiter(b.Name, w.ID, w.Cwd, true)
	_, state = send("third")
	if state != "woke_waiter" {
		t.Fatalf("expected real wake, got %s", state)
	}
	select {
	case <-ready:
	case <-time.After(time.Second):
		t.Fatal("waiter not signaled")
	}
	unreg()
	if _, e := st.RequestCollabWake(b, bid, bid, m.ID); e == nil {
		t.Fatal("recipient impersonated sender")
	}
	res, e := st.RequestCollabWake(a, aid, bid, m.ID)
	if e != nil || res.State != "manual_notified" || !res.New {
		t.Fatalf("wake request: %+v %v", res, e)
	}
	again, e := st.RequestCollabWake(a, aid, bid, m.ID)
	if e != nil || again.New {
		t.Fatalf("duplicate wake: %+v %v", again, e)
	}
	if cur := reliabilityState(t, st, m.ID); cur.State != "queued" {
		t.Fatalf("wake incorrectly delivered mail: %+v", cur)
	}
	board, e := st.CollabBoard(engine.Admin, true, 0)
	if e != nil {
		t.Fatal(e)
	}
	pending := false
	for _, w := range board.Workers {
		if w.ID == bid {
			pending = w.WakePending && w.InFlight == 0
		}
	}
	if !pending {
		t.Fatal("missing durable pending wake")
	}
	reliabilityCall(t, db, cb, "exec", map[string]any{"capability": "collab", "operation": "inbox"})
	reliabilityCall(t, db, cb, "exec", map[string]any{"capability": "collab", "operation": "ack", "arguments": map[string]any{"message_ids": []string{m.ID}}})
	res, e = st.RequestCollabWake(a, aid, bid, m.ID)
	if e != nil || res.State != "not_pending" {
		t.Fatalf("acked wake remains pending: %+v %v", res, e)
	}
	board, _ = st.CollabBoard(engine.Admin, true, 0)
	for _, w := range board.Workers {
		if w.ID == bid && w.WakePending {
			t.Fatal("ack did not clear wake")
		}
	}
}

func TestC18_HostLocatorOwnerBindingAndRestart(t *testing.T) {
	st, _ := openCollabTestEnv(t)
	p := reliabilityClient(t, st, "agent")
	d := Local(st, p)
	ctx := v2Context("own")
	loc := "https://chatgpt.com/c/12345678-abcd-1234-abcd-123456789abc"
	r := reliabilityCall(t, d, ctx, "exec", map[string]any{"capability": "collab", "operation": "checkin", "arguments": map[string]any{"host_kind": "chatgpt-web", "host_locator": loc}})
	id := extractHeaderToken(r.Text, "worker=")
	if id == "" {
		t.Fatal(r.Text)
	}
	if _, e := st.SetCollabLocator(p, id, "chatgpt-web", loc, true); e == nil {
		t.Fatal("self verification accepted")
	}
	if l, e := st.SetCollabLocator(engine.Admin, id, "chatgpt-web", loc, true); e != nil || !l.Verified {
		t.Fatalf("owner verify: %+v %v", l, e)
	}
	if _, e := st.SetCollabLocator(engine.Admin, id, "chatgpt-web", "https://chatgpt.com.evil/c/12345678-abcd-1234-abcd-123456789abc", true); e == nil {
		t.Fatal("foreign host accepted")
	}
	if _, e := st.SetCollabLocator(p, id, "gemini-macos", "sidebar.conversation.c_1234567890abcdef", false); e == nil {
		t.Fatal("peer replaced verified locator")
	}
	other := extractHeaderToken(reliabilityCall(t, d, v2Context("other"), "exec", map[string]any{"command": "true"}).Text, "worker=")
	if _, e := st.SetCollabLocator(engine.Admin, other, "chatgpt-web", loc, true); e == nil {
		t.Fatal("duplicate verified binding")
	}
	b, e := st.CollabBoard(p, true, 0, id)
	if e != nil {
		t.Fatal(e)
	}
	if strings.Contains(fmt.Sprint(b.Workers), loc) {
		t.Fatal("private locator exposed to peer board")
	}
	dir := st.Dir
	if e := st.Close(); e != nil {
		t.Fatal(e)
	}
	reopened, e := engine.Open(dir)
	if e != nil {
		t.Fatal(e)
	}
	defer reopened.Close()
	board, e := reopened.CollabBoard(engine.Admin, true, 0)
	if e != nil {
		t.Fatal(e)
	}
	for _, w := range board.Workers {
		if w.ID == id && w.LocatorVerified && w.HostLocator == loc {
			return
		}
	}
	t.Fatalf("locator not restored: %+v", board.Workers)
}

func TestC19_WakeGatewayAuthorizationAndNoAutomaticSubmission(t *testing.T) {
	st, _ := openCollabTestEnv(t)
	a, b := reliabilityClient(t, st, "a"), reliabilityClient(t, st, "b")
	da, db := Local(st, a), Local(st, b)
	ca, cb := v2Context("a"), v2Context("b")
	aid := extractHeaderToken(reliabilityCall(t, da, ca, "exec", map[string]any{"command": "true"}).Text, "worker=")
	bid := extractHeaderToken(reliabilityCall(t, db, cb, "exec", map[string]any{"command": "true"}).Text, "worker=")
	m, _, e := st.SendCollabMessage(a, "", engine.CollabSendSpec{FromWorker: aid, To: bid, Body: "next task"})
	if e != nil {
		t.Fatal(e)
	}
	args := map[string]any{"capability": "collab", "operation": "wake", "arguments": map[string]any{"worker": bid, "message_id": m.ID}}
	r := reliabilityCall(t, da, ca, "exec", args)
	if !strings.Contains(r.Text, "state=manual_notified") {
		t.Fatal(r.Text)
	}
	raw, _ := json.Marshal(args)
	if _, e := da(v2Context("sibling"), "exec", raw); e == nil {
		t.Fatal("sibling wake unauthorized")
	}
}
