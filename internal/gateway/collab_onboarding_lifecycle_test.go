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
	rResume := reliabilityCall(t, d, ctx, "exec", map[string]any{"command": "printf RESUMED"})
	if !strings.Contains(rResume.Text, "补查一个边界") {
		t.Fatalf("expected mail delivery on resume, got %s", rResume.Text)
	}
	b7, _ := st.CollabBoard(engine.Admin, true, 0)
	if b7.Workers[0].Lifecycle != "working" || b7.Workers[0].DoneAt != 0 {
		t.Fatalf("expected resumed shell work to clear done -> working, got %+v", b7.Workers[0])
	}
	reliabilityCall(t, d, ctx, "exec", map[string]any{"command": "printf FINAL", "done": "二轮复核完毕", "ack_ids": []string{msg.ID}})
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

func TestC25_ThreeStrikeOnboardingRemindersRadarAndInlineSendOnboarding(t *testing.T) {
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

	// Claims are advisory radar, NEVER a shell text block: legitimate read-only inspection still succeeds!
	reliabilityCall(t, dWeak, cWeak, "exec", map[string]any{
		"handle":  handle,
		"command": "printf CHECK_internal/gateway/collab.go",
	})

	// Inline onboarding right inside collab/send (preserving p.AllowsCollab() without extra turn)
	reliabilityCall(t, dWeak, cWeak, "exec", map[string]any{
		"capability": "collab",
		"operation":  "send",
		"handle":     handle,
		"arguments":  map[string]any{"to": "lead#1", "task": "协助排查网关", "body": "已顺风挂牌并对齐"},
	})
	b, _ := st.CollabBoard(engine.Admin, true, 0)
	found := false
	for _, w := range b.Workers {
		if w.ID == "weak#1" && w.Lifecycle == "working" && strings.Contains(w.DisplayTitle, "协助排查网关") {
			found = true
		}
	}
	if !found {
		t.Fatalf("expected weak#1 onboarded via inline task on collab/send, got %+v", b.Workers)
	}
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

func TestC28_V3CrossReviewCounterexamples(t *testing.T) {
	st, wsDir := openCollabTestEnv(t)
	a := reliabilityClient(t, st, "alice")
	b := reliabilityClient(t, st, "bob")
	db := Local(st, b)
	cb := v2Context("bob")

	// 1. Cross-node isolation: worker on a remote node must NOT leak claims/radar to local worker!
	st.TouchWorker(a, engine.CollabTouchInput{
		CallMeta:    map[string]any{"openai/session": "v2-alice"},
		Node:        "remote-linux",
		Cwd:         wsDir,
		ExplicitCwd: true,
		Task:        "远端部署",
		Tool:        "exec",
		Command:     "ls",
	})
	_, _ = st.CheckinWorker(a, "mux_alice", map[string]any{"openai/session": "v2-alice"}, engine.CollabCheckinSpec{
		Role:        "远端部署",
		Cwd:         wsDir,
		ExplicitCwd: true,
		Node:        "remote-linux",
		Claims:      []string{"secret-remote-path.yaml"},
	})
	rLocal := reliabilityCall(t, db, cb, "exec", map[string]any{
		"cwd":     wsDir,
		"task":    "本地开发",
		"command": "printf secret-remote-path.yaml",
	})
	if strings.Contains(rLocal.Text, "secret-remote-path.yaml\n") || strings.Contains(rLocal.Text, "[magterm.radar]") {
		t.Fatalf("cross-node claims leaked into local radar:\n%s", rLocal.Text)
	}

	// 2. Unauthorized CompleteWorkerTask MUST NOT stop victim's dedicated collab/wait listener!
	waitCh := make(chan ToolReply, 1)
	go func() {
		rep, _ := db(cb, "exec", json.RawMessage(`{"capability":"collab","operation":"wait","yield_ms":4000}`))
		waitCh <- rep
	}()
	deadline := time.Now().Add(2 * time.Second)
	for !st.HasDedicatedCollabWaiter("bob#1") && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if !st.HasDedicatedCollabWaiter("bob#1") {
		t.Fatal("bob#1 listener did not register")
	}
	if _, err := st.CompleteWorkerTask(a, "bob#1", "spoofed done"); err == nil {
		t.Fatal("expected unauthorized CompleteWorkerTask to fail")
	}
	if !st.HasDedicatedCollabWaiter("bob#1") {
		t.Fatal("CRITICAL: unauthorized CompleteWorkerTask killed bob#1's active wait listener!")
	}
	st.SetCollabListenIntent("bob#1", false)
	<-waitCh

	// 3. Background/running job MUST defer piggybacked done AND reject premature explicit collab/done without dropping claims!
	reliabilityCall(t, db, cb, "exec", map[string]any{
		"capability": "collab",
		"operation":  "checkin",
		"arguments":  map[string]any{"cwd": wsDir, "role": "本地开发", "claims": []string{"app.js"}},
	})
	bgRep := reliabilityCall(t, db, cb, "exec", map[string]any{
		"cwd":        wsDir,
		"command":    "sleep 4",
		"background": true,
		"done":       "企图提前交班",
	})
	jobID := extractHeaderToken(bgRep.Text, "job=")
	if !strings.Contains(bgRep.Text, "done=deferred") {
		t.Fatalf("expected running job to defer done, got:\n%s", bgRep.Text)
	}
	rawPrematureDone, _ := json.Marshal(map[string]any{
		"capability": "collab",
		"operation":  "done",
		"arguments":  map[string]any{"summary": "后台还没跑完就想交班"},
	})
	if _, err := db(cb, "exec", rawPrematureDone); err == nil || !strings.Contains(err.Error(), "运行中的后台任务") {
		t.Fatalf("expected explicit collab/done during active background job to be refused, got err=%v", err)
	}
	bMid, _ := st.CollabBoard(engine.Admin, true, 0)
	for _, w := range bMid.Workers {
		if w.ID == "bob#1" && (w.Lifecycle == "done" || len(w.Claims) != 1) {
			t.Fatalf("bob#1 prematurely marked done or lost claims while job active: %+v", w)
		}
	}
	// Terminate background job -> now collab/done succeeds and releases claims!
	_, _ = db(cb, "io", json.RawMessage(`{"id":"`+jobID+`","signal":"SIGTERM","wait_ms":500}`))
	deadline = time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if j, e := st.Job(b, jobID); e == nil && !j.Active() {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	reliabilityCall(t, db, cb, "exec", map[string]any{
		"capability": "collab",
		"operation":  "done",
		"arguments":  map[string]any{"summary": "后台已收尾，正式交班"},
	})

	// 4. causalSeq persistence across Store restart: delivered_seq seeded on Open so post-restart next call still clears ack_required!
	for i := 0; i < 10; i++ {
		_ = st.NextCollabCausalSeq()
	}
	mRestart, _, err := st.SendCollabMessage(a, "", engine.CollabSendSpec{FromWorker: "alice#1", To: "bob#1", Body: "重启前送达消息"})
	if err != nil {
		t.Fatal(err)
	}
	reliabilityCall(t, db, cb, "exec", map[string]any{"command": "true"})
	if !reliabilityState(t, st, mRestart.ID).AckRequired {
		t.Fatal("expected ack_required=true right after delivery before restart")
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
	// Next call on bob#1 after restart MUST have callStartSeq > persisted delivered_seq and clear ack_required!
	reliabilityCall(t, Local(reopened, b), cb, "exec", map[string]any{"command": "true"})
	if reliabilityState(t, reopened, mRestart.ID).AckRequired {
		t.Fatal("post-restart next call failed to clear ack_required (causalSeq was not seeded from persisted delivered_seq!)")
	}
}

func TestC29_DoneFailClosedPersistentPTYMCPJobAndUnverifiedOutcome(t *testing.T) {
	st, wsDir := openCollabTestEnv(t)
	p := reliabilityClient(t, st, "coder")
	d := Local(st, p)
	ctx := v2Context("coder")

	// Check in with file claims
	reliabilityCall(t, d, ctx, "exec", map[string]any{
		"capability": "collab",
		"operation":  "checkin",
		"arguments":  map[string]any{"cwd": wsDir, "role": "内核改造", "claims": []string{"internal/engine/store.go"}},
	})

	// 1. Open persistent PTY session -> collab/done MUST refuse to release claims until session is closed!
	sRep := reliabilityCall(t, d, ctx, "session", map[string]any{"action": "open", "cwd": wsDir})
	sessID := extractHeaderToken(sRep.Text, "session=")
	rawDone, _ := json.Marshal(map[string]any{"capability": "collab", "operation": "done", "arguments": map[string]any{"summary": "持久会话未关"}})
	if _, err := d(ctx, "exec", rawDone); err == nil || !strings.Contains(err.Error(), "持久终端会话") {
		t.Fatalf("expected open persistent PTY session to block premature done, got err=%v", err)
	}
	reliabilityCall(t, d, ctx, "session", map[string]any{"action": "close", "id": sessID})

	// 2. Active mcp_jobs (waiting_for_human / running RPC) bound to worker -> collab/done MUST refuse!
	now := time.Now().UnixMilli()
	if _, err := st.DB.Exec(`INSERT INTO mcp_jobs(id,actor,node,capability,operation,revision,request_id,fingerprint,state,created,updated) VALUES('mcpjob-0123456789abcdef0123456789abcdef',?,'local','human','ask',1,'','','waiting_for_human',?,?)`, p.Name, now, now); err != nil {
		t.Fatal(err)
	}
	st.BindTaskWorker("mcpjob-0123456789abcdef0123456789abcdef", "coder#1", true, wsDir)
	if _, err := d(ctx, "exec", rawDone); err == nil || !strings.Contains(err.Error(), "mcpjob-") {
		t.Fatalf("expected active mcp_jobs task to block premature done, got err=%v", err)
	}
	_, _ = st.DB.Exec(`UPDATE mcp_jobs SET state='succeeded' WHERE id='mcpjob-0123456789abcdef0123456789abcdef'`)
	st.BindTaskWorker("mcpjob-0123456789abcdef0123456789abcdef", "coder#1", false, wsDir)

	// 3. Unverified / unknown outcome in completeCollabDoneIfRequested MUST defer done and keep claims!
	wSnap := engine.CollabWorker{ID: "coder#1"}
	unverifiedRep := ToolReply{Text: "custom_output_without_exit_header"}
	completeCollabDoneIfRequested(st, p, &wSnap, "exec", json.RawMessage(`{"command":"something","done":"try done"}`), &unverifiedRep)
	if !strings.Contains(unverifiedRep.Text, "done=deferred reason=unverified_outcome") {
		t.Fatalf("expected unverified outcome to defer done, got %q", unverifiedRep.Text)
	}
	bCheck, _ := st.CollabBoard(engine.Admin, true, 0)
	if len(bCheck.Workers[0].Claims) != 1 || bCheck.Workers[0].Lifecycle == "done" {
		t.Fatalf("claims were dropped on unverified outcome: %+v", bCheck.Workers[0])
	}

	// 4. Verified succeeded command with done marks done and releases claims!
	okRep := reliabilityCall(t, d, ctx, "exec", map[string]any{"cwd": wsDir, "command": "printf ALL_CLEAN", "done": "真正全部收尾"})
	if !strings.HasPrefix(okRep.Text, "exit=0 ") || !strings.Contains(okRep.Text, "[magterm.lifecycle] state=done") {
		t.Fatalf("expected canonical exit=0 prefix + lifecycle done tail, got:\n%s", okRep.Text)
	}
	bDone, _ := st.CollabBoard(engine.Admin, true, 0)
	if bDone.Workers[0].Lifecycle != "done" || len(bDone.Workers[0].Claims) != 0 {
		t.Fatalf("expected done with 0 claims, got %+v", bDone.Workers[0])
	}

	// 5. Fail-closed when SQLite DB is closed (never fail-open!)
	_ = st.DB.Close()
	if _, err := st.CompleteWorkerTask(p, "coder#1", "after db close"); err == nil {
		t.Fatal("expected fail-closed error when DB query fails")
	}
}
