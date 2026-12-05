package engine

import (
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
)

func TestSendCollabMessagesExplicitMultiRecipientsAtomicityAndIdempotency(t *testing.T) {
	s, _, pChat, wsRoot := setupAXTestStore(t)

	tokGem, err := s.NewClientWithGrants(Admin, "gemini", "ws", ClientGrants{
		AllowPTY:     true,
		AllowedNodes: []string{"local"},
	})
	if err != nil {
		t.Fatal(err)
	}
	pGem, _ := s.Auth(tokGem, "")

	tokClaude, err := s.NewClientWithGrants(Admin, "claude", "ws", ClientGrants{
		AllowPTY:     true,
		AllowedNodes: []string{"local"},
	})
	if err != nil {
		t.Fatal(err)
	}
	pClaude, _ := s.Auth(tokClaude, "")

	tokIso, err := s.NewClientWithGrants(Admin, "isolated", "ws", ClientGrants{
		AllowPTY:       true,
		AllowedNodes:   []string{"local"},
		DisallowCollab: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	pIso, _ := s.Auth(tokIso, "")

	s.CollabConnHeartbeat(pChat.Name, "c_chat")
	s.CollabConnHeartbeat(pGem.Name, "c_gem")
	s.CollabConnHeartbeat(pClaude.Name, "c_claude")
	s.CollabConnHeartbeat(pIso.Name, "c_iso")

	wChat := s.TouchWorker(pChat, CollabTouchInput{SessionKey: "c_chat", Cwd: wsRoot, ExplicitCwd: true, Task: "网关集成"})
	wChat = s.TouchWorker(pChat, CollabTouchInput{SessionKey: "c_chat", ConvHandle: wChat.SelfHandle()})
	wGem := s.TouchWorker(pGem, CollabTouchInput{SessionKey: "c_gem", Cwd: wsRoot, ExplicitCwd: true, Task: "引擎实现"})
	wGem = s.TouchWorker(pGem, CollabTouchInput{SessionKey: "c_gem", ConvHandle: wGem.SelfHandle()})
	wClaude := s.TouchWorker(pClaude, CollabTouchInput{SessionKey: "c_claude", Cwd: wsRoot, ExplicitCwd: true, Task: "独立测试"})
	wClaude = s.TouchWorker(pClaude, CollabTouchInput{SessionKey: "c_claude", ConvHandle: wClaude.SelfHandle()})
	wIso := s.TouchWorker(pIso, CollabTouchInput{SessionKey: "c_iso", Cwd: wsRoot, ExplicitCwd: true, Task: "禁用协作"})

	countMessages := func() int {
		var n int
		if err := s.DB.QueryRow(`SELECT COUNT(1) FROM collab_messages`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}

	badCases := []CollabSendSpec{
		{FromWorker: wClaude.ID, To: wChat.ID, ToWorkers: []string{wGem.ID}, Body: "both to and to_workers"},
		{FromWorker: wClaude.ID, ReplyTo: "cm_fake", ToWorkers: []string{wChat.ID, wGem.ID}, Body: "reply_to + to_workers"},
		{FromWorker: wClaude.ID, ToWorkers: []string{wChat.ID, "gemini"}, Body: "ambiguous client name without #slot"},
		{FromWorker: wClaude.ID, ToWorkers: []string{wChat.ID, "*"}, Body: "wildcard inside to_workers"},
		{FromWorker: wClaude.ID, ToWorkers: []string{wChat.ID, "gemini#99"}, Body: "non-existent worker slot"},
		{FromWorker: wClaude.ID, ToWorkers: []string{wChat.ID, wClaude.ID}, Body: "self included in peer recipients"},
		{FromWorker: wClaude.ID, ToWorkers: []string{wChat.ID, wIso.ID}, Body: "second recipient disallows collab"},
	}
	for idx, tc := range badCases {
		if _, err := s.SendCollabMessages(pClaude, "", tc); err == nil || ErrorEffect(err) != EffectNone {
			t.Fatalf("case %d (%s): expected EffectNone rejection, got err=%v effect=%s", idx, tc.Body, err, ErrorEffect(err))
		}
		if got := countMessages(); got != 0 {
			t.Fatalf("case %d (%s): partial write leaked %d row(s)", idx, tc.Body, got)
		}
	}

	tooMany := make([]string, CollabMaxExplicitRecipients+1)
	for i := range tooMany {
		tooMany[i] = fmt.Sprintf("chatgpt#%d", i+1)
	}
	if _, err := s.SendCollabMessages(Admin, "owner", CollabSendSpec{ToWorkers: tooMany, Body: "too many"}); err == nil || ErrorEffect(err) != EffectNone {
		t.Fatalf("expected EffectNone on >%d recipients, got %v", CollabMaxExplicitRecipients, err)
	}

	if _, err := s.SetCollabBudget(Admin, wClaude.ID, wChat.ID, 2, 120); err != nil {
		t.Fatal(err)
	}
	if _, err := s.SetCollabBudget(Admin, wClaude.ID, wGem.ID, 1, 120); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		if _, _, err := s.SendCollabMessage(pClaude, "", CollabSendSpec{FromWorker: wClaude.ID, To: wGem.ID, Body: fmt.Sprintf("use-%d", i)}); err != nil {
			t.Fatal(err)
		}
	}
	beforeCount := countMessages()
	if _, err := s.SendCollabMessages(pClaude, "", CollabSendSpec{
		FromWorker: wClaude.ID,
		ToWorkers:  []string{wChat.ID, wGem.ID},
		Body:       "原子回滚测试：第二个目标额度耗尽，第一个目标也不得写入或扣减额度",
	}); err == nil || ErrorEffect(err) != EffectNone {
		t.Fatalf("expected budget exhaustion with EffectNone, got %v", err)
	}
	if afterCount := countMessages(); afterCount != beforeCount {
		t.Fatalf("atomic rollback failed: row count changed %d -> %d", beforeCount, afterCount)
	}
	budgets, _ := s.CollabBudgets(Admin)
	for _, b := range budgets {
		if (b.A == wClaude.ID && b.B == wChat.ID) || (b.A == wChat.ID && b.B == wClaude.ID) {
			if b.MessagesUsed != 0 {
				t.Fatalf("first recipient's pair budget was not rolled back on batch failure: %+v", b)
			}
		}
	}
	_, _ = s.SetCollabBudget(Admin, wClaude.ID, wGem.ID, 5, 120)
	preClaimed, _, claimErr := s.ClaimPiggybackEnvelope(pGem, wGem, false)
	if claimErr != nil {
		t.Fatal(claimErr)
	}
	s.FinalizeCollabClaims(preClaimed, wGem.ID, false)

	waitCh, releaseWait, _ := s.RegisterCollabWaiter(pGem.Name, wGem.ID, wsRoot, true)
	defer releaseWait()

	spec := CollabSendSpec{
		RequestID:  "multi-req-001",
		FromWorker: wClaude.ID,
		ToWorkers:  []string{wChat.ID, wGem.ID, wChat.ID},
		Kind:       "review",
		Body:       "请两位联合审查 v1.2.14 多人定向契约",
	}
	res, err := s.SendCollabMessages(pClaude, "", spec)
	if err != nil {
		t.Fatalf("SendCollabMessages failed: %v", err)
	}
	select {
	case <-waitCh:
	default:
		t.Fatal("expected waiter on wGem to be woken by multi-recipient send")
	}
	releaseWait()

	if res.State != "sent" || !strings.HasPrefix(res.ThreadID, "th_group_") || len(res.Recipients) != 2 {
		t.Fatalf("unexpected SendCollabResult: %+v", res)
	}
	if res.Recipients[0].ToWorker != wChat.ID || res.Recipients[0].DeliveryState != "dormant_queued" {
		t.Fatalf("unexpected recipient[0]: %+v", res.Recipients[0])
	}
	if res.Recipients[1].ToWorker != wGem.ID || res.Recipients[1].DeliveryState != "woke_waiter" {
		t.Fatalf("unexpected recipient[1]: %+v", res.Recipients[1])
	}
	if res.Delivery != "woke_waiter" || res.Recipients[0].MessageID == res.Recipients[1].MessageID {
		t.Fatalf("expected distinct message IDs and aggregated woke_waiter, got %+v", res)
	}

	rowsBeforeReplay := countMessages()
	replay, err := s.SendCollabMessages(pClaude, "", CollabSendSpec{
		RequestID:  "multi-req-001",
		FromWorker: wClaude.ID,
		ToWorkers:  []string{wGem.ID, wChat.ID, wGem.ID},
		Kind:       "review",
		Body:       "请两位联合审查 v1.2.14 多人定向契约",
	})
	if err != nil || replay.State != "reused" || len(replay.Recipients) != 2 {
		t.Fatalf("idempotent replay failed: %+v err=%v", replay, err)
	}
	if replay.Recipients[0].MessageID != res.Recipients[0].MessageID || replay.Recipients[1].MessageID != res.Recipients[1].MessageID {
		t.Fatalf("replay recipient IDs mismatched: %+v vs %+v", replay.Recipients, res.Recipients)
	}
	if countMessages() != rowsBeforeReplay {
		t.Fatal("idempotent replay inserted duplicate rows")
	}

	if _, cErr := s.SendCollabMessages(pClaude, "", CollabSendSpec{
		RequestID:  "multi-req-001",
		FromWorker: wClaude.ID,
		ToWorkers:  []string{wChat.ID},
		Kind:       "review",
		Body:       "请两位联合审查 v1.2.14 多人定向契约",
	}); !errors.Is(cErr, ErrRequestConflict) || ErrorEffect(cErr) != EffectNone {
		t.Fatalf("expected ErrRequestConflict on changed ToWorkers, got %v", cErr)
	}
	if _, _, cErr2 := s.SendCollabMessage(pClaude, "", CollabSendSpec{
		RequestID:  "multi-req-001",
		FromWorker: wClaude.ID,
		To:         wChat.ID,
		Kind:       "review",
		Body:       "请两位联合审查 v1.2.14 多人定向契约",
	}); !errors.Is(cErr2, ErrRequestConflict) || ErrorEffect(cErr2) != EffectNone {
		t.Fatalf("expected ErrRequestConflict when switching ToWorkers -> To with same RequestID, got %v", cErr2)
	}

	chatClaimed, _, claimErr := s.ClaimPiggybackEnvelope(pChat, wChat, false)

	if claimErr != nil {
		t.Fatal(claimErr)
	}
	s.FinalizeCollabClaims(chatClaimed, wChat.ID, false)
	if len(chatClaimed) != 1 || chatClaimed[0].ID != res.Recipients[0].MessageID {
		t.Fatalf("unexpected claimed mail for chatgpt: %+v", chatClaimed)
	}
	if _, err := s.AcknowledgeCollabMessages(wChat, []string{res.Recipients[0].MessageID}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.SendCollabMessage(pChat, "", CollabSendSpec{
		FromWorker: wChat.ID,
		ReplyTo:    res.Recipients[0].MessageID,
		Body:       "网关侧审查通过",
	}); err != nil {
		t.Fatal(err)
	}

	hudGem := s.ComputeWorkerHUD(pGem, wGem, nil, "")
	if hudGem.Unread != 1 || hudGem.FirstUnreadID != res.Recipients[1].MessageID {
		t.Fatalf("expected gemini#1 copy to remain unread/queued, got HUD=%+v", hudGem)
	}
	gemClaimed, _, claimErr := s.ClaimPiggybackEnvelope(pGem, wGem, false)
	if claimErr != nil {
		t.Fatal(claimErr)
	}
	s.FinalizeCollabClaims(gemClaimed, wGem.ID, false)
	if len(gemClaimed) != 1 || gemClaimed[0].ID != res.Recipients[1].MessageID {
		t.Fatalf("expected gemini#1 to claim its own independent copy, got %+v", gemClaimed)
	}

	if _, err := s.SetCollabBudget(Admin, wClaude.ID, wChat.ID, 3, 120); err != nil {
		t.Fatal(err)
	}
	if _, err := s.SetCollabBudget(Admin, wClaude.ID, wGem.ID, 3, 120); err != nil {
		t.Fatal(err)
	}
	curBudgets, _ := s.CollabBudgets(Admin)
	for _, b := range curBudgets {
		if _, err := s.RenewCollabBudget(Admin, b.A, b.B, b.Generation); err != nil {
			t.Fatal(err)
		}
	}

	const workersN = 8
	var wg sync.WaitGroup
	results := make([]CollabSendResult, workersN)
	errs := make([]error, workersN)
	for i := 0; i < workersN; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			order := []string{wChat.ID, wGem.ID}
			if idx%2 == 1 {
				order = []string{wGem.ID, wChat.ID}
			}
			results[idx], errs[idx] = s.SendCollabMessages(pClaude, "", CollabSendSpec{
				RequestID:  "concurrent-multi-req-02",
				FromWorker: wClaude.ID,
				ToWorkers:  order,
				Kind:       "contract",
				Body:       "并发幂等与逐接收方预算扣减验证",
			})
		}(i)
	}
	wg.Wait()

	sentCnt, reusedCnt := 0, 0
	for i := 0; i < workersN; i++ {
		if errs[i] != nil {
			t.Fatalf("goroutine %d failed: %v", i, errs[i])
		}
		if len(results[i].Recipients) != 2 {
			t.Fatalf("goroutine %d missing recipients: %+v", i, results[i])
		}
		switch results[i].State {
		case "sent":
			sentCnt++
		case "reused":
			reusedCnt++
		default:
			t.Fatalf("unexpected state %q", results[i].State)
		}
	}
	if sentCnt != 1 || reusedCnt != workersN-1 {
		t.Fatalf("expected 1 sent and %d reused, got sent=%d reused=%d", workersN-1, sentCnt, reusedCnt)
	}
	afterBudgets, _ := s.CollabBudgets(Admin)
	for _, b := range afterBudgets {
		if b.MessagesUsed != 1 {
			t.Fatalf("expected each recipient pair budget to consume strictly 1 message across %d concurrent retries, got %+v", workersN, b)
		}
	}
}
