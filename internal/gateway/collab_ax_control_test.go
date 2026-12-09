package gateway

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"magterm/internal/engine"
)

func TestCollabInboxExactMessageIDClaimRecoverAndIsolation(t *testing.T) {
	st, wsDir := openCollabTestEnv(t)
	pa := reliabilityClient(t, st, "alice")
	pb := reliabilityClient(t, st, "bob")
	da, db := Local(st, pa), Local(st, pb)
	ca, cb := v2Context("ax-alice"), v2Context("ax-bob")

	wa := extractHeaderToken(reliabilityCall(t, da, ca, "exec", map[string]any{"cwd": wsDir, "task": "收信测试A", "command": "true"}).Text, "worker=")
	wb := extractHeaderToken(reliabilityCall(t, db, cb, "exec", map[string]any{"cwd": wsDir, "task": "收信测试B", "command": "true"}).Text, "worker=")

	m1, _, err := st.SendCollabMessage(engine.Admin, "owner", engine.CollabSendSpec{To: wa, Kind: "steer", Body: "第一条队列消息"})
	if err != nil {
		t.Fatal(err)
	}
	m2, _, err := st.SendCollabMessage(engine.Admin, "owner", engine.CollabSendSpec{To: wa, Kind: "steer", Body: "第二条精确目标消息"})
	if err != nil {
		t.Fatal(err)
	}
	mOther, _, err := st.SendCollabMessage(engine.Admin, "owner", engine.CollabSendSpec{To: wb, Kind: "steer", Body: "仅发给 bob 的私密消息"})
	if err != nil {
		t.Fatal(err)
	}

	rClaim := reliabilityCall(t, da, ca, "exec", map[string]any{
		"capability": "collab",
		"operation":  "inbox",
		"arguments":  map[string]any{"message_id": m2.ID},
	})
	if !strings.Contains(rClaim.Text, m2.Body) || strings.Contains(rClaim.Text, m1.Body) {
		t.Fatalf("exact inbox claim leaked or missed target:\n%s", rClaim.Text)
	}
	if got1 := reliabilityState(t, st, m1.ID); got1.State != "queued" {
		t.Fatalf("unrelated queued message was claimed: %+v", got1)
	}
	if got2 := reliabilityState(t, st, m2.ID); got2.State != "delivered" {
		t.Fatalf("targeted message not delivered: %+v", got2)
	}

	rRec := reliabilityCall(t, da, ca, "exec", map[string]any{
		"capability": "collab",
		"operation":  "inbox",
		"arguments":  map[string]any{"message_id": m2.ID},
	})
	if !strings.Contains(rRec.Text, "recovered=true") || !strings.Contains(rRec.Text, m2.Body) || strings.Contains(rRec.Text, m1.Body) {
		t.Fatalf("expected read-only recovery of %s without claiming %s:\n%s", m2.ID, m1.ID, rRec.Text)
	}
	if got1 := reliabilityState(t, st, m1.ID); got1.State != "queued" {
		t.Fatalf("recovery mutated unrelated queued message: %+v", got1)
	}

	rOther := reliabilityCall(t, da, ca, "exec", map[string]any{
		"capability": "collab",
		"operation":  "inbox",
		"arguments":  map[string]any{"message_id": mOther.ID},
	})
	rMissing := reliabilityCall(t, da, ca, "exec", map[string]any{
		"capability": "collab",
		"operation":  "inbox",
		"arguments":  map[string]any{"message_id": "cm_does_not_exist"},
	})
	if !strings.Contains(rOther.Text, "state=not_found") || strings.Contains(rOther.Text, mOther.Body) {
		t.Fatalf("unauthorized message leaked:\n%s", rOther.Text)
	}
	if !strings.Contains(rMissing.Text, "state=not_found") {
		t.Fatalf("missing message unexpected reply:\n%s", rMissing.Text)
	}
	if gotOther := reliabilityState(t, st, mOther.ID); gotOther.State != "queued" {
		t.Fatalf("unauthorized lookup mutated bob message: %+v", gotOther)
	}
}

func TestCollabListenerOfflineNotAutoEmittedForUnknownHost(t *testing.T) {
	st, wsDir := openCollabTestEnv(t)
	p := reliabilityClient(t, st, "unknown-host")
	d := Local(st, p)
	ctx := v2Context("uh1")

	r1 := reliabilityCall(t, d, ctx, "exec", map[string]any{"cwd": wsDir, "task": "普通执行", "command": "printf OK"})
	r2 := reliabilityCall(t, d, ctx, "jobs", map[string]any{})
	if strings.Contains(r1.Text, "listener=offline") || strings.Contains(r2.Text, "listener=offline") {
		t.Fatalf("unknown host should not receive automatic listener=offline wait nag:\nr1=%s\nr2=%s", r1.Text, r2.Text)
	}

	rCheckin := reliabilityCall(t, d, ctx, "exec", map[string]any{
		"capability": "collab",
		"operation":  "checkin",
		"arguments":  map[string]any{"role": "显式监听者", "listen": true},
	})
	r3 := reliabilityCall(t, d, ctx, "jobs", map[string]any{})
	if !strings.Contains(rCheckin.Text, "listener=offline") && !strings.Contains(r3.Text, "listener=offline") {
		t.Fatalf("explicit listen=true opt-in should emit listener=offline hint:\ncheckin=%s\njobs=%s", rCheckin.Text, r3.Text)
	}
}

func TestCollabHUDDeltaSuppressionPreservesUnackedRecovery(t *testing.T) {
	st, wsDir := openCollabTestEnv(t)
	pa := reliabilityClient(t, st, "sender")
	pb := reliabilityClient(t, st, "receiver")
	da, db := Local(st, pa), Local(st, pb)
	ca, cb := v2Context("hud-a"), v2Context("hud-b")

	reliabilityCall(t, da, ca, "exec", map[string]any{"cwd": wsDir, "task": "派单", "command": "true"})
	wb := extractHeaderToken(reliabilityCall(t, db, cb, "exec", map[string]any{"cwd": wsDir, "task": "接单", "command": "true"}).Text, "worker=")

	taskMsg, _, err := st.SendCollabMessage(pa, "", engine.CollabSendSpec{FromWorker: "sender#1", To: wb, Kind: "task", Body: "核对契约"})
	if err != nil {
		t.Fatal(err)
	}
	reliabilityCall(t, db, cb, "exec", map[string]any{"capability": "collab", "operation": "inbox"})
	reliabilityCall(t, db, cb, "exec", map[string]any{"capability": "collab", "operation": "ack", "arguments": map[string]any{"message_ids": []string{taskMsg.ID}}})

	first := reliabilityCall(t, db, cb, "jobs", map[string]any{})
	if !strings.Contains(first.Text, fmt.Sprintf("[ax.hud] awaiting_reply=1(%s)", taskMsg.ID)) {
		t.Fatalf("first call must show awaiting_reply HUD:\n%s", first.Text)
	}
	hudRepeats := 0
	for i := 0; i < 10; i++ {
		rep := reliabilityCall(t, db, cb, "jobs", map[string]any{})
		if strings.Contains(rep.Text, "[ax.hud]") {
			hudRepeats++
		}
	}
	if hudRepeats != 0 {
		t.Fatalf("expected 0 repeated unchanged [ax.hud] lines across 10 calls, got %d", hudRepeats)
	}

	ownerMsg, _, err := st.SendCollabMessage(engine.Admin, "owner", engine.CollabSendSpec{To: wb, Kind: "steer", Body: "主人待确认指令"})
	if err != nil {
		t.Fatal(err)
	}
	reliabilityCall(t, db, cb, "exec", map[string]any{"capability": "collab", "operation": "inbox"})
	rOwn1 := reliabilityCall(t, db, cb, "jobs", map[string]any{})
	rOwn2 := reliabilityCall(t, db, cb, "jobs", map[string]any{})
	for idx, r := range []ToolReply{rOwn1, rOwn2} {
		if !strings.Contains(r.Text, "owner_unacked=1("+ownerMsg.ID+")") || !strings.Contains(r.Text, "next_call_ack_ids=[\""+ownerMsg.ID+"\"]") {
			t.Fatalf("call %d dropped owner unacked recovery pointer:\n%s", idx+1, r.Text)
		}
	}
	if strings.Contains(rOwn2.Text, "awaiting_reply=") {
		t.Fatalf("unchanged repeat owner recovery HUD should omit unchanged awaiting_reply noise:\n%s", rOwn2.Text)
	}
}

func TestCollabReceiptDistinguishesTransportOnlyVsAckRequired(t *testing.T) {
	st, wsDir := openCollabTestEnv(t)
	pa := reliabilityClient(t, st, "peer-a")
	pb := reliabilityClient(t, st, "peer-b")
	da, db := Local(st, pa), Local(st, pb)
	ca, cb := v2Context("rcpt-a"), v2Context("rcpt-b")

	reliabilityCall(t, da, ca, "exec", map[string]any{"cwd": wsDir, "task": "发通知", "command": "true"})
	wb := extractHeaderToken(reliabilityCall(t, db, cb, "exec", map[string]any{"cwd": wsDir, "task": "收通知", "command": "true"}).Text, "worker=")

	if _, _, err := st.SendCollabMessage(pa, "", engine.CollabSendSpec{FromWorker: "peer-a#1", To: wb, Kind: "note", Body: "纯知会无需回执"}); err != nil {
		t.Fatal(err)
	}
	rNote := reliabilityCall(t, db, cb, "exec", map[string]any{"capability": "collab", "operation": "inbox"})
	if !strings.Contains(rNote.Text, "receipt=transport_only note_only=true") || strings.Contains(rNote.Text, "receipt=ack_required") || strings.Contains(rNote.Text, "next_call_ack_ids=") {
		t.Fatalf("note_only message emitted contradictory ack_required receipt:\n%s", rNote.Text)
	}

	mOwn, _, err := st.SendCollabMessage(engine.Admin, "owner", engine.CollabSendSpec{To: wb, Kind: "steer", Body: "主人需要确认"})
	if err != nil {
		t.Fatal(err)
	}
	rOwn := reliabilityCall(t, db, cb, "exec", map[string]any{"capability": "collab", "operation": "inbox"})
	if !strings.Contains(rOwn.Text, "receipt=ack_required") || !strings.Contains(rOwn.Text, "next_call_ack_ids=[\""+mOwn.ID+"\"]") {
		t.Fatalf("owner message missing ack_required receipt:\n%s", rOwn.Text)
	}
}

func TestCollabPeerRedeliveryNeverRequestsExplicitAck(t *testing.T) {
	st, _ := openCollabTestEnv(t)
	pa := reliabilityClient(t, st, "peer-a")
	pb := reliabilityClient(t, st, "peer-b")
	da, db := Local(st, pa), Local(st, pb)
	ca, cb := v2Context("redelivery-a"), v2Context("redelivery-b")
	wa := extractHeaderToken(reliabilityCall(t, da, ca, "jobs", map[string]any{}).Text, "worker=")
	wb := extractHeaderToken(reliabilityCall(t, db, cb, "jobs", map[string]any{}).Text, "worker=")
	msg, err := st.SendCollabMessages(pa, "", engine.CollabSendSpec{FromWorker: wa, To: wb, Kind: "note", Body: "redelivery is automatic"})
	if err != nil {
		t.Fatal(err)
	}
	reliabilityCall(t, db, cb, "exec", map[string]any{"capability": "collab", "operation": "inbox"})
	st.RequeueExpiredInflightAt(time.Now().Add(engine.CollabPeerRedeliveryTimeout + time.Second).UnixMilli())
	if state := reliabilityState(t, st, msg.Message.ID); state.State != "queued" || !state.AckRequired {
		t.Fatalf("expected retry flag on queued message: %+v", state)
	}
	r := reliabilityCall(t, db, cb, "exec", map[string]any{"capability": "collab", "operation": "inbox"})
	if !strings.Contains(r.Text, "receipt=transport_only") || strings.Contains(r.Text, "next_call_ack_ids=") || strings.Contains(r.Text, "receipt=ack_required") {
		t.Fatalf("peer retry requested manual ack: %s", r.Text)
	}
	reliabilityCall(t, db, cb, "jobs", map[string]any{})
	if state := reliabilityState(t, st, msg.Message.ID); state.State != "delivered" || state.AckRequired || !state.TransportSeen {
		t.Fatalf("automatic receipt missing: %+v", state)
	}
}

func TestCollabInboxMessageIDStrictValidationAdminAndEdgeCases(t *testing.T) {
	st, wsDir := openCollabTestEnv(t)
	pa := reliabilityClient(t, st, "alice")
	da := Local(st, pa)
	c1, c2 := v2Context("alice-conv-1"), v2Context("alice-conv-2")

	w1 := extractHeaderToken(reliabilityCall(t, da, c1, "exec", map[string]any{"cwd": wsDir, "task": "会话1", "command": "true"}).Text, "worker=")
	w2 := extractHeaderToken(reliabilityCall(t, da, c2, "exec", map[string]any{"cwd": wsDir, "task": "会话2", "command": "true"}).Text, "worker=")
	if w1 == w2 {
		t.Fatalf("expected two distinct sessions for same actor, got %s", w1)
	}

	m1, _, err := st.SendCollabMessage(engine.Admin, "owner", engine.CollabSendSpec{To: w1, Kind: "steer", Body: "发给会话1的消息"})
	if err != nil {
		t.Fatal(err)
	}
	m2, _, err := st.SendCollabMessage(engine.Admin, "owner", engine.CollabSendSpec{To: w2, Kind: "steer", Body: "发给会话2的私密消息"})
	if err != nil {
		t.Fatal(err)
	}

	// 1. Blank or non-string message_id must return EffectNone error and NOT claim queued messages.
	for _, bad := range []any{"", "   ", 123, true, nil} {
		raw, _ := json.Marshal(map[string]any{
			"capability": "collab",
			"operation":  "inbox",
			"arguments":  map[string]any{"message_id": bad},
		})
		_, err := da(c1, "exec", raw)
		if err == nil || engine.ErrorEffect(err) != engine.EffectNone {
			t.Fatalf("bad message_id=%#v expected EffectNone error, got %v (effect=%s)", bad, err, engine.ErrorEffect(err))
		}
	}
	if got1 := reliabilityState(t, st, m1.ID); got1.State != "queued" {
		t.Fatalf("invalid message_id unexpectedly claimed m1: %+v", got1)
	}

	// 2. Same actor, different conversation isolation: w1 cannot see or claim w2's message.
	rCross := reliabilityCall(t, da, c1, "exec", map[string]any{
		"capability": "collab",
		"operation":  "inbox",
		"arguments":  map[string]any{"message_id": m2.ID},
	})
	if !strings.Contains(rCross.Text, "state=not_found") || strings.Contains(rCross.Text, m2.Body) {
		t.Fatalf("same-actor sibling conversation leaked m2:\n%s", rCross.Text)
	}
	if got2 := reliabilityState(t, st, m2.ID); got2.State != "queued" {
		t.Fatalf("sibling lookup mutated m2: %+v", got2)
	}

	// 3. Admin exact lookup returns ONLY that single message (and not_found for unknown), never broad 20-item list.
	dAdmin := Local(st, engine.Admin)
	rAdm := reliabilityCall(t, dAdmin, context.Background(), "exec", map[string]any{
		"capability": "collab",
		"operation":  "inbox",
		"arguments":  map[string]any{"message_id": m2.ID},
	})
	if !strings.Contains(rAdm.Text, "messages=1 message_id="+m2.ID) || !strings.Contains(rAdm.Text, m2.Body) || strings.Contains(rAdm.Text, m1.Body) {
		t.Fatalf("admin exact inbox returned wrong scope:\n%s", rAdm.Text)
	}
	rAdmMiss := reliabilityCall(t, dAdmin, context.Background(), "exec", map[string]any{
		"capability": "collab",
		"operation":  "inbox",
		"arguments":  map[string]any{"message_id": "cm_missing_admin"},
	})
	if !strings.Contains(rAdmMiss.Text, "state=not_found") {
		t.Fatalf("admin missing id expected not_found:\n%s", rAdmMiss.Text)
	}

	// 4. Acked message read-only recovery must NOT re-emit receipt=ack_required or mutate state.
	reliabilityCall(t, da, c1, "exec", map[string]any{"capability": "collab", "operation": "inbox", "arguments": map[string]any{"message_id": m1.ID}})
	reliabilityCall(t, da, c1, "exec", map[string]any{"capability": "collab", "operation": "ack", "arguments": map[string]any{"message_ids": []string{m1.ID}}})
	rAckRec := reliabilityCall(t, da, c1, "exec", map[string]any{"capability": "collab", "operation": "inbox", "arguments": map[string]any{"message_id": m1.ID}})
	if !strings.Contains(rAckRec.Text, "recovered=true") || !strings.Contains(rAckRec.Text, m1.Body) || strings.Contains(rAckRec.Text, "receipt=ack_required") {
		t.Fatalf("acked recovery should be read-only without re-prompting ack:\n%s", rAckRec.Text)
	}
	if got1 := reliabilityState(t, st, m1.ID); got1.State != "acknowledged" {
		t.Fatalf("acked recovery mutated state: %+v", got1)
	}

	// 5. Expired message returns non-leaking state=not_found.
	mExp, _, err := st.SendCollabMessage(engine.Admin, "owner", engine.CollabSendSpec{To: w1, Kind: "steer", Body: "即将过期"})
	if err != nil {
		t.Fatal(err)
	}
	_, _ = st.DB.Exec("UPDATE collab_messages SET expires_at=? WHERE id=?", time.Now().Add(-time.Minute).UnixMilli(), mExp.ID)
	rExp := reliabilityCall(t, da, c1, "exec", map[string]any{"capability": "collab", "operation": "inbox", "arguments": map[string]any{"message_id": mExp.ID}})
	if !strings.Contains(rExp.Text, "state=not_found") || strings.Contains(rExp.Text, mExp.Body) {
		t.Fatalf("expired message leaked:\n%s", rExp.Text)
	}

	// 6. Concurrent exact claim on same queued message_id: exactly one wins non-recovered claim.
	mRace, _, err := st.SendCollabMessage(engine.Admin, "owner", engine.CollabSendSpec{To: w2, Kind: "steer", Body: "并发争抢同一ID"})
	if err != nil {
		t.Fatal(err)
	}
	const workers = 6
	var wg sync.WaitGroup
	var mu sync.Mutex
	freshWins := 0
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			r := reliabilityCall(t, da, c2, "exec", map[string]any{"capability": "collab", "operation": "inbox", "arguments": map[string]any{"message_id": mRace.ID}})
			if strings.Contains(r.Text, mRace.Body) && !strings.Contains(r.Text, "recovered=true") {
				mu.Lock()
				freshWins++
				mu.Unlock()
			}
		}()
	}
	wg.Wait()
	if freshWins != 1 {
		t.Fatalf("expected exactly 1 fresh claim winner under concurrency, got %d", freshWins)
	}
}
