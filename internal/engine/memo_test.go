package engine

import (
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
)

func TestMemoLifecycleIdempotencyAndRealCases(t *testing.T) {
	s, dir, pChat, wsRoot := setupAXTestStore(t)

	tokOps, err := s.NewClientWithGrants(Admin, "opsbot", "ws", ClientGrants{
		AllowPTY:     false,
		AllowedNodes: []string{"macserver", "aliyun-edge"},
	})
	if err != nil {
		t.Fatal(err)
	}
	pOps, err := s.Auth(tokOps, "")
	if err != nil {
		t.Fatal(err)
	}

	wChat := s.TouchWorker(pChat, CollabTouchInput{
		SessionKey:  "mux_chat",
		CallMeta:    map[string]any{"openai/session": "https://chatgpt.com/c/99999999-9999-9999-9999-999999999999"},
		Task:        "研发构建与发版",
		Cwd:         wsRoot,
		ExplicitCwd: true,
		Node:        "local",
	})

	// 1. Real Memo #1 requested by Owner: CI runner scheduling optimization (idempotent retry + conflict check).
	ciMemo, reused, err := s.AddMemo(pChat, MemoAddInput{
		RequestID: "req-ci-runner-opt-1",
		Identity: CollabReadOnlyIdentityInput{
			SessionKey: "mux_chat",
			CallMeta:   map[string]any{"openai/session": "https://chatgpt.com/c/99999999-9999-9999-9999-999999999999"},
		},
		Kind:     "ops",
		Title:    "CI runner 调度优化：区分忙碌与离线并避免重复触发",
		Body:     "45 秒固定回退会误伤在线忙碌的 macserver；应区分在线排队忙碌与真正离线，合理等待并合并连续推送的重复 CI。",
		WhenHint: "本波收口后",
	})
	if err != nil || reused {
		t.Fatalf("AddMemo failed: reused=%v err=%v", reused, err)
	}
	if ciMemo.Status != "open" || ciMemo.SourceWorker != wChat.ID || ciMemo.Workspace != "ws" || ciMemo.Node != "local" || ciMemo.Cwd != normCollabCwd(wsRoot) {
		t.Fatalf("unexpected captured memo metadata: %+v", ciMemo)
	}

	// Exact retry with same RequestID returns reused=true and identical ID.
	dupMemo, reused, err := s.AddMemo(pChat, MemoAddInput{
		RequestID: "req-ci-runner-opt-1",
		Identity: CollabReadOnlyIdentityInput{
			SessionKey: "mux_chat",
			CallMeta:   map[string]any{"openai/session": "https://chatgpt.com/c/99999999-9999-9999-9999-999999999999"},
		},
		Kind:     "ops",
		Title:    "CI runner 调度优化：区分忙碌与离线并避免重复触发",
		Body:     "45 秒固定回退会误伤在线忙碌的 macserver；应区分在线排队忙碌与真正离线，合理等待并合并连续推送的重复 CI。",
		WhenHint: "本波收口后",
	})
	if err != nil || !reused || dupMemo.ID != ciMemo.ID {
		t.Fatalf("expected idempotent reuse for %s, got reused=%v id=%s err=%v", ciMemo.ID, reused, dupMemo.ID, err)
	}
	// Mismatched payload with same RequestID must be rejected with EffectNone.
	if _, _, err := s.AddMemo(pChat, MemoAddInput{
		RequestID: "req-ci-runner-opt-1",
		Kind:      "ops",
		Title:     "篡改标题",
	}); err == nil {
		t.Fatal("expected request_id payload conflict error")
	}

	// 2. Real Memo #2: Remote server inspection agent (no workspace, remote node) records maintenance window update.
	opsMemo, _, err := s.AddMemo(pOps, MemoAddInput{
		Kind:     "ops",
		Title:    "停机窗口升级 macserver 容器镜像与内核补丁",
		Body:     "巡检发现待生效安全补丁，含临时凭据 Authorization: Bearer sk-1234567890abcdefghijklmnop 应自动脱敏",
		WhenHint: "周末停机窗口",
		Node:     "macserver",
	})
	if err != nil {
		t.Fatal(err)
	}
	if !opsMemo.Redacted || strings.Contains(opsMemo.Body, "sk-1234567890") {
		t.Fatalf("expected bearer token scrubbed in memo body, got redacted=%v body=%q", opsMemo.Redacted, opsMemo.Body)
	}

	// 3. Owner captures a global cross-project idea & updates lifecycle open -> triaged -> done; reopen persistence check.
	ownerIdea, _, err := s.AddMemo(Admin, MemoAddInput{
		AuthorSource: "mobile",
		Kind:         "idea",
		Title:        "手机端备忘列表支持按服务器节点快速筛选",
	})
	if err != nil {
		t.Fatal(err)
	}

	stTriaged := "triaged"
	if _, err := s.UpdateMemo(Admin, ciMemo.ID, MemoUpdateInput{Status: &stTriaged}); err != nil {
		t.Fatal(err)
	}
	stDone := "done"
	resNote := "已在 runner-routing.mjs 完成忙闲区分验收"
	doneMemo, err := s.UpdateMemo(pChat, ciMemo.ID, MemoUpdateInput{Status: &stDone, Resolution: &resNote})
	if err != nil || doneMemo.Status != "done" || doneMemo.ClosedAt == 0 || doneMemo.Resolution != resNote {
		t.Fatalf("unexpected done update: %+v err=%v", doneMemo, err)
	}

	// Verify persistence across Store reopen.
	_ = s.Close()
	s2, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer s2.Close()

	ownerList, err := s2.ListMemos(Admin, MemoListFilter{Status: "all"})
	if err != nil || len(ownerList.Items) != 3 {
		t.Fatalf("expected 3 total memos for Owner after reopen, got %+v err=%v", ownerList, err)
	}
	if ownerList.Counts["open"] != 2 || ownerList.Counts["done"] != 1 {
		t.Fatalf("unexpected Owner status counts: %+v", ownerList.Counts)
	}

	// AI agents cannot permanently DeleteMemo; only Owner can.
	if _, err := s2.DeleteMemo(pChat, ciMemo.ID); !errors.Is(err, ErrDenied) {
		t.Fatalf("expected ErrDenied on agent DeleteMemo, got %v", err)
	}
	removed, err := s2.DeleteMemo(Admin, ownerIdea.ID)
	if err != nil || !removed {
		t.Fatalf("expected Owner DeleteMemo removed=true, got %v %v", removed, err)
	}
}

func TestMemoWorkspaceAndNodeGrantBoundaries(t *testing.T) {
	s, _, pChat, _ := setupAXTestStore(t)
	otherWs := t.TempDir()
	if _, err := s.AddWorkspace(Admin, Workspace{Name: "ws_other", Root: otherWs}); err != nil {
		t.Fatal(err)
	}

	tokOther, err := s.NewClientWithGrants(Admin, "gemini_other", "ws_other", ClientGrants{
		AllowedNodes: []string{"local", "macserver"},
	})
	if err != nil {
		t.Fatal(err)
	}
	pOther, _ := s.Auth(tokOther, "")

	// pChat (ws, AllowedNodes=["local"]) cannot write to ws_other or macserver!
	if _, _, err := s.AddMemo(pChat, MemoAddInput{Title: "越权工作区", Workspace: "ws_other"}); !errors.Is(err, ErrDenied) {
		t.Fatalf("expected ErrDenied writing foreign workspace, got %v", err)
	}
	if _, _, err := s.AddMemo(pChat, MemoAddInput{Title: "越权节点", Node: "macserver"}); !errors.Is(err, ErrDenied) {
		t.Fatalf("expected ErrDenied writing disallowed node, got %v", err)
	}

	// pOther writes a memo in ws_other on macserver; Owner writes a global memo (Workspace="").
	mOther, _, err := s.AddMemo(pOther, MemoAddInput{
		Kind:  "ops",
		Title: "ws_other 专属维护备忘",
		Node:  "macserver",
	})
	if err != nil {
		t.Fatal(err)
	}
	mGlobalOwner, _, err := s.AddMemo(Admin, MemoAddInput{
		Kind:  "idea",
		Title: "主人全局私人备忘",
	})
	if err != nil {
		t.Fatal(err)
	}
	mOwnWs, _, err := s.AddMemo(Admin, MemoAddInput{
		Kind:      "followup",
		Title:     "ws 项目可见待办",
		Workspace: "ws",
		Node:      "local",
	})
	if err != nil {
		t.Fatal(err)
	}

	// pChat must ONLY see mOwnWs — never mOther or Owner's unscoped mGlobalOwner!
	chatList, err := s.ListMemos(pChat, MemoListFilter{Status: "active"})
	if err != nil {
		t.Fatal(err)
	}
	if len(chatList.Items) != 1 || chatList.Items[0].ID != mOwnWs.ID {
		t.Fatalf("expected pChat to see only %s, got %+v", mOwnWs.ID, chatList.Items)
	}
	if _, err := s.GetMemo(pChat, mOther.ID); !errors.Is(err, ErrDenied) {
		t.Fatalf("expected ErrDenied reading foreign workspace memo, got %v", err)
	}
	if _, err := s.GetMemo(pChat, mGlobalOwner.ID); !errors.Is(err, ErrDenied) {
		t.Fatalf("expected ErrDenied reading global owner memo from workspace-bound client, got %v", err)
	}

	// Dynamic node grant revocation on gemini_other immediately hides macserver memo!
	if err := s.EditClientWithGrants(Admin, "gemini_other", "Gemini Other", "ws_other", &ClientGrants{
		AllowedNodes: []string{"local"},
	}); err != nil {
		t.Fatal(err)
	}
	otherAfterRevoke, err := s.ListMemos(pOther, MemoListFilter{Status: "all"})
	if err != nil {
		t.Fatal(err)
	}
	if len(otherAfterRevoke.Items) != 0 {
		t.Fatalf("expected macserver memo hidden after node grant revocation, got %+v", otherAfterRevoke.Items)
	}
}

func TestMemoReplayAfterOwnerRescopeDenied(t *testing.T) {
	s, _, p, _ := setupAXTestStore(t)
	in := MemoAddInput{RequestID: "replay-after-move", Title: "original"}
	m, _, err := s.AddMemo(p, in)
	if err != nil {
		t.Fatal(err)
	}
	moved := "other-workspace"
	secret := "other scope content"
	if _, err = s.UpdateMemo(Admin, m.ID, MemoUpdateInput{Workspace: &moved, Body: &secret}); err != nil {
		t.Fatal(err)
	}
	if _, _, err = s.AddMemo(p, in); !errors.Is(err, ErrDenied) {
		t.Fatalf("replay leaked moved memo: %v", err)
	}
}

func TestMemoConcurrentQuotaAndReopen(t *testing.T) {
	s, _, p, _ := setupAXTestStore(t)
	var wg sync.WaitGroup
	results := make(chan error, 40)
	for i := 0; i < 40; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			_, _, e := s.AddMemo(p, MemoAddInput{Title: fmt.Sprintf("burst-%d", i)})
			results <- e
		}(i)
	}
	wg.Wait()
	close(results)
	ok, limited := 0, 0
	for e := range results {
		if e == nil {
			ok++
		} else if errors.Is(e, ErrMemoRateLimited) {
			limited++
		} else {
			t.Fatal(e)
		}
	}
	if ok != MemoActorPerMinuteLimit || limited != 40-MemoActorPerMinuteLimit {
		t.Fatalf("ok=%d limited=%d", ok, limited)
	}
	a, _, e := s.AddMemo(Admin, MemoAddInput{Title: "archived fixture"})
	if e != nil {
		t.Fatal(e)
	}
	archived := "archived"
	if _, e = s.UpdateMemo(Admin, a.ID, MemoUpdateInput{Status: &archived}); e != nil {
		t.Fatal(e)
	}
	// Seed the capacity boundary without expensive per-record audit calls.
	_, e = s.DB.Exec("WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i<?) INSERT INTO memos(id,title,author_kind,author_actor,created_at,updated_at) SELECT 'fixture-'||i,'fixture','owner','owner',1,1 FROM n", MemoHardCap-ok-1)
	if e != nil {
		t.Fatal(e)
	}
	results = make(chan error, 2)
	wg.Add(2)
	go func() { defer wg.Done(); _, _, e := s.AddMemo(Admin, MemoAddInput{Title: "last slot"}); results <- e }()
	go func() {
		defer wg.Done()
		open := "open"
		_, e := s.UpdateMemo(Admin, a.ID, MemoUpdateInput{Status: &open})
		results <- e
	}()
	wg.Wait()
	close(results)
	ok = 0
	for e := range results {
		if e == nil {
			ok++
		}
	}
	var n int
	if e = s.DB.QueryRow("SELECT COUNT(*) FROM memos WHERE status IN ('open','triaged')").Scan(&n); e != nil {
		t.Fatal(e)
	}
	if ok != 1 || n != MemoHardCap {
		t.Fatal(ok, n)
	}
}
