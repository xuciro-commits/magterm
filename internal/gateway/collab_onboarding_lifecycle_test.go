package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"magterm/internal/engine"
)

func TestC24_FiveStateLifecycleTransitionsCwdRetentionAndAutoArchive(t *testing.T) {
	st, wsDir := openCollabTestEnv(t)
	otherDir := filepath.Join(wsDir, "subpkg-platform")
	if err := os.MkdirAll(otherDir, 0700); err != nil {
		t.Fatal(err)
	}
	if eval, err := filepath.EvalSymlinks(otherDir); err == nil {
		otherDir = eval
	}
	g := engine.DefaultClientGrants()
	if _, err := st.NewClientWithGrants(engine.Admin, "deepseek", "main", g); err != nil {
		t.Fatal(err)
	}
	p := engine.Principal{Name: "deepseek", Workspace: "main", Grants: g}
	d := Local(st, p)
	ctx := v2Context("ds1")

	// 1. Non-shell probe without explicit cwd must NOT fabricate "deepseek#1 · proj" badge,
	//    and starts in lifecycle="onboarding".
	reliabilityCall(t, d, ctx, "jobs", map[string]any{})
	b0, err := st.CollabBoard(engine.Admin, true, 0)
	if err != nil || len(b0.Workers) != 1 {
		t.Fatalf("board0: %+v %v", b0.Workers, err)
	}
	if b0.Workers[0].Lifecycle != "onboarding" || b0.Workers[0].DisplayTitle != "deepseek#1" {
		t.Fatalf("expected clean onboarding badge without fake ws title, got %+v", b0.Workers[0])
	}

	// 2. Explicit cwd in another workspace is preserved across subsequent cwd-less calls (chatgpt#4 regression fix).
	reliabilityCall(t, d, ctx, "exec", map[string]any{"cwd": otherDir, "command": "pwd"})
	reliabilityCall(t, d, ctx, "jobs", map[string]any{})
	b1, _ := st.CollabBoard(engine.Admin, true, 0)
	if b1.Workers[0].Cwd != filepath.Clean(otherDir) || !b1.Workers[0].ExplicitCwd {
		t.Fatalf("cwd clobbered by fallback workspace: got %q (want %q, wsDir=%q)", b1.Workers[0].Cwd, otherDir, wsDir)
	}

	// 3. Inline zero-extra-turn onboarding via exec(task="...") transitions onboarding -> working.
	reliabilityCall(t, d, ctx, "exec", map[string]any{
		"cwd":     wsDir,
		"task":    "实现生命周期状态机",
		"command": "printf WORKING_OK",
	})
	b2, _ := st.CollabBoard(engine.Admin, true, 0)
	w := b2.Workers[0]
	if w.Lifecycle != "working" || w.DisplayTitle != "deepseek#1 · 实现生命周期状态机" || w.OnboardReminds != 0 {
		t.Fatalf("expected working lifecycle after inline task, got %+v", w)
	}

	// 4. Silence >= 90s transitions working -> standby (still not archived).
	st.BackdateWorkerSeenForTest("deepseek#1", 95*time.Second)
	b3, _ := st.CollabBoard(engine.Admin, true, 0)
	if b3.Workers[0].Lifecycle != "standby" || b3.Workers[0].Archived {
		t.Fatalf("expected standby unarchived, got %+v", b3.Workers[0])
	}

	// 5. Claim a file via checkin, then standalone exec(done="...") transitions -> done and releases claims.
	reliabilityCall(t, d, ctx, "exec", map[string]any{
		"capability": "collab",
		"operation":  "checkin",
		"arguments":  map[string]any{"claims": []string{"internal/engine/collab.go"}},
	})
	doneRep := reliabilityCall(t, d, ctx, "exec", map[string]any{"done": "全部单测已通过，交班收工"})
	if !strings.Contains(doneRep.Text, "lifecycle=done") {
		t.Fatalf("expected standalone done reply, got %s", doneRep.Text)
	}
	b4, _ := st.CollabBoard(engine.Admin, true, 0)
	if b4.Workers[0].Lifecycle != "done" || len(b4.Workers[0].Claims) != 0 || b4.Workers[0].Archived {
		t.Fatalf("expected fresh done worker unarchived with cleared claims, got %+v", b4.Workers[0])
	}

	// 6. Done >= 10m auto-archives ONLY when mailbox has 0 pending mail; queued mail un-archives immediately!
	st.BackdateWorkerDoneForTest("deepseek#1", 11*time.Minute)
	b5, _ := st.CollabBoard(engine.Admin, true, 0)
	if !b5.Workers[0].Archived {
		t.Fatalf("expected >10m done worker with 0 mail to auto-archive, got %+v", b5.Workers[0])
	}
	msg, _, err := st.SendCollabMessage(engine.Admin, "owner", engine.CollabSendSpec{To: "deepseek#1", Body: "补查一个边界"})
	if err != nil {
		t.Fatal(err)
	}
	b6, _ := st.CollabBoard(engine.Admin, true, 0)
	if b6.Workers[0].Lifecycle != "done" || b6.Workers[0].QueuedCount != 1 || b6.Workers[0].Archived {
		t.Fatalf("expected queued mail to keep lifecycle='done' orthogonal while preventing archive hiding, got %+v", b6.Workers[0])
	}

	// 7. Resuming real shell work clears done -> working, and piggybacked done on command marks done again.
	rResume := reliabilityCall(t, d, ctx, "exec", map[string]any{"command": "printf RESUMED", "ack_ids": []string{msg.ID}})
	if !strings.Contains(rResume.Text, "补查一个边界") {
		t.Fatalf("expected mail delivery on resume, got %s", rResume.Text)
	}
	b7, _ := st.CollabBoard(engine.Admin, true, 0)
	if b7.Workers[0].Lifecycle != "working" || b7.Workers[0].DoneAt != 0 {
		t.Fatalf("expected resumed shell work to clear done -> working, got %+v", b7.Workers[0])
	}
	reliabilityCall(t, d, ctx, "exec", map[string]any{"command": "printf FINAL", "done": "二轮复核完毕"})
	b8, _ := st.CollabBoard(engine.Admin, true, 0)
	if b8.Workers[0].Lifecycle != "done" || b8.Workers[0].DoneSummary != "二轮复核完毕" {
		t.Fatalf("expected piggybacked done on exec to mark done, got %+v", b8.Workers[0])
	}

	// 8. Disconnected transport transitions -> disconnected & archived (when 0 pending mail).
	st.CollabConnDisconnect("deepseek", "mux_ds1")
	b9, _ := st.CollabBoard(engine.Admin, true, 0)
	if b9.Workers[0].Lifecycle != "disconnected" || !b9.Workers[0].Archived {
		t.Fatalf("expected disconnected worker with 0 mail to be archived, got %+v", b9.Workers[0])
	}
}

func TestC25_ThreeStrikeOnboardingRemindersAndDeterministicHardGate(t *testing.T) {
	st, wsDir := openCollabTestEnv(t)
	lead := reliabilityClient(t, st, "lead")
	weak := reliabilityClient(t, st, "weak")
	dLead := Local(st, lead)
	dWeak := Local(st, weak)
	cLead := v2Context("lead")
	cWeak := engine.WithCollabSession(context.Background(), "stdio_weak")

	// Lead checks in and claims internal/gateway/collab.go
	reliabilityCall(t, dLead, cLead, "exec", map[string]any{
		"capability": "collab",
		"operation":  "checkin",
		"arguments": map[string]any{
			"role":   "主程",
			"cwd":    wsDir,
			"claims": []string{"internal/gateway/collab.go"},
		},
	})

	// Weak model runs 4 plain commands without task/checkin:
	// Calls 1..3 emit 入职提醒(1/3)..(3/3); Call 4 emits ZERO reminder (bounded decay, solo shell NOT blocked!)
	var handle string
	for i := 1; i <= 4; i++ {
		args := map[string]any{"command": "pwd"}
		if handle != "" {
			args["handle"] = handle
		}
		rep := reliabilityCall(t, dWeak, cWeak, "exec", args)
		if handle == "" {
			handle = extractHeaderToken(rep.Text, "handle=")
		}
		want := ""
		if i <= 3 {
			want = "入职提醒(" + string(rune('0'+i)) + "/3)"
		}
		if want != "" && !strings.Contains(rep.Text, want) {
			t.Fatalf("call %d missing %q in:\n%s", i, want, rep.Text)
		}
		if i == 4 && strings.Contains(rep.Text, "入职提醒(") {
			t.Fatalf("call 4 must stop nagging after 3 reminders, got:\n%s", rep.Text)
		}
	}

	// Post-3-strike Hard Gate 1: proactive peer collab/send is blocked, while owner send is ALWAYS allowed!
	rawPeerSend, _ := json.Marshal(map[string]any{
		"capability": "collab",
		"operation":  "send",
		"handle":     handle,
		"arguments":  map[string]any{"to": "lead#1", "body": "未登记乱发消息"},
	})
	if _, err := dWeak(cWeak, "exec", rawPeerSend); err == nil || !strings.Contains(err.Error(), "硬门禁拦截") {
		t.Fatalf("expected un-onboarded peer send after 3 reminders to be blocked, got err=%v", err)
	}
	reliabilityCall(t, dWeak, cWeak, "exec", map[string]any{
		"capability": "collab",
		"operation":  "send",
		"handle":     handle,
		"arguments":  map[string]any{"to": "owner", "body": "向主人汇报永远放行"},
	})

	// Post-3-strike Hard Gate 2: touching lead#1's explicitly claimed path is blocked until task="..." is supplied!
	rawTouchClaim, _ := json.Marshal(map[string]any{
		"handle":  handle,
		"command": "cat internal/gateway/collab.go",
	})
	if _, err := dWeak(cWeak, "exec", rawTouchClaim); err == nil || !strings.Contains(err.Error(), "硬门禁拦截") {
		t.Fatalf("expected touching claimed path after 3 reminders to hit hard gate, got err=%v", err)
	}

	// Self-healing in 0 extra turns: adding task="..." on that exact exec unblocks immediately!
	reliabilityCall(t, dWeak, cWeak, "exec", map[string]any{
		"handle":  handle,
		"task":    "协助排查网关代码",
		"command": "printf SELF_HEALED_OK",
	})
	reliabilityCall(t, dWeak, cWeak, "exec", map[string]any{
		"capability": "collab",
		"operation":  "send",
		"handle":     handle,
		"arguments":  map[string]any{"to": "lead#1", "body": "已挂牌入职，开始协同"},
	})
}

func TestC26_CausalNextCallAutoDeliveryReceiptWithoutParallelFalseAck(t *testing.T) {
	st, _ := openCollabTestEnv(t)
	a := reliabilityClient(t, st, "sender")
	b := reliabilityClient(t, st, "receiver")
	da := Local(st, a)
	db := Local(st, b)
	ca, cb := v2Context("sender"), v2Context("receiver")

	aid := extractHeaderToken(reliabilityCall(t, da, ca, "exec", map[string]any{"task": "发信方", "command": "true"}).Text, "worker=")
	bid := extractHeaderToken(reliabilityCall(t, db, cb, "exec", map[string]any{"task": "收信方", "command": "true"}).Text, "worker=")

	// Simulate an already-started parallel call seq captured BEFORE mail delivery completes.
	parallelStartSeq := st.NextCollabCausalSeq()

	msg, _, err := st.SendCollabMessage(a, "", engine.CollabSendSpec{FromWorker: aid, To: bid, Body: "请核对接口"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.RequestCollabWake(a, aid, bid, msg.ID); err != nil {
		t.Fatal(err)
	}

	// Call 1 delivers msg -> state='delivered', ack_required=true
	r1 := reliabilityCall(t, db, cb, "exec", map[string]any{"command": "printf TURN1"})
	if !strings.Contains(r1.Text, "请核对接口") || !strings.Contains(r1.Text, `operation="reply"`) {
		t.Fatalf("expected delivered mail + schema-safe reply example, got:\n%s", r1.Text)
	}
	mAfter1 := reliabilityState(t, st, msg.ID)
	if mAfter1.State != "delivered" || !mAfter1.AckRequired {
		t.Fatalf("expected state=delivered ack_required=true immediately after Turn 1, got %+v", mAfter1)
	}

	// Parallel call started BEFORE Turn 1 finished must NOT clear ack_required!
	wB := st.TouchWorker(b, engine.CollabTouchInput{CallMeta: map[string]any{"openai/session": "v2-receiver"}, Tool: "parallel"})
	if n := st.AutoAckPriorDelivered(wB, parallelStartSeq); n != 0 {
		t.Fatalf("parallel call falsely auto-confirmed %d messages", n)
	}
	if !reliabilityState(t, st, msg.ID).AckRequired {
		t.Fatal("ack_required cleared by parallel call")
	}

	// Sequential Turn 2 by weak model (forgetting ack_ids!) causally clears ack_required=false,
	// keeping state='delivered' (honest receipt, NOT claiming explicit 'acknowledged'),
	// and preventing 30s duplicate redelivery!
	reliabilityCall(t, db, cb, "exec", map[string]any{"command": "printf TURN2_WITHOUT_ACK_IDS"})
	mAfter2 := reliabilityState(t, st, msg.ID)
	if mAfter2.State != "delivered" || mAfter2.AckRequired {
		t.Fatalf("expected causal receipt (state='delivered', ack_required=false), got %+v", mAfter2)
	}
	st.RequeueExpiredInflightAt(time.Now().Add(engine.CollabInflightTimeout + 5*time.Second).UnixMilli())
	r3 := reliabilityCall(t, db, cb, "exec", map[string]any{"command": "printf TURN3"})
	if strings.Contains(r3.Text, "请核对接口") {
		t.Fatalf("causally confirmed message was falsely re-delivered after 30s:\n%s", r3.Text)
	}
}

func TestC27_WithdrawQueuedMessageAndCompletionHandoffRadar(t *testing.T) {
	st, wsDir := openCollabTestEnv(t)
	adminTok, _ := st.AdminToken()
	a := reliabilityClient(t, st, "alpha")
	b := reliabilityClient(t, st, "beta")
	da, db := Local(st, a), Local(st, b)
	ca, cb := v2Context("alpha"), v2Context("beta")

	reliabilityCall(t, da, ca, "exec", map[string]any{"cwd": wsDir, "task": "后端重构", "command": "true"})
	reliabilityCall(t, db, cb, "exec", map[string]any{"cwd": wsDir, "task": "前端联调", "command": "true"})

	// 1. Peer sends a misrouted message to beta#1, then withdraws it via collab/withdraw before beta#1 reads it.
	sendRep := reliabilityCall(t, da, ca, "exec", map[string]any{
		"capability": "collab",
		"operation":  "send",
		"arguments":  map[string]any{"to": "beta#1", "body": "发错群的测试消息"},
	})
	m1ID := extractHeaderToken(sendRep.Text, "id=")
	wdRep := reliabilityCall(t, da, ca, "exec", map[string]any{
		"capability": "collab",
		"operation":  "withdraw",
		"arguments":  map[string]any{"message_id": m1ID},
	})
	if !strings.Contains(wdRep.Text, "state=withdrawn") || reliabilityState(t, st, m1ID).State != "withdrawn" {
		t.Fatalf("expected message withdrawn, got %s", wdRep.Text)
	}
	rBeta := reliabilityCall(t, db, cb, "exec", map[string]any{"cwd": wsDir, "command": "pwd"})
	if strings.Contains(rBeta.Text, "发错群的测试消息") {
		t.Fatalf("withdrawn message leaked to recipient:\n%s", rBeta.Text)
	}

	// 2. Owner sends a queued message and withdraws it via POST /api/v1/collab/withdraw.
	mOwner, _, err := st.SendCollabMessage(engine.Admin, "owner", engine.CollabSendSpec{To: "beta#1", Body: "主人撤回测试"})
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(Server{Store: st, AdminToken: adminTok}.Handler())
	defer srv.Close()
	req, _ := http.NewRequest(http.MethodPost, srv.URL+"/api/v1/collab/withdraw", bytes.NewBufferString(`{"message_id":"`+mOwner.ID+`"}`))
	req.Header.Set("Authorization", "Bearer "+adminTok)
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("HTTP withdraw failed: %v %+v", err, resp)
	}
	resp.Body.Close()
	if reliabilityState(t, st, mOwner.ID).State != "withdrawn" {
		t.Fatalf("expected HTTP withdraw to set state=withdrawn")
	}

	// 3. Once delivered, withdraw MUST fail!
	mDelivered, _, _ := st.SendCollabMessage(a, "", engine.CollabSendSpec{FromWorker: "alpha#1", To: "beta#1", Body: "已读不可撤回"})
	reliabilityCall(t, db, cb, "exec", map[string]any{"cwd": wsDir, "command": "true"})
	rawLateWithdraw, _ := json.Marshal(map[string]any{
		"capability": "collab",
		"operation":  "withdraw",
		"arguments":  map[string]any{"message_id": mDelivered.ID},
	})
	if _, err := da(ca, "exec", rawLateWithdraw); err == nil || !strings.Contains(err.Error(), "已投递") {
		t.Fatalf("expected withdraw after delivery to fail, got err=%v", err)
	}

	// 4. alpha#1 completes via collab/done -> beta#1 receives one-shot [magterm.radar] completion handoff banner!
	reliabilityCall(t, da, ca, "exec", map[string]any{
		"capability": "collab",
		"operation":  "done",
		"arguments":  map[string]any{"summary": "接口全部就绪，可联调"},
	})
	rHandoff := reliabilityCall(t, db, cb, "exec", map[string]any{"cwd": wsDir, "command": "pwd"})
	if !strings.Contains(rHandoff.Text, "已完工交班") || !strings.Contains(rHandoff.Text, "接口全部就绪，可联调") {
		t.Fatalf("expected one-shot completion radar on peer, got:\n%s", rHandoff.Text)
	}
	rHandoff2 := reliabilityCall(t, db, cb, "exec", map[string]any{"cwd": wsDir, "command": "pwd"})
	if strings.Contains(rHandoff2.Text, "已完工交班") {
		t.Fatalf("completion radar must not repeat on subsequent call:\n%s", rHandoff2.Text)
	}
}
