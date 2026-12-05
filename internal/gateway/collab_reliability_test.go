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

func reliabilityClient(t *testing.T, st *engine.Store, actor string) engine.Principal {
	t.Helper()
	g := engine.DefaultClientGrants()
	if _, err := st.NewClientWithGrants(engine.Admin, actor, "main", g); err != nil {
		t.Fatal(err)
	}
	return engine.Principal{Name: actor, Workspace: "main", Grants: g}
}
func reliabilityCall(t *testing.T, d Dispatch, ctx context.Context, tool string, args map[string]any) ToolReply {
	t.Helper()
	b, err := json.Marshal(args)
	if err != nil {
		t.Fatal(err)
	}
	r, err := d(ctx, tool, b)
	if err != nil || r.IsError {
		t.Fatalf("%s: %v %s", tool, err, r.Text)
	}
	return r
}
func reliabilityState(t *testing.T, st *engine.Store, id string) engine.CollabMessage {
	t.Helper()
	b, err := st.CollabBoard(engine.Admin, true, 50)
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range b.Messages {
		if m.ID == id {
			return m
		}
	}
	t.Fatalf("missing message %s", id)
	return engine.CollabMessage{}
}
func TestC12_WaitPriorityAndCancellationFallback(t *testing.T) {
	st, _ := openCollabTestEnv(t)
	p := reliabilityClient(t, st, "worker")
	w := st.TouchWorker(p, engine.CollabTouchInput{SessionKey: "stdio_test", Tool: "exec"})
	ordinary, releaseOrdinary, _ := st.RegisterCollabWaiter(p.Name, w.ID, w.Cwd, false)
	defer releaseOrdinary()
	wait, releaseWait, _ := st.RegisterCollabWaiter(p.Name, w.ID, w.Cwd, true)
	msg, _, err := st.SendCollabMessage(engine.Admin, "owner", engine.CollabSendSpec{To: w.ID, Body: "priority"})
	if err != nil {
		t.Fatal(err)
	}
	select {
	case <-wait:
	case <-time.After(time.Second):
		t.Fatal("dedicated wait not woken")
	}
	select {
	case <-ordinary:
		t.Fatal("ordinary waiter woken despite dedicated listener")
	default:
	}
	if got, _, err := st.ClaimPiggybackEnvelope(p, w, false); err != nil || len(got) != 0 {
		t.Fatal("piggyback stole dedicated mail")
	}
	releaseWait()
	select {
	case <-ordinary:
	case <-time.After(time.Second):
		t.Fatal("canceled wait did not wake fallback")
	}
	got, _, claimErr := st.ClaimPiggybackEnvelope(p, w, false)
	if claimErr != nil {
		t.Fatal(claimErr)
	}
	if len(got) != 1 || got[0].ID != msg.ID {
		t.Fatalf("fallback: %+v", got)
	}
	st.FinalizeCollabClaims(got, w.ID, false)
}
func TestC13_ExplicitAckRetryIdempotenceAndPrivateBoard(t *testing.T) {
	st, _ := openCollabTestEnv(t)
	p := reliabilityClient(t, st, "chatgpt")
	d := Local(st, p)
	a := engine.WithCollabCallMeta(engine.WithCollabSession(context.Background(), "mux_shared"), map[string]any{"openai/session": "a"})
	b := engine.WithCollabCallMeta(engine.WithCollabSession(context.Background(), "mux_shared"), map[string]any{"openai/session": "b"})
	r := reliabilityCall(t, d, a, "exec", map[string]any{"command": "true"})
	id := extractHeaderToken(r.Text, "worker=")
	reliabilityCall(t, d, b, "exec", map[string]any{"command": "true"})
	spec := engine.CollabSendSpec{To: id, Body: "PRIVATE_UNIQUE", RequestID: "message-1"}
	m, _, err := st.SendCollabMessage(engine.Admin, "owner", spec)
	if err != nil {
		t.Fatal(err)
	}
	again, state, err := st.SendCollabMessage(engine.Admin, "owner", spec)
	if err != nil || state != "reused" || again.ID != m.ID {
		t.Fatalf("idempotence: %+v %s %v", again, state, err)
	}
	spec.Body = "different"
	if _, _, err := st.SendCollabMessage(engine.Admin, "owner", spec); err == nil {
		t.Fatal("conflicting idempotency key accepted")
	}
	board := reliabilityCall(t, d, b, "exec", map[string]any{"capability": "collab", "operation": "board"})
	if strings.Contains(fmt.Sprint(board.Structured), "PRIVATE_UNIQUE") {
		t.Fatal("private board leak")
	}
	got := reliabilityCall(t, d, a, "jobs", map[string]any{})
	if !strings.Contains(got.Text, "PRIVATE_UNIQUE") {
		t.Fatal("jobs fallback missing")
	}
	if s := reliabilityState(t, st, m.ID); s.State != "delivered" || !s.AckRequired {
		t.Fatalf("transport not distinguished: %+v", s)
	}
	if _, err := d(b, "exec", json.RawMessage(fmt.Sprintf(`{"capability":"collab","operation":"ack","arguments":{"message_ids":[%q]}}`, m.ID))); err == nil {
		t.Fatal("sibling ack accepted")
	}
	st.RequeueExpiredInflightAt(time.Now().Add(engine.CollabInflightTimeout + time.Second).UnixMilli())
	if s := reliabilityState(t, st, m.ID); s.State != "queued" {
		t.Fatalf("not retried: %+v", s)
	}
	got = reliabilityCall(t, d, a, "nodes", map[string]any{"action": "protocol"})
	if !strings.Contains(got.Text, "PRIVATE_UNIQUE") {
		t.Fatal("nodes retry missing")
	}
	reliabilityCall(t, d, a, "exec", map[string]any{"command": "true", "ack_ids": []string{m.ID}})
	reliabilityCall(t, d, a, "exec", map[string]any{"capability": "collab", "operation": "ack", "arguments": map[string]any{"message_ids": []string{m.ID}}})
	st.RequeueExpiredInflightAt(time.Now().Add(engine.CollabInflightTimeout + time.Second).UnixMilli())
	if s := reliabilityState(t, st, m.ID); s.State != "acknowledged" || s.AcknowledgedAt == 0 || s.AckRequired {
		t.Fatalf("bad ack: %+v", s)
	}
}
func TestC14_WorkLeaseAndIndependentRunningListening(t *testing.T) {
	st, _ := openCollabTestEnv(t)
	p := reliabilityClient(t, st, "worker")
	d := Local(st, p)
	ctx := engine.WithCollabSession(context.Background(), "stdio_test")
	r := reliabilityCall(t, d, ctx, "exec", map[string]any{"command": "sleep 4", "background": true})
	id := extractHeaderToken(r.Text, "worker=")
	job := extractHeaderToken(r.Text, "job=")
	handle := extractHeaderToken(r.Text, "handle=")
	if strings.Contains(r.Text, "resume_wait") {
		t.Fatal("unknown host should not receive implicit resume_wait hint")
	}
	rOpt := reliabilityCall(t, d, ctx, "exec", map[string]any{"capability": "collab", "operation": "checkin", "handle": handle, "arguments": map[string]any{"listen": true}})
	if !strings.Contains(rOpt.Text, "resume_wait") {
		t.Fatalf("explicit listen=true missing recovery hint: %s", rOpt.Text)
	}
	r = reliabilityCall(t, d, ctx, "exec", map[string]any{"command": "true", "handle": handle})
	if strings.Contains(r.Text, "resume_wait") {
		t.Fatal("hint not rate limited")
	}
	ch := make(chan ToolReply, 1)
	go func() {
		r, _ := d(ctx, "exec", json.RawMessage(fmt.Sprintf(`{"capability":"collab","operation":"wait","handle":%q,"yield_ms":4000}`, handle)))
		ch <- r
	}()
	deadline := time.Now().Add(2 * time.Second)
	for !st.HasDedicatedCollabWaiter(id) && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if !st.HasDedicatedCollabWaiter(id) {
		t.Fatal("wait not registered")
	}
	b, err := st.CollabBoard(engine.Admin, true, 0)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, w := range b.Workers {
		if w.ID == id {
			found = w.Executing && w.ActiveWaiter && w.State == "running"
		}
	}
	if !found {
		t.Fatalf("running/listening must coexist: %+v", b.Workers)
	}
	reliabilityCall(t, d, ctx, "exec", map[string]any{"capability": "collab", "operation": "checkin", "handle": handle, "arguments": map[string]any{"listen": false}})
	select {
	case w := <-ch:
		if !strings.Contains(w.Text, "state=stopped") {
			t.Fatalf("wait did not stop: %s", w.Text)
		}
	case <-time.After(time.Second):
		t.Fatal("stop did not release wait")
	}
	if st.HasDedicatedCollabWaiter(id) {
		t.Fatal("zombie wait")
	}
	_, _ = d(ctx, "io", json.RawMessage(fmt.Sprintf(`{"id":%q,"handle":%q,"signal":"SIGTERM"}`, job, handle)))
}
func TestC15_ConfirmedHandleNeverAbsorbsUnknownChatAndTaskBindingSurvivesRestart(t *testing.T) {
	st, _ := openCollabTestEnv(t)
	p := reliabilityClient(t, st, "gemini")
	d := Local(st, p)
	ctx := engine.WithCollabSession(context.Background(), "stdio_shared")
	first := reliabilityCall(t, d, ctx, "exec", map[string]any{"command": "true"})
	id := extractHeaderToken(first.Text, "worker=")
	h := extractHeaderToken(first.Text, "handle=")
	job := extractHeaderToken(first.Text, "job=")
	reliabilityCall(t, d, ctx, "exec", map[string]any{"command": "true", "handle": h})
	m, _, err := st.SendCollabMessage(engine.Admin, "owner", engine.CollabSendSpec{To: id, Body: "ORIGINAL_PRIVATE"})
	if err != nil {
		t.Fatal(err)
	}
	unknown := reliabilityCall(t, d, ctx, "exec", map[string]any{"command": "true"})
	if extractHeaderToken(unknown.Text, "worker=") == id || strings.Contains(unknown.Text, "ORIGINAL_PRIVATE") {
		t.Fatal("unknown chat absorbed into confirmed handle")
	}
	dir := st.Dir
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := engine.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	w := reopened.TouchWorker(p, engine.CollabTouchInput{SessionKey: "stdio_new", TaskID: job, Tool: "io"})
	if w.ID != id {
		t.Fatalf("durable task identity lost: got %s want %s", w.ID, id)
	}
	got, _, claimErr := reopened.ClaimPiggybackEnvelope(p, w, false)
	if claimErr != nil {
		t.Fatal(claimErr)
	}
	if len(got) != 1 || got[0].ID != m.ID {
		t.Fatalf("mail not restored: %+v", got)
	}
}

func TestOwnerReceiptProjectionAndWakeSuppression(t *testing.T) {
	st, _ := openCollabTestEnv(t)
	p := reliabilityClient(t, st, "receipt-probe")
	ctx := v2Context("receipt-probe")
	d := Local(st, p)
	reliabilityCall(t, d, ctx, "exec", map[string]any{"task": "receipt fixture", "command": "true"})
	id := "receipt-probe#1"
	m, state, e := st.SendCollabMessage(engine.Admin, "owner", engine.CollabSendSpec{To: id, Kind: "steer", Body: "owner receipt fixture"})
	if e != nil || state != "dormant_queued" {
		t.Fatalf("idle send %s %v", state, e)
	}
	wake, e := st.WakeCollabConversation(ctx, engine.Admin, "", id, m.ID)
	if e != nil || wake.State != "manual_notified" {
		t.Fatalf("idle wake %+v %v", wake, e)
	}
	rep := reliabilityCall(t, d, ctx, "jobs", map[string]any{})
	if !strings.Contains(rep.Text, "owner receipt fixture") || !strings.Contains(rep.Text, "next_call_ack_ids=[\""+m.ID+"\"]") {
		t.Fatal(rep.Text)
	}
	got := reliabilityState(t, st, m.ID)
	if got.State != "delivered" || got.TransportSeen || !got.AckRequired {
		t.Fatalf("premature receipt %+v", got)
	}
	rep = reliabilityCall(t, d, ctx, "jobs", map[string]any{})
	if !strings.Contains(rep.Text, "next_call_ack_ids=[\""+m.ID+"\"]") {
		t.Fatal("missing actionable receipt reminder", rep.Text)
	}
	got = reliabilityState(t, st, m.ID)
	if got.State != "delivered" || !got.TransportSeen || !got.AckRequired {
		t.Fatalf("causal transport receipt %+v", got)
	}
	board, e := st.CollabBoard(engine.Admin, true, 20)
	if e != nil || len(board.Workers) != 1 || board.Workers[0].WakePending {
		t.Fatalf("observed mail still requests activation: %+v %v", board.Workers, e)
	}
	inbox, e := st.InspectOwnerInbox(engine.Admin, engine.OwnerInboxFilter{View: "agent_pending"})
	if e != nil || len(inbox.Messages) != 1 || !inbox.Messages[0].TransportSeen {
		t.Fatalf("owner projection %+v %v", inbox, e)
	}
	wake, e = st.WakeCollabConversation(ctx, engine.Admin, "", id, m.ID)
	if e != nil || wake.State != "awaiting_ack" || wake.New {
		t.Fatalf("duplicate activation %+v %v", wake, e)
	}
	reliabilityCall(t, d, ctx, "exec", map[string]any{"capability": "collab", "operation": "board", "ack_ids": []string{m.ID}})
	got = reliabilityState(t, st, m.ID)
	if got.State != "acknowledged" || got.AckRequired {
		t.Fatalf("piggyback acknowledgement %+v", got)
	}
	m, _, e = st.SendCollabMessage(engine.Admin, "owner", engine.CollabSendSpec{To: id, Kind: "steer", Body: "second receipt"})
	if e != nil {
		t.Fatal(e)
	}
	reliabilityCall(t, d, ctx, "jobs", map[string]any{})
	reliabilityCall(t, d, ctx, "exec", map[string]any{"capability": "collab", "operation": "ack", "ack_ids": []string{m.ID}})
	if got = reliabilityState(t, st, m.ID); got.State != "acknowledged" {
		t.Fatal(got)
	}
}

func TestNamedLocalTransportDoesNotCreateConversationPerCommand(t *testing.T) {
	st, _ := openCollabTestEnv(t)
	p := reliabilityClient(t, st, "desktop-probe")
	d := Local(st, p)
	ctx := func(i int) context.Context {
		return engine.WithCollabSession(context.Background(), fmt.Sprintf("stdio_%016x", i))
	}
	for i := 0; i < 40; i++ {
		_, err := d(ctx(i), "exec", json.RawMessage(`{"command":"printf NEVER","task":"temporary command"}`))
		if err == nil || !strings.Contains(err.Error(), "identity=unbound") || engine.ErrorEffect(err) != engine.EffectNone {
			t.Fatal(err)
		}
	}
	var count int
	if e := st.DB.QueryRow("SELECT count(*) FROM collab_workers WHERE actor=?", p.Name).Scan(&count); e != nil || count != 0 {
		t.Fatalf("temporary connections created %d durable workers: %v", count, e)
	}
	if e := st.DB.QueryRow("SELECT count(*) FROM jobs WHERE actor=?", p.Name).Scan(&count); e != nil || count != 0 {
		t.Fatalf("anonymous execution created %d jobs: %v", count, e)
	}
	enroll := func(i int) (string, string) {
		r := reliabilityCall(t, d, ctx(i), "exec", map[string]any{"capability": "collab", "operation": "checkin", "arguments": map[string]any{"role": "fixture"}})
		w, h := extractHeaderToken(r.Text, "worker="), extractHeaderToken(r.Text, "handle=")
		if w == "" || h == "" {
			t.Fatal(r.Text)
		}
		return w, h
	}
	wa, ha := enroll(41)
	wb, hb := enroll(41)
	if wa == wb || ha == hb {
		t.Fatal("shared transport merged two conversations")
	}
	m, _, e := st.SendCollabMessage(engine.Admin, "owner", engine.CollabSendSpec{To: wa, Kind: "steer", Body: "private owner fixture"})
	if e != nil {
		t.Fatal(e)
	}
	if _, err := d(ctx(41), "exec", json.RawMessage(`{"command":"true"}`)); err == nil || engine.ErrorEffect(err) != engine.EffectNone {
		t.Fatal("anonymous call admitted", err)
	}
	r := reliabilityCall(t, d, ctx(42), "exec", map[string]any{"command": "true", "handle": hb})
	if strings.Contains(r.Text, m.Body) {
		t.Fatal("sibling received private mail")
	}
	r = reliabilityCall(t, d, ctx(43), "exec", map[string]any{"command": "true", "handle": ha})
	if !strings.Contains(r.Text, m.Body) || extractHeaderToken(r.Text, "worker=") != wa {
		t.Fatal(r.Text)
	}
	reliabilityCall(t, d, ctx(44), "exec", map[string]any{"capability": "collab", "operation": "ack", "handle": ha, "ack_ids": []string{m.ID}})
	if got := reliabilityState(t, st, m.ID); got.State != "acknowledged" {
		t.Fatal(got)
	}
	for _, args := range []map[string]any{
		{"command": "true", "handle": "ch_invalid"},
		{"done": "no identified conversation"},
		{"capability": "collab", "operation": "inbox"},
	} {
		raw, _ := json.Marshal(args)
		if _, err := d(ctx(45), "exec", raw); err == nil {
			t.Fatalf("unbound identity action unexpectedly succeeded: %v", args)
		}
	}
	native := engine.WithCollabCallMeta(ctx(46), map[string]any{"anthropic/session": "native-fixture"})
	r = reliabilityCall(t, d, native, "exec", map[string]any{"command": "true"})
	if extractHeaderToken(r.Text, "worker=") == "" || strings.Contains(r.Text, "identity=unbound") {
		t.Fatal(r.Text)
	}
	if e := st.DB.QueryRow("SELECT count(*) FROM collab_workers WHERE actor=?", p.Name).Scan(&count); e != nil || count != 3 {
		t.Fatalf("expected exactly two enrolled and one native conversation, got %d: %v", count, e)
	}
	t.Log("40 transient commands rejected before creating jobs or badges; two conversations on one transport remained isolated, handle survived reconnect, native identity auto-bound")
}

func TestUnboundNamedLocalHeartbeatDoesNotBroadcastOrCreateLease(t *testing.T) {
	st, _ := openCollabTestEnv(t)
	p := reliabilityClient(t, st, "desktop-hb-probe")
	if _, e := st.CreateLocalClient(engine.Admin, p.Name, "probe", ""); e != nil {
		// Register local_clients row if not already present; ignore if already created via helper.
		_ = e
	}
	seqBefore, _ := st.CollabBoardWatch()
	sessID := "abcdef0123456789abcdef0123456789"
	connID := "stdio_" + sessID[:16]
	st.CollabConnHeartbeat(p.Name, connID)
	st.CollabConnDisconnect(p.Name, connID)
	seqAfter, _ := st.CollabBoardWatch()
	if seqAfter != seqBefore {
		t.Fatalf("unbound stdio heartbeat/disconnect bumped collab board seq from %d to %d", seqBefore, seqAfter)
	}
	d := Local(st, p)
	ctx := engine.WithCollabSession(context.Background(), connID)
	r := reliabilityCall(t, d, ctx, "exec", map[string]any{"capability": "collab", "operation": "checkin", "arguments": map[string]any{"role": "hb-worker"}})
	if extractHeaderToken(r.Text, "worker=") == "" {
		t.Fatalf("expected enrolled worker, got %s", r.Text)
	}
	seqEnrolled, _ := st.CollabBoardWatch()
	st.CollabConnHeartbeat(p.Name, connID)
	st.CollabConnDisconnect(p.Name, connID)
	seqDisc, _ := st.CollabBoardWatch()
	if seqDisc <= seqEnrolled {
		t.Fatalf("enrolled stdio disconnect should bump board seq: enrolled=%d after=%d", seqEnrolled, seqDisc)
	}
}

func TestCollabMessagesCursorPaginationPreservesExpiredHistory(t *testing.T) {
	st, _ := openCollabTestEnv(t)
	p := reliabilityClient(t, st, "pager-agent")
	d := Local(st, p)
	w := extractHeaderToken(reliabilityCall(t, d, v2Context("pg1"), "exec", map[string]any{"command": "true"}).Text, "worker=")
	if w == "" {
		t.Fatal("missing worker")
	}
	fixedTS := time.Now().UnixMilli() - 5000
	for i := 0; i < 75; i++ {
		m, _, err := st.SendCollabMessage(engine.Admin, "owner", engine.CollabSendSpec{To: w, Kind: "note", Body: fmt.Sprintf("history-msg-%03d", i)})
		if err != nil {
			t.Fatal(err)
		}
		if i >= 20 && i < 40 {
			_, _ = st.DB.Exec("UPDATE collab_messages SET created_at=? WHERE id=?", fixedTS, m.ID)
		}
		if i < 10 {
			_, _ = st.DB.Exec("UPDATE collab_messages SET state='expired' WHERE id=?", m.ID)
		}
	}
	boardPage1, err := st.CollabBoard(engine.Admin, true, 30)
	if err != nil || len(boardPage1.Messages) != 30 {
		t.Fatalf("board page1: len=%d err=%v", len(boardPage1.Messages), err)
	}
	seen := map[string]bool{}
	expiredSeen := 0
	for _, m := range boardPage1.Messages {
		seen[m.ID] = true
		if m.State == "expired" {
			expiredSeen++
		}
	}
	lastP1 := boardPage1.Messages[len(boardPage1.Messages)-1]
	beforeTS, beforeID := lastP1.CreatedAt, lastP1.ID
	pages := 1
	for {
		msgs, hasMore, err := st.ListCollabMessages(engine.Admin, 30, beforeTS, beforeID)
		if err != nil {
			t.Fatal(err)
		}
		pages++
		for _, m := range msgs {
			if seen[m.ID] {
				t.Fatalf("duplicate message %s on page %d", m.ID, pages)
			}
			seen[m.ID] = true
			if m.State == "expired" {
				expiredSeen++
			}
		}
		if !hasMore {
			break
		}
		last := msgs[len(msgs)-1]
		beforeTS, beforeID = last.CreatedAt, last.ID
		if pages > 10 {
			t.Fatal("pagination did not terminate")
		}
	}
	if len(seen) != 75 || expiredSeen != 10 || pages != 3 {
		t.Fatalf("unexpected pagination result: total=%d expired=%d pages=%d", len(seen), expiredSeen, pages)
	}
}
