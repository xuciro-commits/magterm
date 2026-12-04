package engine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"
)

func TestCollabContinuityOwnerExplicitBindAndCycleGuard(t *testing.T) {
	s, dir, pChat, wsRoot := setupAXTestStore(t)

	w1 := s.TouchWorker(pChat, CollabTouchInput{
		SessionKey:  "mux_chat",
		CallMeta:    map[string]any{"openai/session": "https://chatgpt.com/c/11111111-1111-1111-1111-111111111111"},
		Task:        "发布 v1.2.14",
		Cwd:         wsRoot,
		ExplicitCwd: true,
	})
	w2 := s.TouchWorker(pChat, CollabTouchInput{
		SessionKey: "mux_chat",
		CallMeta:   map[string]any{"openai/session": "https://chatgpt.com/c/22222222-2222-2222-2222-222222222222"},
		Task:       "分支续接核对",
	})
	w3 := s.TouchWorker(pChat, CollabTouchInput{
		SessionKey: "mux_chat",
		CallMeta:   map[string]any{"openai/session": "https://chatgpt.com/c/33333333-3333-3333-3333-333333333333"},
		Task:       "第二跳分支",
	})

	// Non-owner and delegated callers must be rejected with EffectNone.
	if _, err := s.BindCollabContinuity(pChat, CollabContinuityBindSpec{Predecessor: w1.ID, Successor: w2.ID}); !errors.Is(err, ErrDenied) {
		t.Fatalf("expected ErrDenied for non-owner bind, got %v", err)
	}
	delegated := Admin
	delegated.Delegated = true
	if _, err := s.BindCollabContinuity(delegated, CollabContinuityBindSpec{Predecessor: w1.ID, Successor: w2.ID}); !errors.Is(err, ErrDenied) {
		t.Fatalf("expected ErrDenied for delegated bind, got %v", err)
	}

	// Self-bind and missing workers must be rejected.
	if _, err := s.BindCollabContinuity(Admin, CollabContinuityBindSpec{Predecessor: w1.ID, Successor: w1.ID}); err == nil {
		t.Fatal("expected self-bind rejection")
	}
	if _, err := s.BindCollabContinuity(Admin, CollabContinuityBindSpec{Predecessor: "chatgpt#999", Successor: w2.ID}); err == nil {
		t.Fatal("expected missing predecessor rejection")
	}

	// Valid owner bind w1 -> w2 and w2 -> w3; cycle w3 -> w1 must be rejected!
	link12, err := s.BindCollabContinuity(Admin, CollabContinuityBindSpec{
		Predecessor: w1.ID,
		Successor:   w2.ID,
		Note:        "轮次满分支续接",
	})
	if err != nil {
		t.Fatal(err)
	}
	if link12.Predecessor != w1.ID || link12.Successor != w2.ID {
		t.Fatalf("unexpected link: %+v", link12)
	}
	if _, err := s.BindCollabContinuity(Admin, CollabContinuityBindSpec{Predecessor: w2.ID, Successor: w3.ID}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.BindCollabContinuity(Admin, CollabContinuityBindSpec{Predecessor: w3.ID, Successor: w1.ID}); err == nil {
		t.Fatal("expected transitive cycle w3 -> w1 to be rejected")
	}

	// Verify durable persistence across Store reopen.
	_ = s.Close()
	s2, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer s2.Close()

	got, ok, err := s2.GetCollabContinuityLink(w2.ID)
	if err != nil || !ok || got.Predecessor != w1.ID || got.Note != "轮次满分支续接" {
		t.Fatalf("expected persisted link after reopen, got ok=%v link=%+v err=%v", ok, got, err)
	}
	links, err := s2.ListCollabContinuityLinks()
	if err != nil || len(links) != 2 {
		t.Fatalf("expected 2 links, got %d (%v)", len(links), err)
	}
	removed, err := s2.UnbindCollabContinuity(Admin, w2.ID)
	if err != nil || !removed {
		t.Fatalf("expected unbind removed=true, got %v %v", removed, err)
	}
	if _, ok, _ := s2.GetCollabContinuityLink(w2.ID); ok {
		t.Fatal("expected link removed after unbind")
	}
}

func TestCollabContinuitySameActorBranchRollbackScenario(t *testing.T) {
	s, _, pChat, wsRoot := setupAXTestStore(t)

	tokGem, err := s.NewClientWithGrants(Admin, "gemini", "ws", ClientGrants{
		AllowPTY:       true,
		DisallowCollab: false,
		AllowedNodes:   []string{"local"},
	})
	if err != nil {
		t.Fatal(err)
	}
	pGem, err := s.Auth(tokGem, "")
	if err != nil {
		t.Fatal(err)
	}

	// Predecessor chatgpt#1 checks in with claims, executes release jobs, sends an outbound reply,
	// and accumulates unread/unacked obligations before hitting host turn limit.
	predMeta := map[string]any{"openai/session": "https://chatgpt.com/c/aaaa1111-1111-1111-1111-111111111111"}
	wPred, err := s.CheckinWorker(pChat, "mux_chat", predMeta, CollabCheckinSpec{
		Role:        "主干集成与发布",
		Summary:     "完成 v1.2.14 合并与发版",
		Claims:      []string{"internal/gateway/collab.go", "docs/ax-observation.md"},
		Cwd:         wsRoot,
		ExplicitCwd: true,
		Node:        "local",
	})
	if err != nil {
		t.Fatal(err)
	}
	wGem := s.TouchWorker(pGem, CollabTouchInput{
		SessionKey: "mux_gem",
		Task:       "Engine 连续性契约",
		Cwd:        wsRoot,
	})

	now := time.Now().UnixMilli()
	for i := 0; i < 6; i++ {
		j, err := s.Start(pChat, Spec{Workspace: "ws", Command: fmt.Sprintf("printf release_secret_%d", i)})
		if err != nil {
			t.Fatal(err)
		}
		s.BindTaskWorker(j.ID, wPred.ID, true, wsRoot)
		j, err = s.Wait(context.Background(), pChat, j.ID, 3000)
		if err != nil || j.State != "succeeded" {
			t.Fatalf("job %d state=%s err=%v", i, j.State, err)
		}
		if _, err := s.DB.Exec(`UPDATE jobs SET updated = ?, effect = 'maybe_mutated' WHERE id = ?`, now+int64(i), j.ID); err != nil {
			t.Fatal(err)
		}
	}

	// Predecessor outbound note & delivered owner message (unacked) + delivered peer task (awaiting reply) + stranded queued owner steer.
	if _, _, err := s.SendCollabMessage(pChat, "", CollabSendSpec{
		FromWorker: wPred.ID,
		To:         wGem.ID,
		Kind:       "note",
		Body:       "v1.2.14 Release 已发布完成，请勿重跑发版脚本",
	}); err != nil {
		t.Fatal(err)
	}
	ownerUnackedMsg, _, err := s.SendCollabMessage(Admin, "desktop", CollabSendSpec{
		To:   wPred.ID,
		Kind: "steer",
		Body: "把你和 Gemini 记忆里的东西交叉核对",
	})
	if err != nil {
		t.Fatal(err)
	}
	peerTaskMsg, _, err := s.SendCollabMessage(pGem, "", CollabSendSpec{
		FromWorker: wGem.ID,
		To:         wPred.ID,
		Kind:       "task",
		Body:       "请确认 4 留 1 账本 5 枪毙清单",
	})
	if err != nil {
		t.Fatal(err)
	}
	claimed, _ := s.ClaimInboxEnvelope(pChat, wPred)
	if len(claimed) != 2 {
		t.Fatalf("expected 2 claimed messages on predecessor, got %d", len(claimed))
	}
	s.FinalizeCollabClaims(claimed, wPred.ID, false)
	// Stranded owner steer sent AFTER predecessor hit turn cap (stays queued on wPred).
	strandedSteer, _, err := s.SendCollabMessage(Admin, "desktop", CollabSendSpec{
		To:   wPred.ID,
		Kind: "steer",
		Body: "何时需要刷新宿主 MCP 工具？",
	})
	if err != nil {
		t.Fatal(err)
	}

	// Branched session chatgpt#2 enters with a new native session URL.
	succMeta := map[string]any{"openai/session": "https://chatgpt.com/c/bbbb2222-2222-2222-2222-222222222222"}
	wSucc := s.TouchWorker(pChat, CollabTouchInput{
		SessionKey: "mux_chat",
		CallMeta:   succMeta,
		Task:       "恢复旧会话分支后的研发与发布进度",
	})
	if wSucc.ID == wPred.ID {
		t.Fatal("expected distinct worker badge for branched native session")
	}

	// 1. Unresolved mux caller without native ID or handle must return unresolved without allocating a worker.
	unres, err := s.InspectCollabContinuity(pChat, CollabContinuityQuery{
		Identity: CollabReadOnlyIdentityInput{SessionKey: "mux_chat"},
	})
	if err != nil || unres.IdentityState != "unresolved" || unres.Linked {
		t.Fatalf("expected unresolved unlinked snapshot, got %+v err=%v", unres, err)
	}

	// 2. Before owner bind: same actor MUST NOT auto-guess predecessor! Explicit predecessor probe must fail closed.
	unlinked, err := s.InspectCollabContinuity(pChat, CollabContinuityQuery{
		Identity: CollabReadOnlyIdentityInput{SessionKey: "mux_chat", CallMeta: succMeta},
	})
	if err != nil || unlinked.Linked || unlinked.Predecessor != nil {
		t.Fatalf("expected Linked=false before owner bind, got %+v err=%v", unlinked, err)
	}
	if _, err := s.InspectCollabContinuity(pChat, CollabContinuityQuery{
		Identity:    CollabReadOnlyIdentityInput{SessionKey: "mux_chat", CallMeta: succMeta},
		Predecessor: wPred.ID,
	}); !errors.Is(err, ErrDenied) {
		t.Fatalf("expected ErrDenied when probing unlinked predecessor, got %v", err)
	}

	// 3. Owner explicitly binds wPred -> wSucc.
	if _, err := s.BindCollabContinuity(Admin, CollabContinuityBindSpec{
		Predecessor: wPred.ID,
		Successor:   wSucc.ID,
		Note:        "从倒数第二轮分支续接",
	}); err != nil {
		t.Fatal(err)
	}

	seqBefore := wSucc.CallSeq
	snap, err := s.InspectCollabContinuity(pChat, CollabContinuityQuery{
		Identity: CollabReadOnlyIdentityInput{SessionKey: "mux_chat", CallMeta: succMeta},
	})
	if err != nil {
		t.Fatal(err)
	}
	if !snap.Linked || snap.Predecessor == nil || snap.Predecessor.WorkerID != wPred.ID {
		t.Fatalf("expected linked predecessor %s, got %+v", wPred.ID, snap)
	}
	if snap.Predecessor.Cwd != normCollabCwd(wsRoot) || len(snap.Predecessor.Claims) != 2 || snap.Predecessor.Role != "主干集成与发布" {
		t.Fatalf("unexpected mid-flight predecessor anchor: %+v", snap.Predecessor)
	}
	if len(snap.RecentTerminal) != 5 || !snap.MoreTerminal {
		t.Fatalf("expected 5 bounded terminal receipts with MoreTerminal=true, got len=%d more=%v", len(snap.RecentTerminal), snap.MoreTerminal)
	}
	if len(snap.QueuedMessages) != 1 || snap.QueuedMessages[0].ID != strandedSteer.ID {
		t.Fatalf("expected stranded owner steer %s, got %+v", strandedSteer.ID, snap.QueuedMessages)
	}
	if len(snap.OwnerUnacked) != 1 || snap.OwnerUnacked[0].ID != ownerUnackedMsg.ID {
		t.Fatalf("expected owner unacked %s, got %+v", ownerUnackedMsg.ID, snap.OwnerUnacked)
	}
	if len(snap.AwaitingReplies) != 1 || snap.AwaitingReplies[0].ID != peerTaskMsg.ID {
		t.Fatalf("expected awaiting reply %s, got %+v", peerTaskMsg.ID, snap.AwaitingReplies)
	}
	if len(snap.RecentOutbound) != 1 || snap.RecentOutbound[0].To != wGem.ID {
		t.Fatalf("expected recent outbound to %s, got %+v", wGem.ID, snap.RecentOutbound)
	}

	// Zero secret/handle/command leakage & zero mutation of successor claims or predecessor mailbox!
	rawJSON, _ := json.Marshal(snap)
	if strings.Contains(string(rawJSON), "release_secret_") {
		t.Fatal("raw command/stdout leaked in continuity snapshot")
	}
	if wPred.SelfHandle() != "" && strings.Contains(string(rawJSON), wPred.SelfHandle()) {
		t.Fatal("predecessor capability handle leaked in continuity snapshot")
	}
	selfSucc, err := s.InspectSelfContext(pChat, CollabReadOnlyIdentityInput{SessionKey: "mux_chat", CallMeta: succMeta})
	if err != nil {
		t.Fatal(err)
	}
	if len(selfSucc.Claims) != 0 {
		t.Fatalf("successor claims must not be auto-inherited: %v", selfSucc.Claims)
	}
	// When predecessor completes with DoneSummary, continuity reflects DoneSummary and released claims.
	if _, err := s.CompleteWorkerTask(pChat, wPred.ID, "v1.2.14 已正式发布，待本机守护进程热切"); err != nil {
		t.Fatal(err)
	}
	snapDone, err := s.InspectCollabContinuity(pChat, CollabContinuityQuery{
		Identity: CollabReadOnlyIdentityInput{SessionKey: "mux_chat", CallMeta: succMeta},
	})
	if err != nil || snapDone.Predecessor == nil || snapDone.Predecessor.DoneSummary == "" || len(snapDone.Predecessor.Claims) != 0 {
		t.Fatalf("expected DoneSummary and released claims after CompleteWorkerTask, got %+v err=%v", snapDone.Predecessor, err)
	}
	var strandedState, strandedTo string
	if err := s.DB.QueryRow(`SELECT state, to_worker FROM collab_messages WHERE id = ?`, strandedSteer.ID).Scan(&strandedState, &strandedTo); err != nil {
		t.Fatal(err)
	}
	if strandedState != "queued" || strandedTo != wPred.ID {
		t.Fatalf("predecessor mailbox must remain untouched on read-only continuity inspect, got state=%s to=%s", strandedState, strandedTo)
	}
	s.Collab.mu.Lock()
	afterSeq := s.Collab.workers[wSucc.ID].CallSeq
	s.Collab.mu.Unlock()
	if afterSeq != seqBefore {
		t.Fatalf("expected read-only inspect not to mutate CallSeq (%d -> %d)", seqBefore, afterSeq)
	}
}

func TestCollabContinuityCrossModelAndDynamicGrantRevocation(t *testing.T) {
	s, _, _, wsRoot := setupAXTestStore(t)
	otherWsRoot := t.TempDir()
	if _, err := s.AddWorkspace(Admin, Workspace{Name: "ws_other", Root: otherWsRoot}); err != nil {
		t.Fatal(err)
	}

	tokClaude, err := s.NewClientWithGrants(Admin, "claude", "ws", ClientGrants{
		AllowPTY:       true,
		DisallowCollab: false,
		AllowedNodes:   []string{"local", "edge-a"},
	})
	if err != nil {
		t.Fatal(err)
	}
	pClaude, _ := s.Auth(tokClaude, "")

	tokGem, err := s.NewClientWithGrants(Admin, "gemini", "ws", ClientGrants{
		AllowPTY:       true,
		DisallowCollab: false,
		AllowedNodes:   []string{"local"},
	})
	if err != nil {
		t.Fatal(err)
	}
	pGem, _ := s.Auth(tokGem, "")

	wClaude := s.TouchWorker(pClaude, CollabTouchInput{
		SessionKey:  "conn_claude",
		Task:        "跨节点构建",
		Cwd:         wsRoot,
		ExplicitCwd: true,
		Node:        "local",
	})
	wGem := s.TouchWorker(pGem, CollabTouchInput{
		SessionKey: "conn_gem",
		Task:       "跨模型接手",
		Cwd:        wsRoot,
	})

	// Shared-workspace local job (visible to gemini), disallowed-node job (hidden), other-workspace job (hidden),
	// claude's private RPC job (hidden from gemini!), and persistent PTY session (visible until AllowPTY=false).
	jLocal, err := s.Start(pClaude, Spec{Workspace: "ws", Command: "echo ok"})
	if err != nil {
		t.Fatal(err)
	}
	s.BindTaskWorker(jLocal.ID, wClaude.ID, true, wsRoot)
	_, _ = s.Wait(context.Background(), pClaude, jLocal.ID, 3000)

	now := time.Now().UnixMilli()
	if _, err := s.DB.Exec(`INSERT INTO jobs(id, workspace, actor, spec, state, exit_code, created, updated, mode, persistent, node)
		VALUES('job-edge-secret', 'ws', 'claude', '{}', 'succeeded', 0, ?, ?, 'exec', 0, 'edge-a')`, now, now+10); err != nil {
		t.Fatal(err)
	}
	s.BindTaskWorker("job-edge-secret", wClaude.ID, false, "")

	if _, err := s.DB.Exec(`INSERT INTO jobs(id, workspace, actor, spec, state, exit_code, created, updated, mode, persistent, node)
		VALUES('job-other-ws', 'ws_other', 'claude', '{}', 'succeeded', 0, ?, ?, 'exec', 0, 'local')`, now, now+11); err != nil {
		t.Fatal(err)
	}
	s.BindTaskWorker("job-other-ws", wClaude.ID, false, "")

	if _, err := s.DB.Exec(`INSERT INTO mcp_jobs(id, actor, node, capability, operation, revision, request_id, fingerprint, state, created, updated)
		VALUES('mcpjob-claude-priv', 'claude', 'local', 'priv', 'op', 1, '', '', 'succeeded', ?, ?)`, now, now+12); err != nil {
		t.Fatal(err)
	}
	s.BindTaskWorker("mcpjob-claude-priv", wClaude.ID, false, "")

	if _, err := s.DB.Exec(`INSERT INTO jobs(id, workspace, actor, spec, state, created, updated, mode, persistent, cwd, node)
		VALUES('sess-pty-1', 'ws', 'claude', '{}', 'running', ?, ?, 'pty', 1, ?, 'local')`, now, now, wsRoot); err != nil {
		t.Fatal(err)
	}
	s.BindTaskWorker("sess-pty-1", wClaude.ID, true, wsRoot)

	if _, err := s.BindCollabContinuity(Admin, CollabContinuityBindSpec{
		Predecessor: wClaude.ID,
		Successor:   wGem.ID,
		Note:        "Claude 账号受限后由 Gemini 跨模型接棒",
	}); err != nil {
		t.Fatal(err)
	}

	gemQuery := CollabContinuityQuery{
		Identity: CollabReadOnlyIdentityInput{ConvHandle: wGem.SelfHandle()},
	}
	snap, err := s.InspectCollabContinuity(pGem, gemQuery)
	if err != nil {
		t.Fatal(err)
	}
	if len(snap.RecentTerminal) != 1 || snap.RecentTerminal[0].ID != jLocal.ID {
		t.Fatalf("expected only shared-workspace local job %s, got %+v", jLocal.ID, snap.RecentTerminal)
	}
	if len(snap.OpenSessions) != 1 || snap.OpenSessions[0].ID != "sess-pty-1" {
		t.Fatalf("expected open PTY session visible while AllowPTY=true, got %+v", snap.OpenSessions)
	}

	// Revoke AllowPTY on gemini -> PTY session must vanish immediately.
	if err := s.EditClientWithGrants(Admin, "gemini", "Gemini", "ws", &ClientGrants{
		AllowPTY:       false,
		DisallowCollab: false,
		AllowedNodes:   []string{"local"},
	}); err != nil {
		t.Fatal(err)
	}
	snapNoPTY, err := s.InspectCollabContinuity(pGem, gemQuery)
	if err != nil {
		t.Fatal(err)
	}
	if len(snapNoPTY.OpenSessions) != 0 {
		t.Fatalf("expected PTY session hidden after AllowPTY=false, got %+v", snapNoPTY.OpenSessions)
	}

	// DisallowCollab on cross-actor successor -> AI cross-actor continuity read must fail closed with ErrDenied.
	if err := s.EditClientWithGrants(Admin, "gemini", "Gemini", "ws", &ClientGrants{
		AllowPTY:       false,
		DisallowCollab: true,
		AllowedNodes:   []string{"local"},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.InspectCollabContinuity(pGem, gemQuery); !errors.Is(err, ErrDenied) {
		t.Fatalf("expected ErrDenied for cross-actor continuity when DisallowCollab=true, got %v", err)
	}
}
