package gateway

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"magterm/internal/engine"
	"magterm/internal/mcp"
)

func lifecycleFixture(t *testing.T) (*engine.Store, engine.Principal, engine.Principal, string, string) {
	t.Helper()
	st, _ := openCollabTestEnv(t)
	a, b := reliabilityClient(t, st, "a"), reliabilityClient(t, st, "b")
	aid := extractHeaderToken(reliabilityCall(t, Local(st, a), v2Context("a"), "exec", map[string]any{"command": "true"}).Text, "worker=")
	bid := extractHeaderToken(reliabilityCall(t, Local(st, b), v2Context("b"), "exec", map[string]any{"command": "true"}).Text, "worker=")
	return st, a, b, aid, bid
}

func TestC20_BudgetLongDiscussionRenewAndDisable(t *testing.T) {
	st, a, b, aid, bid := lifecycleFixture(t)
	grant, e := st.SetCollabBudget(engine.Admin, aid, bid, 10, 120)
	if e != nil {
		t.Fatal(e)
	}
	if _, e = st.SetCollabBudget(a, aid, bid, 100, 120); e == nil {
		t.Fatal("peer minted grant")
	}
	send := func(i int) (engine.CollabMessage, error) {
		p, from, to := a, aid, bid
		if i%2 == 1 {
			p, from, to = b, bid, aid
		}
		m, _, e := st.SendCollabMessage(p, "", engine.CollabSendSpec{FromWorker: from, To: to, ThreadID: fmt.Sprintf("thread-%d", i), Body: "review", RequestID: fmt.Sprintf("msg-%d", i)})
		return m, e
	}
	for i := 0; i < 20; i++ {
		if _, e = send(i); e != nil {
			t.Fatalf("authorized message %d: %v", i, e)
		}
	}
	if _, e = send(20); e == nil {
		t.Fatal("budget exceeded")
	}
	if _, e = send(19); e != nil {
		t.Fatal("idempotent retry consumed extra budget", e)
	}
	if _, _, e = st.SendCollabMessage(a, "", engine.CollabSendSpec{FromWorker: aid, To: "*", Body: "broadcast"}); e == nil {
		t.Fatal("broadcast bypass")
	}
	cur, e := st.SetCollabBudget(engine.Admin, bid, aid, 10, 120)
	if e != nil || cur.MessagesUsed != 20 || cur.Generation != grant.Generation {
		t.Fatalf("identical setting reset usage %+v %v", cur, e)
	}
	cur, e = st.RenewCollabBudget(engine.Admin, aid, bid, cur.Generation)
	if e != nil || cur.MessagesUsed != 0 || cur.TTLS != 120 || cur.ExpiresAt > time.Now().Add(121*time.Second).UnixMilli() {
		t.Fatalf("renew %+v %v", cur, e)
	}
	if _, e = st.RenewCollabBudget(engine.Admin, aid, bid, grant.Generation); e == nil {
		t.Fatal("stale renew accepted")
	}
	if _, e = send(20); e != nil {
		t.Fatal(e)
	}
	if _, e = st.SetCollabBudget(engine.Admin, aid, bid, 0, 120); e != nil {
		t.Fatal(e)
	}
	if _, e = send(21); e == nil {
		t.Fatal("disabled budget allowed mail")
	}
	cur, e = st.SetCollabBudget(engine.Admin, aid, bid, 2, 120)
	if e != nil || cur.MessagesUsed != 0 || cur.WakesUsed != 0 {
		t.Fatalf("reopen %+v %v", cur, e)
	}
	if _, e = send(21); e != nil {
		t.Fatal(e)
	}
}

type fakeResumeAdapter struct {
	verifies   atomic.Int32
	resumes    atomic.Int32
	fail       bool
	verifyGate chan struct{}
	entered    chan struct{}
	once       sync.Once
}

func (f *fakeResumeAdapter) Verify(ctx context.Context, target engine.CollabResumeTarget) error {
	f.verifies.Add(1)
	if f.entered != nil {
		f.once.Do(func() { close(f.entered) })
	}
	if f.verifyGate != nil {
		select {
		case <-f.verifyGate:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return nil
}
func (f *fakeResumeAdapter) Resume(_ context.Context, target engine.CollabResumeTarget, prompt string) error {
	f.resumes.Add(1)
	if !strings.Contains(prompt, target.MessageID) || strings.Contains(prompt, "private business payload") {
		return errors.New("invalid fixed prompt")
	}
	if f.fail {
		return errors.New("unknown host result")
	}
	return nil
}

func TestC21_OldManualWakeDoesNotBlockNewAndAck(t *testing.T) {
	st, a, b, aid, bid := lifecycleFixture(t)
	send := func() engine.CollabMessage {
		m, _, e := st.SendCollabMessage(a, "", engine.CollabSendSpec{FromWorker: aid, To: bid, Body: "private business payload"})
		if e != nil {
			t.Fatal(e)
		}
		return m
	}
	m1 := send()
	r, e := st.WakeCollabConversation(context.Background(), a, aid, bid, m1.ID)
	if e != nil || r.State != "manual_notified" {
		t.Fatalf("old manual %+v %v", r, e)
	}
	if _, e = st.SetCollabBudget(engine.Admin, aid, bid, 2, 120); e != nil {
		t.Fatal(e)
	}
	if _, e = st.SetCollabLocator(engine.Admin, bid, "chatgpt-web", "https://chatgpt.com/c/12345678-abcd-1234-abcd-123456789abc", true); e != nil {
		t.Fatal(e)
	}
	f := &fakeResumeAdapter{}
	st.RegisterCollabResumeAdapter("chatgpt-web", f)
	m2 := send()
	r, e = st.WakeCollabConversation(context.Background(), a, aid, bid, m2.ID)
	if e != nil || r.State != "wake_dispatched" || r.New {
		t.Fatalf("new wake %+v %v", r, e)
	}
	r, e = st.WakeCollabConversation(context.Background(), a, aid, bid, m2.ID)
	if e != nil || r.State != "wake_dispatched" || f.resumes.Load() != 1 {
		t.Fatalf("duplicate wake %+v %v", r, e)
	}
	if cur := reliabilityState(t, st, m2.ID); cur.State != "queued" {
		t.Fatal("resume request is not delivery", cur)
	}
	reliabilityCall(t, Local(st, b), v2Context("b"), "exec", map[string]any{"capability": "collab", "operation": "inbox"})
	reliabilityCall(t, Local(st, b), v2Context("b"), "exec", map[string]any{"capability": "collab", "operation": "ack", "arguments": map[string]any{"message_ids": []string{m1.ID, m2.ID}}})
	var state string
	if e = st.DB.QueryRow("SELECT lifecycle FROM collab_wake_requests WHERE message_id=?", m2.ID).Scan(&state); e != nil || state != "confirmed" {
		t.Fatalf("ACK state %q %v", state, e)
	}
	bs, e := st.CollabBudgets(engine.Admin)
	if e != nil || len(bs) != 1 || bs[0].WakesUsed != 1 {
		t.Fatalf("budget %+v %v", bs, e)
	}
}

func TestC22_WakeReservationRaceAndUncertainNoReplay(t *testing.T) {
	st, a, _, aid, bid := lifecycleFixture(t)
	if _, e := st.SetCollabBudget(engine.Admin, aid, bid, 3, 120); e != nil {
		t.Fatal(e)
	}
	if _, e := st.SetCollabLocator(engine.Admin, bid, "chatgpt-web", "https://chatgpt.com/c/12345678-abcd-1234-abcd-123456789abc", true); e != nil {
		t.Fatal(e)
	}
	send := func() engine.CollabMessage {
		m, _, e := st.SendCollabMessage(a, "", engine.CollabSendSpec{FromWorker: aid, To: bid, Body: "work"})
		if e != nil {
			t.Fatal(e)
		}
		return m
	}
	m1, m2 := send(), send()
	f := &fakeResumeAdapter{fail: true, entered: make(chan struct{}), verifyGate: make(chan struct{})}
	st.RegisterCollabResumeAdapter("chatgpt-web", f)
	done := make(chan engine.CollabWakeRequest, 1)
	go func() { r, _ := st.WakeCollabConversation(context.Background(), a, aid, bid, m1.ID); done <- r }()
	select {
	case <-f.entered:
	case <-time.After(time.Second):
		t.Fatal("verify not reached")
	}
	r, e := st.WakeCollabConversation(context.Background(), a, aid, bid, m2.ID)
	if e != nil || r.State != "wake_pending" {
		t.Fatalf("second simultaneous wake %+v %v", r, e)
	}
	close(f.verifyGate)
	select {
	case r = <-done:
		if r.State != "uncertain" {
			t.Fatal(r)
		}
	case <-time.After(time.Second):
		t.Fatal("resume did not complete")
	}
	r, e = st.WakeCollabConversation(context.Background(), a, aid, bid, m1.ID)
	if e != nil || r.State != "uncertain" {
		t.Fatal(r, e)
	}
	r, e = st.WakeCollabConversation(context.Background(), a, aid, bid, m2.ID)
	if e != nil || r.State != "wake_pending" || f.resumes.Load() != 1 {
		t.Fatalf("uncertain dispatch repeated %+v %v", r, e)
	}
}

func TestC23_ExplicitInboxBatchNativeHintAndIdleThread(t *testing.T) {
	st, a, b, aid, bid := lifecycleFixture(t)
	for i := 0; i < 21; i++ {
		if _, _, e := st.SendCollabMessage(engine.Admin, "owner", engine.CollabSendSpec{To: bid, Body: fmt.Sprintf("mail-%d", i)}); e != nil {
			t.Fatal(e)
		}
	}
	w := st.TouchWorker(b, engine.CollabTouchInput{CallMeta: map[string]any{"openai/session": "v2-b"}, Tool: "fixture"})
	native := &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: "original"}}, StructuredContent: map[string]any{"value": 1}}
	rep := ToolReply{Native: native}
	applyPiggybackReply(context.Background(), st, b, w, true, false, "", &rep)
	if rep.Native.Meta["magterm/collab_unread"] == nil || len(rep.Native.Content) != 1 || native.Meta != nil {
		t.Fatalf("native result mutated or unread hint absent: %+v", rep.Native)
	}
	r := reliabilityCall(t, Local(st, b), v2Context("b"), "exec", map[string]any{"capability": "collab", "operation": "inbox"})
	if !strings.Contains(r.Text, "messages=20") || !strings.Contains(r.Text, "magterm.mail.more") {
		t.Fatal(r.Text)
	}
	r = reliabilityCall(t, Local(st, b), v2Context("b"), "exec", map[string]any{"capability": "collab", "operation": "inbox"})
	if !strings.Contains(r.Text, "messages=1") {
		t.Fatal(r.Text)
	}
	for i := 0; i < engine.CollabMaxPeerHops; i++ {
		if _, _, e := st.SendCollabMessage(a, "", engine.CollabSendSpec{FromWorker: aid, To: bid, ThreadID: fmt.Sprintf("t-%d", i), Body: "idle"}); e != nil {
			t.Fatal(e)
		}
	}
	if _, _, e := st.SendCollabMessage(a, "", engine.CollabSendSpec{FromWorker: aid, To: bid, ThreadID: "new-thread", Body: "idle"}); e == nil {
		t.Fatal("thread change evaded idle limit")
	}
}

func TestOwnerWakeUsesVerifiedAdapterWithoutPeerBudget(t *testing.T) {
	st, _, _, _, bid := lifecycleFixture(t)
	ctx := context.Background()
	m, _, e := st.SendCollabMessage(engine.Admin, "owner", engine.CollabSendSpec{To: bid, Kind: "steer", Body: "owner activation fixture"})
	if e != nil {
		t.Fatal(e)
	}
	r, e := st.WakeCollabConversation(ctx, engine.Admin, "", bid, m.ID)
	if e != nil || r.State != "manual_notified" {
		t.Fatalf("unbound wake %+v %v", r, e)
	}
	if _, e = st.SetCollabLocator(engine.Admin, bid, "chatgpt-web", "https://chatgpt.com/c/12345678-abcd-1234-abcd-123456789abc", true); e != nil {
		t.Fatal(e)
	}
	f := &fakeResumeAdapter{}
	st.RegisterCollabResumeAdapter("chatgpt-web", f)
	board, e := st.CollabBoard(engine.Admin, true, 0)
	if e != nil {
		t.Fatal(e)
	}
	found := false
	for _, w := range board.Workers {
		if w.ID == bid {
			found = w.WakeSupported
		}
	}
	if !found {
		t.Fatal("verified adapter not projected")
	}
	for i := 0; i < 2; i++ {
		r, e = st.WakeCollabConversation(ctx, engine.Admin, "", bid, m.ID)
		if e != nil || r.State != "wake_dispatched" || f.resumes.Load() != 1 {
			t.Fatalf("owner activation attempt %d: %+v %v resumes=%d", i, r, e, f.resumes.Load())
		}
	}
	if got := reliabilityState(t, st, m.ID); got.State != "queued" {
		t.Fatal("adapter dispatch is not model receipt", got)
	}
}
