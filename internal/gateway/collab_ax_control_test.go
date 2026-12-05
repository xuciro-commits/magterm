package gateway

import (
	"fmt"
	"strings"
	"testing"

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
