package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"magterm/internal/engine"
)

func TestWaitingForHumanRestartSurvivalDeduplicationCapAndCAS(t *testing.T) {
	dir := t.TempDir()
	s, err := engine.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	SetOSIdleEnabledForTest(s, false)

	if _, err := s.AddWorkspace(engine.Admin, engine.Workspace{Name: "ws", Root: t.TempDir()}); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"agent-a", "agent-b"} {
		if _, err := s.NewClient(engine.Admin, name, "ws"); err != nil {
			t.Fatal(err)
		}
	}
	agentA := engine.Principal{Name: "agent-a", Workspace: "ws", Grants: engine.ClientGrants{AllowedNodes: []string{"local"}}}
	agentB := engine.Principal{Name: "agent-b", Workspace: "ws", Grants: engine.ClientGrants{AllowedNodes: []string{"local"}}}
	ctx := context.Background()

	// 1. Yield to waiting_for_human within 15ms (avoids cloud MCP 20s timeout)
	ask1Raw := `{"capability":"human","operation":"ask","wait_ms":15,"arguments":{"prompt":"请输入短信验证码","choices":["已扫码"],"allow_input":true}}`
	r1, err := Local(s, agentA)(ctx, "exec", json.RawMessage(ask1Raw))
	if err != nil {
		t.Fatal(err)
	}
	job1, _ := r1.Structured["job"].(string)
	if r1.Structured["state"] != engine.StateWaitingForHuman || !strings.HasPrefix(job1, "mcpjob-") {
		t.Fatalf("expected waiting_for_human mcpjob, got: %+v", r1)
	}

	// 2. Repeating the exact same question deduplicates to the existing open job without extra popup
	r1Dup, err := Local(s, agentA)(ctx, "exec", json.RawMessage(ask1Raw))
	if err != nil || r1Dup.Structured["job"] != job1 {
		t.Fatalf("expected same-question deduplication (%s), got %v %+v", job1, err, r1Dup)
	}

	// 3. Per-client cap of 3 open asks: 2nd and 3rd succeed; 4th is rejected with effect=none
	r2, err := Local(s, agentA)(ctx, "exec", json.RawMessage(`{"capability":"human","operation":"confirm","wait_ms":5,"arguments":{"prompt":"确认删除旧备份 A？"}}`))
	if err != nil {
		t.Fatal(err)
	}
	r3, err := Local(s, agentA)(ctx, "exec", json.RawMessage(`{"capability":"human","operation":"confirm","wait_ms":5,"arguments":{"prompt":"确认删除旧备份 B？"}}`))
	if err != nil {
		t.Fatal(err)
	}
	_, err4 := Local(s, agentA)(ctx, "exec", json.RawMessage(`{"capability":"human","operation":"confirm","wait_ms":5,"arguments":{"prompt":"第 4 个问题应被限流"}}`))
	if err4 == nil || engine.ErrorEffect(err4) != engine.EffectNone {
		t.Fatalf("expected 4th open ask rejected with effect=none, got: %v", err4)
	}

	// Cancel 3rd via io(signal="SIGTERM")
	job3, _ := r3.Structured["job"].(string)
	if _, err := Local(s, agentA)(ctx, "io", json.RawMessage(`{"id":"`+job3+`","signal":"SIGTERM"}`)); err != nil {
		t.Fatal(err)
	}
	_ = r2

	// 4. Simulate daemon restart: close Store, reopen, run RecoverMCPJobs -> waiting_for_human MUST survive!
	_ = s.Close()
	ResetGateCacheForDir(dir)

	s2, err := engine.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer s2.Close()
	SetOSIdleEnabledForTest(s2, false)
	if err := s2.RecoverMCPJobs(); err != nil {
		t.Fatal(err)
	}

	pending, err := s2.PendingHumanAsks("")
	if err != nil || len(pending) != 2 {
		t.Fatalf("expected 2 open waiting_for_human asks to survive daemon restart, got %d (%v)", len(pending), err)
	}

	// 5. Caller isolation: agent-b CANNOT read agent-a's waiting_for_human job via io
	if _, err := Local(s2, agentB)(ctx, "io", json.RawMessage(`{"id":"`+job1+`","wait_ms":10}`)); !errors.Is(err, engine.ErrDenied) {
		t.Fatalf("expected agent-b denied reading agent-a job, got: %v", err)
	}

	// 6. Concurrent single-winner CAS resolution over HTTP (desktop + mobile race: only 1 wins CAS!)
	adminTok, _ := s2.AdminToken()
	srv := httptest.NewServer(Server{Store: s2, AdminToken: adminTok}.Handler())
	defer srv.Close()

	var winners atomic.Int32
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			body, _ := json.Marshal(map[string]any{"approved": true, "reply": "839201"})
			req, _ := http.NewRequest(http.MethodPost, srv.URL+"/api/v1/human-asks/"+job1+"/answer", bytes.NewReader(body))
			req.Header.Set("Authorization", "Bearer "+adminTok)
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Errorf("answer HTTP error: %v", err)
				return
			}
			defer resp.Body.Close()
			var out struct {
				WonCAS bool `json:"won_cas"`
			}
			_ = json.NewDecoder(resp.Body).Decode(&out)
			if out.WonCAS {
				winners.Add(1)
			}
		}(i)
	}
	wg.Wait()
	if winners.Load() != 1 {
		t.Fatalf("expected exactly 1 CAS winner across 8 concurrent answers, got %d", winners.Load())
	}

	// 7. Originating agent-a resumes via existing io(id=job1) and receives the verification code!
	resumed, err := Local(s2, agentA)(ctx, "io", json.RawMessage(`{"id":"`+job1+`","wait_ms":100}`))
	if err != nil || resumed.IsError || !strings.Contains(resumed.Text, "839201") {
		t.Fatalf("expected agent-a to collect answer 839201 via io, got %v %+v", err, resumed)
	}
}
