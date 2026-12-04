package engine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"
)

func setupAXTestStore(t *testing.T) (*Store, string, Principal, string) {
	t.Helper()
	dir := t.TempDir()
	s, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })

	wsRoot := t.TempDir()
	if _, err := s.AddWorkspace(Admin, Workspace{Name: "ws", Root: wsRoot}); err != nil {
		t.Fatal(err)
	}
	tok, err := s.NewClientWithGrants(Admin, "chatgpt", "ws", ClientGrants{
		AllowPTY:       true,
		DisallowCollab: false,
		AllowedNodes:   []string{"local"},
	})
	if err != nil {
		t.Fatal(err)
	}
	p, err := s.Auth(tok, "")
	if err != nil {
		t.Fatal(err)
	}
	return s, dir, p, wsRoot
}

func TestAXObservationSubmitIdempotencyScrubAndTraces(t *testing.T) {
	s, _, p, _ := setupAXTestStore(t)

	// Two separate conversation workers under the same actor 'chatgpt'
	s.CollabConnHeartbeat(p.Name, "conn_a")
	s.CollabConnHeartbeat(p.Name, "conn_b")
	w1 := s.TouchWorker(p, CollabTouchInput{
		SessionKey: "conn_a",
		CallMeta:   map[string]any{"openai/session": "https://chatgpt.com/c/11111111-2222-3333-4444-555555555555"},
		Task:       "重构目录检索",
	})
	w2 := s.TouchWorker(p, CollabTouchInput{
		SessionKey: "conn_b",
		CallMeta:   map[string]any{"openai/session": "https://chatgpt.com/c/aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee"},
		Task:       "回归测试",
	})
	if w1.ID == w2.ID {
		t.Fatalf("expected distinct workers, got %s", w1.ID)
	}

	// Simulate post-auth route traces: w1 has 1 denied call, w2 has 1 exec_nonzero call.
	// Also record sensitive RouteDetail to verify zero payload leakage into AXObservation.
	t1 := s.Routes.Begin(p.Name, "local", "exec")
	s.Routes.Request(t1, json.RawMessage(`{"command":"echo SECRET_CMD_PAYLOAD","capability":"collab","operation":"reply"}`))
	s.Routes.BindAXScope(t1, w1.ID, "conn_a", true, "collab", "reply")
	s.Routes.SetAXErrClass(t1, "invalid_arg: raw secret error message should be stripped")
	s.Routes.End(t1, true)

	t2 := s.Routes.Begin(p.Name, "spoofed_node!!", "exec")
	s.Routes.BindAXScope(t2, w2.ID, "conn_b", true, "collab", "send")
	exitCode := 2
	s.Routes.Outcome(t2, "failed", &exitCode)
	s.Routes.End(t2, true)

	// Verify public RouteTrace JSON does not expose private workerID or connScope fields.
	pubSnap, err := json.Marshal(s.Routes.Snapshot())
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(pubSnap), "conn_a") || strings.Contains(string(pubSnap), w1.ID) {
		t.Fatalf("private AX scope leaked into public RouteTrace snapshot: %s", pubSnap)
	}

	// Record catalog mismatch observation on MCP bridge
	s.MCP.RecordCatalog(p.Name, "tools/list", false, "sha256:oldbridgehash")

	// Reject PEM private key with EffectNone
	_, _, keyErr := s.RecordAXObservation(p, AXSubmitInput{
		Body: "不小心贴了 -----BEGIN OPENSSH PRIVATE KEY----- 块",
	})
	if keyErr == nil || ErrorEffect(keyErr) != EffectNone {
		t.Fatalf("expected EffectNone rejection on private key, got %v (effect=%s)", keyErr, ErrorEffect(keyErr))
	}

	// Submit minimal + structured report with secret tokens that must be scrubbed
	in := AXSubmitInput{
		RequestID:           "req-ax-001",
		SessionKey:          "conn_a",
		CallMeta:            map[string]any{"openai/session": "https://chatgpt.com/c/11111111-2222-3333-4444-555555555555"},
		ExpectedCatalogHash: "sha256:newgatewayhash",
		Kind:                "discovery",
		Body:                "回复消息找不到参数，携带了 handle ch_abcdef0123456789 和 token mt_cli_secretToken12345 及 https://chatgpt.com/c/11111111-2222-3333-4444-555555555555",
		Hypothesis:          "怀疑 Bearer eyJhbGciOiJIUzI1NiIsInR5cCI6IkpXVCJ9 过期",
	}
	obs, reused, err := s.RecordAXObservation(p, in)
	if err != nil || reused {
		t.Fatalf("RecordAXObservation failed: reused=%v err=%v", reused, err)
	}
	if obs.ID != "AX-F0001" || obs.Seq != 1 {
		t.Fatalf("unexpected ID/Seq: %s / %d", obs.ID, obs.Seq)
	}
	if !obs.AgentReport.Redacted ||
		strings.Contains(obs.AgentReport.Body, "ch_abcdef") ||
		strings.Contains(obs.AgentReport.Body, "mt_cli_") ||
		strings.Contains(obs.AgentReport.Body, "https://chatgpt.com/c/") ||
		strings.Contains(obs.AgentReport.Hypothesis, "eyJhbGci") {
		t.Fatalf("secret tokens were not scrubbed: %+v", obs.AgentReport)
	}
	if obs.AgentReport.TrustLevel != "subjective_unverified" ||
		obs.GatewayContext.TrustLevel != "gateway_observed_partial" ||
		obs.SanitizedTraces.TrustLevel != "worker_metadata_window_not_complete_proof" {
		t.Fatalf("epistemic trust labels missing: %+v", obs)
	}
	if obs.GatewayContext.CatalogState != "bridge_mismatch" {
		t.Fatalf("expected bridge_mismatch, got %s", obs.GatewayContext.CatalogState)
	}
	// Trace window must contain ONLY w1's call (not w2's call!) and zero raw payload/error strings
	if len(obs.SanitizedTraces.Calls) != 1 {
		t.Fatalf("expected exactly 1 worker-isolated trace for %s, got %+v", w1.ID, obs.SanitizedTraces.Calls)
	}
	tr := obs.SanitizedTraces.Calls[0]
	if tr.Tool != "exec" || tr.Capability != "collab" || tr.Operation != "reply" || tr.ErrClass != "internal" {
		t.Fatalf("unexpected sanitized trace entry: %+v", tr)
	}
	rawObs, _ := json.Marshal(obs)
	if strings.Contains(string(rawObs), "SECRET_CMD_PAYLOAD") || strings.Contains(string(rawObs), "raw secret error") {
		t.Fatalf("RouteDetail or raw error leaked into observation JSON: %s", rawObs)
	}
	if obs.OwnerTriage.SignatureHint != "bridge_mismatch:exec:collab/reply:internal" {
		t.Fatalf("unexpected signature_hint: %s", obs.OwnerTriage.SignatureHint)
	}

	// Idempotent replay returns same AX-F0001 with reused=true and does NOT consume rate-limit quota
	obs2, reused2, err := s.RecordAXObservation(p, in)
	if err != nil || !reused2 || obs2.ID != obs.ID {
		t.Fatalf("expected idempotent reuse of %s, got id=%s reused=%v err=%v", obs.ID, obs2.ID, reused2, err)
	}

	// Conflicting payload with same request_id fails with ErrRequestConflict & EffectNone
	inConflict := in
	inConflict.Body = "完全不同的摩擦内容"
	_, _, cErr := s.RecordAXObservation(p, inConflict)
	if !errors.Is(cErr, ErrRequestConflict) || ErrorEffect(cErr) != EffectNone {
		t.Fatalf("expected ErrRequestConflict with EffectNone, got %v (effect=%s)", cErr, ErrorEffect(cErr))
	}

	// Piggyback namespace is isolated from standalone submit namespace for the same outer request_id
	inPiggy := in
	inPiggy.Piggyback = true
	inPiggy.Body = "顺风捎带的一句话体验反馈"
	obsPiggy, reusedPiggy, err := s.RecordAXObservation(p, inPiggy)
	if err != nil || reusedPiggy || obsPiggy.ID != "AX-F0002" {
		t.Fatalf("expected separate piggyback record AX-F0002, got id=%s reused=%v err=%v", obsPiggy.ID, reusedPiggy, err)
	}
}

func TestAXMuxSharedBridgeIsolationAndZeroMutationSelf(t *testing.T) {
	s, _, p, wsRoot := setupAXTestStore(t)

	// Worker 1 is created on shared local stdio bridge mux_local1 and confirms its handle
	s.CollabConnHeartbeat(p.Name, "mux_local1")
	w1 := s.TouchWorker(p, CollabTouchInput{
		SessionKey:  "mux_local1",
		Task:        "主线开发",
		Cwd:         wsRoot,
		ExplicitCwd: true,
	})
	// Confirm handle by calling TouchWorker with ConvHandle
	w1 = s.TouchWorker(p, CollabTouchInput{
		SessionKey: "mux_local1",
		ConvHandle: w1.SelfHandle(),
	})
	beforeSeq := w1.CallSeq
	beforeSeen := w1.LastSeenAt

	// Bind a real active exec job, an active persistent PTY session, and a queued + delivered message
	bgJob, err := s.Start(p, Spec{Workspace: "ws", Command: "sleep 5"})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Cancel(Admin, bgJob.ID)
	s.BindTaskWorker(bgJob.ID, w1.ID, true, wsRoot)
	nowJob := time.Now().UnixMilli()
	if _, err := s.DB.Exec(`INSERT INTO mcp_jobs(id,actor,node,capability,operation,revision,request_id,fingerprint,state,created,updated) VALUES(?,?,?,'human','ask',1,'','','waiting_for_human',?,?)`, "mcpjob-ax-test-1", p.Name, "local", nowJob, nowJob); err != nil {
		t.Fatal(err)
	}
	s.BindTaskWorker("mcpjob-ax-test-1", w1.ID, true, wsRoot)

	ptySess, err := s.Start(p, Spec{Workspace: "ws", Mode: "pty", Persistent: true})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Cancel(Admin, ptySess.ID)
	s.BindTaskWorker(ptySess.ID, w1.ID, false, wsRoot)

	// Send one message that stays queued, and one task message that gets delivered (awaiting reply)
	msgDelivered, _, err := s.SendCollabMessage(Admin, "admin", CollabSendSpec{
		To:   w1.ID,
		Kind: "task",
		Body: "请审查契约",
	})
	if err != nil {
		t.Fatal(err)
	}
	claimed, _ := s.ClaimPiggybackEnvelope(p, w1, false)
	s.FinalizeCollabClaims(claimed, w1.ID, false)

	msgQueued, _, err := s.SendCollabMessage(Admin, "admin", CollabSendSpec{
		To:   w1.ID,
		Kind: "question",
		Body: "进展如何？",
	})
	if err != nil {
		t.Fatal(err)
	}

	// Counterexample P0-1: Another conversation sharing mux_local1 WITHOUT handle or native session
	// MUST resolve to "unresolved" and MUST NOT see w1's handle, jobs, sessions, or traces!
	unresSnap, err := s.InspectSelfContext(p, CollabReadOnlyIdentityInput{
		SessionKey: "mux_local1",
	})
	if err != nil {
		t.Fatal(err)
	}
	if unresSnap.IdentityState != "unresolved" || unresSnap.WorkerID != "" || unresSnap.Handle != "" || len(unresSnap.ActiveJobs) != 0 {
		t.Fatalf("mux_ shared bridge leaked worker state without handle: %+v", unresSnap)
	}

	// Unresolved AX submission on mux_local1 records actor only and 0 traces
	trID := s.Routes.Begin(p.Name, "local", "exec")
	s.Routes.BindAXScope(trID, w1.ID, "mux_local1", true, "collab", "board")
	s.Routes.End(trID, false)

	unresObs, _, err := s.RecordAXObservation(p, AXSubmitInput{
		SessionKey: "mux_local1",
		Body:       "未携带 handle 时的摩擦反馈",
	})
	if err != nil {
		t.Fatal(err)
	}
	if unresObs.GatewayContext.WorkerID != "" || unresObs.GatewayContext.IdentityKind != "unresolved" || len(unresObs.SanitizedTraces.Calls) != 0 {
		t.Fatalf("expected unresolved identity and 0 traces on mux_ without handle, got ctx=%+v traces=%+v", unresObs.GatewayContext, unresObs.SanitizedTraces)
	}

	// Spoofing ExplicitWorker without matching proof MUST return ErrDenied + EffectNone
	if _, spoofErr := s.InspectSelfContext(p, CollabReadOnlyIdentityInput{
		SessionKey:     "mux_local1",
		ExplicitWorker: w1.ID,
	}); !errors.Is(spoofErr, ErrDenied) || ErrorEffect(spoofErr) != EffectNone {
		t.Fatalf("expected ErrDenied with EffectNone on spoofed ExplicitWorker, got %v", spoofErr)
	}

	// Now inspect with valid handle: pure read-only continuity snapshot
	snap, err := s.InspectSelfContext(p, CollabReadOnlyIdentityInput{
		SessionKey: "mux_local1",
		ConvHandle: w1.SelfHandle(),
	})
	if err != nil {
		t.Fatal(err)
	}
	if snap.IdentityState != "resolved" || snap.WorkerID != w1.ID || snap.Handle != w1.SelfHandle() {
		t.Fatalf("unexpected resolved snapshot: %+v", snap)
	}
	if len(snap.ActiveJobs) != 2 {
		t.Fatalf("expected 2 active jobs (exec + rpc), got %+v", snap.ActiveJobs)
	}
	var sawExec, sawRPC bool
	for _, aj := range snap.ActiveJobs {
		if aj.ID == bgJob.ID && aj.Kind == "exec" && aj.HasCursor && aj.ResumeCursor == 0 {
			sawExec = true
		}
		if aj.ID == "mcpjob-ax-test-1" && aj.Kind == "rpc" && !aj.HasCursor {
			sawRPC = true
		}
	}
	if !sawExec || !sawRPC {
		t.Fatalf("unexpected active job cursor flags: %+v", snap.ActiveJobs)
	}
	if len(snap.OpenSessions) != 1 || snap.OpenSessions[0].ID != ptySess.ID {
		t.Fatalf("expected open PTY session, got %+v", snap.OpenSessions)
	}
	if snap.UnreadCount != 1 || len(snap.AwaitingReplies) != 1 || snap.AwaitingReplies[0].ID != msgDelivered.ID {
		t.Fatalf("unexpected mail counts: unread=%d awaiting=%+v", snap.UnreadCount, snap.AwaitingReplies)
	}

	// Verify ZERO side effects: CallSeq & LastSeenAt unchanged, and queued message is STILL queued!
	recheck, err := s.ResolveCollabIdentityReadOnly(p, CollabReadOnlyIdentityInput{ConvHandle: w1.SelfHandle()})
	if err != nil || recheck.Worker.CallSeq != beforeSeq || recheck.Worker.LastSeenAt != beforeSeen {
		t.Fatalf("InspectSelfContext mutated worker state: before=(%d,%d) after=(%d,%d)", beforeSeq, beforeSeen, recheck.Worker.CallSeq, recheck.Worker.LastSeenAt)
	}
	var msgState string
	if err := s.DB.QueryRow(`SELECT state FROM collab_messages WHERE id=?`, msgQueued.ID).Scan(&msgState); err != nil || msgState != "queued" {
		t.Fatalf("expected queued message %s untouched, got state=%s err=%v", msgQueued.ID, msgState, err)
	}

	// Counterexample P0-3: Revoking AllowPTY immediately hides the PTY session from InspectSelfContext
	if err := s.EditClientWithGrants(Admin, p.Name, "chatgpt", "ws", &ClientGrants{
		AllowPTY:     false,
		AllowedNodes: []string{"local"},
	}); err != nil {
		t.Fatal(err)
	}
	snapAfterRevoke, err := s.InspectSelfContext(p, CollabReadOnlyIdentityInput{ConvHandle: w1.SelfHandle()})
	if err != nil {
		t.Fatal(err)
	}
	if len(snapAfterRevoke.OpenSessions) != 0 {
		t.Fatalf("revoked PTY grant still exposed PTY session: %+v", snapAfterRevoke.OpenSessions)
	}
}

func TestAXRateLimitsHardCapRetentionTriageAndConcurrency(t *testing.T) {
	dir := t.TempDir()
	s, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	wsRoot := t.TempDir()
	if _, err := s.AddWorkspace(Admin, Workspace{Name: "ws", Root: wsRoot}); err != nil {
		t.Fatal(err)
	}
	tok, err := s.NewClient(Admin, "gemini", "ws")
	if err != nil {
		t.Fatal(err)
	}
	p, err := s.Auth(tok, "")
	if err != nil {
		t.Fatal(err)
	}
	s.CollabConnHeartbeat(p.Name, "conn_g1")
	w := s.TouchWorker(p, CollabTouchInput{
		SessionKey: "conn_g1",
		Task:       "压测限流",
	})

	// Worker limit: max 3 per 60s
	for i := 0; i < AXWorkerPerMinuteLimit; i++ {
		if _, _, err := s.RecordAXObservation(p, AXSubmitInput{
			SessionKey: "conn_g1",
			ConvHandle: w.SelfHandle(),
			Body:       fmt.Sprintf("摩擦记录 #%d", i+1),
		}); err != nil {
			t.Fatalf("submission %d failed unexpectedly: %v", i+1, err)
		}
	}
	if _, _, err := s.RecordAXObservation(p, AXSubmitInput{
		SessionKey: "conn_g1",
		ConvHandle: w.SelfHandle(),
		Body:       "第 4 条触发会话限流",
	}); !errors.Is(err, ErrAXRateLimited) || ErrorEffect(err) != EffectNone {
		t.Fatalf("expected ErrAXRateLimited with EffectNone, got %v (effect=%s)", err, ErrorEffect(err))
	}

	// Reopen Store on same directory: SQLite rolling window persists across daemon restart!
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s, err = Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	p, err = s.Auth(tok, "")
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.RecordAXObservation(p, AXSubmitInput{
		ConvHandle: w.SelfHandle(),
		Body:       "重启后仍在 60s 窗口内，依然限流",
	}); !errors.Is(err, ErrAXRateLimited) {
		t.Fatalf("expected SQLite rolling rate limit to survive restart, got %v", err)
	}

	// Client cannot read or triage AX observations (Admin-only)
	if _, err := s.ListAXObservations(p, AXQueryFilter{}); !errors.Is(err, ErrDenied) {
		t.Fatalf("expected ErrDenied for non-admin ListAXObservations, got %v", err)
	}
	if _, err := s.UpdateAXObservationTriage(p, "AX-F0001", AXTriagePatch{}); !errors.Is(err, ErrDenied) {
		t.Fatalf("expected ErrDenied for non-admin UpdateAXObservationTriage, got %v", err)
	}

	// Admin triage & Markdown export
	stAccepted := "accepted"
	ck := "reply-discoverability"
	loop := "loop2_simplify"
	notes := "统一采用就地下一步行动指引"
	ref := "8469dee"
	updated, err := s.UpdateAXObservationTriage(Admin, "AX-F0001", AXTriagePatch{
		Status:        &stAccepted,
		ClusterKey:    &ck,
		LoopLevel:     &loop,
		Scores:        map[string]int{"frequency": 4, "impact": 5},
		Notes:         &notes,
		ResolutionRef: &ref,
	})
	if err != nil || updated.OwnerTriage.Status != "accepted" || updated.OwnerTriage.Scores["impact"] != 5 {
		t.Fatalf("UpdateAXObservationTriage failed: %+v err=%v", updated, err)
	}
	md, err := s.ExportAXObservationsMarkdown(Admin, AXQueryFilter{Status: "accepted"})
	if err != nil || !strings.Contains(md, "AX-F0001") || !strings.Contains(md, "loop2_simplify") {
		t.Fatalf("unexpected Markdown export: %s err=%v", md, err)
	}

	// Hard cap 2,000 protection & eviction test:
	// Fill up to 2,000 rows using 2 expired dismissed rows + 1,995 accepted rows (plus existing 3 rows = 2,000).
	oldTs := time.Now().Add(-40 * 24 * time.Hour).UnixMilli()
	tx, err := s.DB.Begin()
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		if _, err := tx.Exec(`INSERT INTO ax_observations(created_at,actor,product_version,catalog_state,body,status,updated_at) VALUES(?,?,?,?,?,'dismissed',?)`,
			oldTs, "seed", Version, "unobserved", "old dismissed", oldTs); err != nil {
			tx.Rollback()
			t.Fatal(err)
		}
	}
	nowMs := time.Now().UnixMilli()
	for i := 0; i < AXObservationHardCap-5; i++ {
		if _, err := tx.Exec(`INSERT INTO ax_observations(created_at,actor,product_version,catalog_state,body,status,updated_at) VALUES(?,?,?,?,?,'accepted',?)`,
			nowMs, "seed", Version, "unobserved", "protected accepted item", nowMs); err != nil {
			tx.Rollback()
			t.Fatal(err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}

	// Concurrent Admin submissions under -race: 2 succeed by evicting the 2 old dismissed rows,
	// and once all 2,000 rows are non-evictable, remaining calls fail cleanly with ErrCapacity!
	var wg sync.WaitGroup
	errs := make([]error, 6)
	for i := 0; i < 6; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			_, _, errs[idx] = s.RecordAXObservation(Admin, AXSubmitInput{
				Body: fmt.Sprintf("并发容量边界测试 #%d", idx),
			})
		}(i)
	}
	wg.Wait()

	okCount, capCount := 0, 0
	for _, e := range errs {
		switch {
		case e == nil:
			okCount++
		case errors.Is(e, ErrCapacity) && ErrorEffect(e) == EffectNone:
			capCount++
		default:
			t.Fatalf("unexpected error under concurrent hard-cap test: %v", e)
		}
	}
	if okCount != 2 || capCount != 4 {
		t.Fatalf("expected 2 successes (evicting 2 old dismissed) and 4 ErrCapacity, got ok=%d cap=%d", okCount, capCount)
	}

	// Fail-closed SQL check: closing DB makes InspectSelfContext return error, never empty success
	_ = context.Background()
	_ = s.DB.Close()
	if _, closedErr := s.InspectSelfContext(p, CollabReadOnlyIdentityInput{ConvHandle: w.SelfHandle()}); closedErr == nil {
		t.Fatal("expected fail-closed error when DB is closed")
	}
}

func TestAXContextTimeoutAndStrictTraceAllowlists(t *testing.T) {
	s, _, p, _ := setupAXTestStore(t)
	s.CollabConnHeartbeat(p.Name, "conn_ctx")
	w := s.TouchWorker(p, CollabTouchInput{
		SessionKey: "conn_ctx",
		ConvHandle: "",
		Task:       "测试有界上下文与白名单",
	})
	w = s.TouchWorker(p, CollabTouchInput{
		SessionKey: "conn_ctx",
		ConvHandle: w.SelfHandle(),
	})

	// Register one real MCP server ("github") and bind two traces:
	// 1) valid mcp-github + known operation "mcp/tools"
	// 2) unregistered mcp-secretToken123 + arbitrary token-like operation "mt_cli_leak999"
	if _, err := s.AddMCPServer(Admin, MCPServer{Name: "github", Command: "echo"}); err != nil {
		t.Fatal(err)
	}
	id1 := s.Routes.Begin(p.Name, "local", "nodes")
	s.Routes.BindAXScope(id1, w.ID, "conn_ctx", true, "mcp-github", "mcp/tools")
	s.Routes.End(id1, false)

	id2 := s.Routes.Begin(p.Name, "local", "exec")
	s.Routes.BindAXScope(id2, w.ID, "conn_ctx", true, "mcp-secretToken123", "mt_cli_leak999")
	s.Routes.End(id2, true)

	obs, _, err := s.RecordAXObservationContext(context.Background(), p, AXSubmitInput{
		SessionKey: "conn_ctx",
		ConvHandle: w.SelfHandle(),
		Body:       "验证能力与操作白名单过滤",
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(obs.SanitizedTraces.Calls) != 2 {
		t.Fatalf("expected 2 traces, got %+v", obs.SanitizedTraces.Calls)
	}
	if obs.SanitizedTraces.Calls[0].Capability != "mcp-github" || obs.SanitizedTraces.Calls[0].Operation != "mcp/tools" {
		t.Fatalf("expected verified mcp-github + mcp/tools, got %+v", obs.SanitizedTraces.Calls[0])
	}
	if obs.SanitizedTraces.Calls[1].Capability != "unknown" || obs.SanitizedTraces.Calls[1].Operation != "other" {
		t.Fatalf("expected unverified capability/operation mapped to unknown/other, got %+v", obs.SanitizedTraces.Calls[1])
	}

	// Hold axSem to simulate lock contention; a 15ms piggyback context MUST return immediately with EffectNone.
	unlock, err := s.lockAX(context.Background())
	if err != nil {
		t.Fatal(err)
	}

	t0 := time.Now()
	shortCtx, cancel := context.WithTimeout(context.Background(), 15*time.Millisecond)
	defer cancel()
	_, _, ctxErr := s.RecordAXObservationContext(shortCtx, p, AXSubmitInput{
		SessionKey: "conn_ctx",
		ConvHandle: w.SelfHandle(),
		Piggyback:  true,
		Body:       "锁竞争超时不应阻塞主调用",
	})
	if !errors.Is(ctxErr, context.DeadlineExceeded) || ErrorEffect(ctxErr) != EffectNone {
		t.Fatalf("expected DeadlineExceeded with EffectNone, got err=%v effect=%s", ctxErr, ErrorEffect(ctxErr))
	}
	if elapsed := time.Since(t0); elapsed > 250*time.Millisecond {
		t.Fatalf("RecordAXObservationContext blocked too long under lock contention: %s", elapsed)
	}
	unlock()

	// Occupy the single SQLite pool connection BEFORE RecordAXObservationContext runs
	// (testing CurrentPrincipalContext / validObservedNodeContext / validObservedCapabilityContext
	// pre-tx pool contention!). Must fail closed within ctx budget with EffectNone!
	heldConn, err := s.DB.Conn(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer heldConn.Close()

	t1 := time.Now()
	poolCtx, poolCancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer poolCancel()
	_, _, poolErr := s.RecordAXObservationContext(poolCtx, p, AXSubmitInput{
		SessionKey: "conn_ctx",
		ConvHandle: w.SelfHandle(),
		Node:       "remote-unverified",
		Piggyback:  true,
		Body:       "单连接池被占用时前置鉴权读也必须受 ctx 约束并失败闭合",
	})
	if !errors.Is(poolErr, context.DeadlineExceeded) || ErrorEffect(poolErr) != EffectNone {
		t.Fatalf("expected DeadlineExceeded + EffectNone when DB pool connection is occupied, got err=%v effect=%s", poolErr, ErrorEffect(poolErr))
	}
	if elapsed := time.Since(t1); elapsed > 250*time.Millisecond {
		t.Fatalf("pre-tx DB read ignored ctx while pool connection was occupied: %s", elapsed)
	}
}

func TestCollabOwnerExplicitAckUnifiedSelfHUDAndBroadcastFanout(t *testing.T) {
	s, _, pChat, wsRoot := setupAXTestStore(t)

	tokGem, err := s.NewClientWithGrants(Admin, "gemini", "ws", ClientGrants{
		AllowPTY:     true,
		AllowedNodes: []string{"local"},
	})
	if err != nil {
		t.Fatal(err)
	}
	pGem, err := s.Auth(tokGem, "")
	if err != nil {
		t.Fatal(err)
	}
	tokIso, err := s.NewClientWithGrants(Admin, "isolated", "ws", ClientGrants{
		AllowPTY:       true,
		AllowedNodes:   []string{"local"},
		DisallowCollab: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	pIso, err := s.Auth(tokIso, "")
	if err != nil {
		t.Fatal(err)
	}

	s.CollabConnHeartbeat(pChat.Name, "conn_c1")
	s.CollabConnHeartbeat(pGem.Name, "conn_g1")
	s.CollabConnHeartbeat(pGem.Name, "conn_g2_done")
	s.CollabConnHeartbeat(pIso.Name, "conn_iso")

	wChat := s.TouchWorker(pChat, CollabTouchInput{SessionKey: "conn_c1", Cwd: wsRoot, ExplicitCwd: true, Task: "网关集成"})
	wChat = s.TouchWorker(pChat, CollabTouchInput{SessionKey: "conn_c1", ConvHandle: wChat.SelfHandle()})

	wGem := s.TouchWorker(pGem, CollabTouchInput{SessionKey: "conn_g1", Cwd: wsRoot, ExplicitCwd: true, Task: "引擎开发"})
	wGem = s.TouchWorker(pGem, CollabTouchInput{SessionKey: "conn_g1", ConvHandle: wGem.SelfHandle()})

	wDone := s.TouchWorker(pGem, CollabTouchInput{SessionKey: "conn_g2_done", Cwd: wsRoot, ExplicitCwd: true, Task: "已完工会话"})
	if _, err := s.CompleteWorkerTask(pGem, wDone.ID, "全部完工"); err != nil {
		t.Fatal(err)
	}
	wIso := s.TouchWorker(pIso, CollabTouchInput{SessionKey: "conn_iso", Cwd: wsRoot, ExplicitCwd: true, Task: "隔离会话"})

	// 1. Owner 'steer' message: NOT cleared by implicit AutoAckPriorDelivered;
	//    surfaces in BOTH HUD (OwnerUnacked) and Self (OwnerUnacked + Preview);
	//    cleared cleanly by explicit collab/ack with 0 AwaitingReply!
	steerMsg, _, err := s.SendCollabMessage(Admin, "owner", CollabSendSpec{
		To:   wGem.ID,
		Kind: "steer",
		Body: "主人最高引导：请不要停在半路",
	})
	if err != nil {
		t.Fatal(err)
	}
	claimed, _ := s.ClaimPiggybackEnvelope(pGem, wGem, false)
	s.FinalizeCollabClaims(claimed, wGem.ID, false)

	// Simulate next ordinary tool call advancing causal sequence -> AutoAckPriorDelivered MUST NOT clear owner steer!
	nextStartSeq := s.NextCollabCausalSeq()
	wGem = s.TouchWorker(pGem, CollabTouchInput{SessionKey: "conn_g1", ConvHandle: wGem.SelfHandle(), Tool: "exec"})
	if cleared := s.AutoAckPriorDelivered(wGem, nextStartSeq); cleared != 0 {
		t.Fatalf("AutoAckPriorDelivered falsely cleared %d owner message(s)", cleared)
	}

	hud1 := s.ComputeWorkerHUD(pGem, wGem, nil, "")
	if hud1.OwnerUnacked != 1 || hud1.FirstOwnerUnackedID != steerMsg.ID || hud1.AwaitingReply != 0 {
		t.Fatalf("expected OwnerUnacked=1 and AwaitingReply=0 after implicit call, got %+v", hud1)
	}
	if gotFmt := hud1.Format(); !strings.Contains(gotFmt, "owner_unacked=1("+steerMsg.ID+")") {
		t.Fatalf("unexpected HUD format for unacked owner steer: %s", gotFmt)
	}

	self1, err := s.InspectSelfContext(pGem, CollabReadOnlyIdentityInput{ConvHandle: wGem.SelfHandle()})
	if err != nil {
		t.Fatal(err)
	}
	if self1.TotalOwnerUnacked != 1 || len(self1.OwnerUnacked) != 1 || self1.OwnerUnacked[0].ID != steerMsg.ID || !strings.Contains(self1.OwnerUnacked[0].Preview, "请不要停在半路") {
		t.Fatalf("expected Self.OwnerUnacked with preview, got %+v", self1.OwnerUnacked)
	}

	// The owner instruction has been causally observed, but no explicit ACK
	// was sent: timeout must not flood the same text back into the inbox.
	s.RequeueExpiredInflightAt(time.Now().Add(CollabInflightTimeout + time.Second).UnixMilli())
	var state string
	var ackRequired int
	if err := s.DB.QueryRow("SELECT state,ack_required FROM collab_messages WHERE id=?", steerMsg.ID).Scan(&state, &ackRequired); err != nil || state != "delivered" || ackRequired != 1 {
		t.Fatalf("observed owner instruction requeued or falsely ACKed: %s %d %v", state, ackRequired, err)
	}

	// Explicit collab/ack confirms receipt of owner steer -> clears OwnerUnacked completely!
	if _, err := s.AcknowledgeCollabMessages(wGem, []string{steerMsg.ID}); err != nil {
		t.Fatal(err)
	}
	if hudAfterAck := s.ComputeWorkerHUD(pGem, wGem, nil, ""); !hudAfterAck.Empty() {
		t.Fatalf("expected empty HUD after explicit ack of owner steer, got %+v (%s)", hudAfterAck, hudAfterAck.Format())
	}

	// 2. Owner 'task' message: explicit collab/ack clears OwnerUnacked (receipt),
	//    while preserving AwaitingReply=1 until business collab/reply!
	taskMsg, _, err := s.SendCollabMessage(Admin, "owner", CollabSendSpec{
		To:   wGem.ID,
		Kind: "task",
		Body: "请完成前置鉴权 ctx 传播单测",
	})
	if err != nil {
		t.Fatal(err)
	}
	claimedTask, _ := s.ClaimPiggybackEnvelope(pGem, wGem, false)
	s.FinalizeCollabClaims(claimedTask, wGem.ID, false)

	hudTaskPre := s.ComputeWorkerHUD(pGem, wGem, nil, "")
	if hudTaskPre.OwnerUnacked != 1 || hudTaskPre.AwaitingReply != 1 {
		t.Fatalf("expected OwnerUnacked=1 and AwaitingReply=1 before ack, got %+v", hudTaskPre)
	}
	if _, err := s.AcknowledgeCollabMessages(wGem, []string{taskMsg.ID}); err != nil {
		t.Fatal(err)
	}
	hudTaskAcked := s.ComputeWorkerHUD(pGem, wGem, nil, "")
	if hudTaskAcked.OwnerUnacked != 0 || hudTaskAcked.AwaitingReply != 1 || hudTaskAcked.FirstReplyID != taskMsg.ID {
		t.Fatalf("expected OwnerUnacked=0 and AwaitingReply=1 after ack-only, got %+v", hudTaskAcked)
	}
	selfTaskAcked, err := s.InspectSelfContext(pGem, CollabReadOnlyIdentityInput{ConvHandle: wGem.SelfHandle()})
	if err != nil || selfTaskAcked.TotalOwnerUnacked != 0 || selfTaskAcked.TotalAwaitingReplies != 1 {
		t.Fatalf("expected Self TotalOwnerUnacked=0 & TotalAwaitingReplies=1 after ack-only, got %+v err=%v", selfTaskAcked, err)
	}
	if _, _, err := s.SendCollabMessage(pGem, "", CollabSendSpec{
		FromWorker: wGem.ID,
		ReplyTo:    taskMsg.ID,
		Kind:       "reply",
		Body:       "已完成并提交",
	}); err != nil {
		t.Fatal(err)
	}
	if hudTaskReplied := s.ComputeWorkerHUD(pGem, wGem, nil, ""); !hudTaskReplied.Empty() {
		t.Fatalf("expected empty HUD after business reply, got %+v", hudTaskReplied)
	}

	// 3. Broadcast to="*" live-room fan-out: both wChat and wGem receive independent copies
	//    (first reader never steals from peer!), while done & DisallowCollab workers get 0 copies,
	//    and request_id replay is strictly idempotent!
	bSpec := CollabSendSpec{
		RequestID: "bcast-req-01",
		To:        "*",
		Kind:      "question",
		Body:      "问一下所有在岗同伴：当前进展如何？",
	}
	bFirst, _, err := s.SendCollabMessage(Admin, "owner", bSpec)
	if err != nil {
		t.Fatal(err)
	}
	bReplay, bState, err := s.SendCollabMessage(Admin, "owner", bSpec)
	if err != nil || bState != "reused" || bReplay.ID != bFirst.ID {
		t.Fatalf("expected idempotent broadcast reuse (%s), got %+v state=%s err=%v", bFirst.ID, bReplay, bState, err)
	}

	cClaimed, _ := s.ClaimPiggybackEnvelope(pChat, wChat, false)
	s.FinalizeCollabClaims(cClaimed, wChat.ID, false)
	gClaimed, _ := s.ClaimPiggybackEnvelope(pGem, wGem, false)
	s.FinalizeCollabClaims(gClaimed, wGem.ID, false)
	dClaimed, _ := s.ClaimPiggybackEnvelope(pGem, wDone, false)
	iClaimed, _ := s.ClaimPiggybackEnvelope(pIso, wIso, false)

	if len(cClaimed) != 1 || len(gClaimed) != 1 || cClaimed[0].ID == gClaimed[0].ID {
		t.Fatalf("expected distinct per-recipient broadcast copies for chatgpt & gemini, got chat=%+v gem=%+v", cClaimed, gClaimed)
	}
	if len(dClaimed) != 0 {
		t.Fatalf("done worker should not receive room broadcast, got %+v", dClaimed)
	}
	// Note: owner direct messages bypass DisallowCollab, whereas peer broadcast must NOT reach DisallowCollab!
	_ = iClaimed
	if _, _, err := s.SendCollabMessage(pChat, "", CollabSendSpec{
		FromWorker: wChat.ID,
		To:         "*",
		Kind:       "note",
		Body:       "同伴群发通知",
	}); err != nil {
		t.Fatal(err)
	}
	gPeerBcast, _ := s.ClaimPiggybackEnvelope(pGem, wGem, false)
	s.FinalizeCollabClaims(gPeerBcast, wGem.ID, false)
	isoPeerBcast, _ := s.ClaimPiggybackEnvelope(pIso, wIso, false)
	if len(gPeerBcast) != 1 || len(isoPeerBcast) != 0 {
		t.Fatalf("expected peer broadcast to reach gemini (1) and exclude DisallowCollab isolated (0), got gem=%d iso=%d", len(gPeerBcast), len(isoPeerBcast))
	}
}

func TestCollabOwnerTransportRetryOnlyBeforeCausalObservation(t *testing.T) {
	s, _, p, _ := setupAXTestStore(t)
	w := s.TouchWorker(p, CollabTouchInput{SessionKey: "mux_retry", Task: "retry"})
	m, _, e := s.SendCollabMessage(Admin, "owner", CollabSendSpec{To: w.ID, Kind: "steer", Body: "unique owner instruction"})
	if e != nil {
		t.Fatal(e)
	}
	claims, _ := s.ClaimInboxEnvelope(p, w)
	s.FinalizeCollabClaims(claims, w.ID, false)
	var seq uint64
	if e = s.DB.QueryRow("SELECT delivered_seq FROM collab_messages WHERE id=?", m.ID).Scan(&seq); e != nil || seq == 0 {
		t.Fatal(seq, e)
	}
	check := func(want string, seen int) {
		t.Helper()
		var state string
		var v, ack int
		if e := s.DB.QueryRow("SELECT state,transport_seen,ack_required FROM collab_messages WHERE id=?", m.ID).Scan(&state, &v, &ack); e != nil || state != want || v != seen || ack != 1 {
			t.Fatalf("got %s/%d/%d err=%v want %s/%d/1", state, v, ack, e, want, seen)
		}
	}
	s.AutoAckPriorDelivered(w, seq)
	check("delivered", 0)
	s.RequeueExpiredInflightAt(time.Now().Add(CollabInflightTimeout + time.Second).UnixMilli())
	check("queued", 0)
	claims, _ = s.ClaimInboxEnvelope(p, w)
	s.FinalizeCollabClaims(claims, w.ID, false)
	s.AutoAckPriorDelivered(w, s.NextCollabCausalSeq())
	s.RequeueExpiredInflightAt(time.Now().Add(CollabInflightTimeout + time.Second).UnixMilli())
	check("delivered", 1)
	if n := s.ComputeWorkerHUD(p, w, nil, "").OwnerUnacked; n != 1 {
		t.Fatal(n)
	}
	if _, e = s.AcknowledgeCollabMessages(w, []string{m.ID}); e != nil {
		t.Fatal(e)
	}
	if n := s.ComputeWorkerHUD(p, w, nil, "").OwnerUnacked; n != 0 {
		t.Fatal(n)
	}
}
