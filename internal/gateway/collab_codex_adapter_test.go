package gateway

import (
	"bufio"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"magterm/internal/engine"
)

func TestHelperProcessCodexAppServer(t *testing.T) {
	if os.Getenv("MAGTERM_FAKE_CODEX_APP_SERVER") != "1" {
		return
	}
	wantThread := os.Getenv("FAKE_CODEX_THREAD_ID")
	wantStatus := os.Getenv("FAKE_CODEX_STATUS")
	if wantStatus == "" {
		wantStatus = "idle"
	}
	wantCwd := os.Getenv("FAKE_CODEX_CWD")
	holdTurnMs := 0
	if os.Getenv("FAKE_CODEX_HOLD_TURN") == "1" {
		holdTurnMs = 5000
	}
	logFile := os.Getenv("FAKE_CODEX_LOG_FILE")
	appendLog := func(line string) {
		if logFile == "" {
			return
		}
		f, err := os.OpenFile(logFile, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600)
		if err == nil {
			_, _ = f.WriteString(line + "\n")
			_ = f.Close()
		}
	}

	enc := json.NewEncoder(os.Stdout)
	sc := bufio.NewScanner(os.Stdin)
	sc.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		var req struct {
			ID     *int64          `json:"id"`
			Method string          `json:"method"`
			Params json.RawMessage `json:"params"`
		}
		if json.Unmarshal([]byte(line), &req) != nil {
			continue
		}
		appendLog(req.Method + ":" + string(req.Params))
		switch req.Method {
		case "initialize":
			_ = enc.Encode(map[string]any{"id": req.ID, "result": map[string]any{"userAgent": "fake-codex/0.174.0"}})
		case "initialized":
		case "thread/read":
			var p struct {
				ThreadID string `json:"threadId"`
			}
			_ = json.Unmarshal(req.Params, &p)
			if p.ThreadID != wantThread {
				_ = enc.Encode(map[string]any{"id": req.ID, "error": map[string]any{"code": -32600, "message": "thread not found"}})
				continue
			}
			_ = enc.Encode(map[string]any{
				"id": req.ID,
				"result": map[string]any{
					"thread": map[string]any{
						"id":     wantThread,
						"cwd":    wantCwd,
						"status": map[string]any{"type": wantStatus},
					},
				},
			})
		case "thread/resume":
			var p map[string]any
			_ = json.Unmarshal(req.Params, &p)
			if _, hasSandbox := p["sandbox"]; hasSandbox {
				_ = enc.Encode(map[string]any{"id": req.ID, "error": map[string]any{"code": -32602, "message": "unexpected sandbox override"}})
				continue
			}
			if _, hasApproval := p["approvalPolicy"]; hasApproval {
				_ = enc.Encode(map[string]any{"id": req.ID, "error": map[string]any{"code": -32602, "message": "unexpected approvalPolicy override"}})
				continue
			}
			resumeID := wantThread
			if os.Getenv("FAKE_CODEX_WRONG_RESUME") == "1" {
				resumeID = "99999999-abcd-1234-abcd-123456789abc"
			}
			_ = enc.Encode(map[string]any{"id": req.ID, "result": map[string]any{"thread": map[string]any{"id": resumeID}}})
		case "turn/start":
			turnID := "turn_fake_001"
			_ = enc.Encode(map[string]any{"id": req.ID, "result": map[string]any{"turn": map[string]any{"id": turnID}}})
			if holdTurnMs > 0 {
				time.Sleep(time.Duration(holdTurnMs) * time.Millisecond)
			}
			_ = enc.Encode(map[string]any{
				"method": "turn/completed",
				"params": map[string]any{
					"threadId": wantThread,
					"turn":     map[string]any{"id": turnID},
				},
			})
			if os.Getenv("FAKE_CODEX_FLOOD") == "1" {
				for i := 0; i < 128; i++ {
					_ = enc.Encode(map[string]any{"method": "noise", "params": map[string]any{"n": i}})
				}
			}
		}
	}
	os.Exit(0)
}

func newFakeCodexAdapter(t *testing.T, st *engine.Store, threadID, status, cwd string, hold bool, logFile string) *CodexCLIAdapter {
	t.Helper()
	env := append(os.Environ(),
		"MAGTERM_FAKE_CODEX_APP_SERVER=1",
		"FAKE_CODEX_THREAD_ID="+threadID,
		"FAKE_CODEX_STATUS="+status,
		"FAKE_CODEX_CWD="+cwd,
		"FAKE_CODEX_LOG_FILE="+logFile,
	)
	if hold {
		env = append(env, "FAKE_CODEX_HOLD_TURN=1")
	}
	a := NewCodexCLIAdapter(st, os.Args[0])
	a.Args = []string{"-test.run=^TestHelperProcessCodexAppServer$"}
	a.Env = env
	a.TurnTimeout = 10 * time.Second
	return a
}

func TestCodexCLIAdapterClosedLoopAndSafety(t *testing.T) {
	st, a, b, aid, bid := lifecycleFixture(t)
	wantUUID := "12345678-abcd-1234-abcd-123456789abc"
	otherUUID := "99999999-abcd-1234-abcd-123456789abc"
	logFile := filepath.Join(t.TempDir(), "codex-rpc.log")

	board, err := st.CollabBoard(engine.Admin, true, 10)
	if err != nil {
		t.Fatal(err)
	}
	var workerCwd string
	for _, w := range board.Workers {
		if w.ID == bid {
			workerCwd = w.Cwd
		}
	}

	if _, err := st.SetCollabLocator(engine.Admin, bid, "codex-cli", wantUUID, true); err != nil {
		t.Fatal(err)
	}
	if _, err := st.SetCollabBudget(engine.Admin, aid, bid, 5, 3600); err != nil {
		t.Fatal(err)
	}

	adapter := newFakeCodexAdapter(t, st, wantUUID, "idle", workerCwd, false, logFile)
	defer adapter.Close()
	st.RegisterCollabResumeAdapter("codex-cli", adapter)

	msg, _, err := st.SendCollabMessage(a, "", engine.CollabSendSpec{FromWorker: aid, To: bid, Kind: "task", Body: "run track 4 verification"})
	if err != nil {
		t.Fatal(err)
	}
	res, err := st.WakeCollabConversation(context.Background(), a, aid, bid, msg.ID)
	if err != nil {
		t.Fatal(err)
	}
	if res.State != "wake_dispatched" {
		t.Fatalf("expected wake_dispatched, got %+v", res)
	}

	rawLog, err := os.ReadFile(logFile)
	if err != nil {
		t.Fatal(err)
	}
	logStr := string(rawLog)
	if strings.Contains(logStr, "thread/start:") {
		t.Fatalf("production adapter must never call thread/start:\n%s", logStr)
	}
	if !strings.Contains(logStr, "thread/resume:") || !strings.Contains(logStr, "turn/start:") || !strings.Contains(logStr, msg.ID) {
		t.Fatalf("expected thread/resume and turn/start containing %s, got:\n%s", msg.ID, logStr)
	}

	inboxRep := reliabilityCall(t, Local(st, b), v2Context("b"), "exec", map[string]any{"capability": "collab", "operation": "inbox"})
	if !strings.Contains(inboxRep.Text, msg.ID) {
		t.Fatalf("expected inbox reply to contain %s, got %s", msg.ID, inboxRep.Text)
	}
	reliabilityCall(t, Local(st, b), v2Context("b"), "exec", map[string]any{"capability": "collab", "operation": "ack", "arguments": map[string]any{"message_ids": []string{msg.ID}}})
	var lifecycle string
	if err := st.DB.QueryRow("SELECT lifecycle FROM collab_wake_requests WHERE message_id=?", msg.ID).Scan(&lifecycle); err != nil {
		t.Fatal(err)
	}
	if lifecycle != "confirmed" {
		t.Fatalf("expected wake lifecycle=confirmed after explicit ACK, got %q", lifecycle)
	}

	busyAdapter := newFakeCodexAdapter(t, st, wantUUID, "active", workerCwd, false, "")
	defer busyAdapter.Close()
	st.RegisterCollabResumeAdapter("codex-cli", busyAdapter)
	msg2, _, err := st.SendCollabMessage(a, "", engine.CollabSendSpec{FromWorker: aid, To: bid, Kind: "task", Body: "do not interrupt active"})
	if err != nil {
		t.Fatal(err)
	}
	res2, err := st.WakeCollabConversation(context.Background(), a, aid, bid, msg2.ID)
	if err != nil || res2.State != "manual_notified" {
		t.Fatalf("expected active thread rejection -> manual_notified, got %+v err=%v", res2, err)
	}

	mismatchAdapter := newFakeCodexAdapter(t, st, wantUUID, "idle", "/tmp/some-other-project", false, "")
	defer mismatchAdapter.Close()
	if err := mismatchAdapter.Verify(context.Background(), engine.CollabResumeTarget{
		Worker: bid, Kind: "codex-cli", Locator: wantUUID, Cwd: "/tmp/expected-project",
	}); err == nil || !strings.Contains(err.Error(), "cwd mismatch") {
		t.Fatalf("expected cwd mismatch error, got %v", err)
	}

	if err := adapter.Verify(context.Background(), engine.CollabResumeTarget{
		Worker: bid, Kind: "codex-cli", Locator: otherUUID, Cwd: workerCwd,
	}); err == nil || !strings.Contains(err.Error(), "-32600") {
		t.Fatalf("expected unknown UUID -32600 error, got %v", err)
	}
}

func TestCodexCLIAdapterHumanGateStopKillsBackgroundTurn(t *testing.T) {
	st, _, _, _, bid := lifecycleFixture(t)
	wantUUID := "22222222-abcd-1234-abcd-123456789abc"
	if _, err := st.SetCollabLocator(engine.Admin, bid, "codex-cli", wantUUID, true); err != nil {
		t.Fatal(err)
	}
	board, err := st.CollabBoard(engine.Admin, true, 10)
	if err != nil {
		t.Fatal(err)
	}
	var cwd string
	for _, w := range board.Workers {
		if w.ID == bid {
			cwd = w.Cwd
		}
	}
	holdAdapter := newFakeCodexAdapter(t, st, wantUUID, "idle", cwd, true, "")
	defer holdAdapter.Close()
	st.RegisterCollabResumeAdapter("codex-cli", holdAdapter)

	msg, _, err := st.SendCollabMessage(engine.Admin, "owner", engine.CollabSendSpec{To: bid, Kind: "steer", Body: "long turn"})
	if err != nil {
		t.Fatal(err)
	}
	res, err := wakeCollabWithHumanGate(context.Background(), st, engine.Admin, "", bid, msg.ID)
	if err != nil || res.State != "wake_dispatched" {
		t.Fatalf("expected wake_dispatched, got %+v err=%v", res, err)
	}
	if !holdAdapter.hasActiveTurn(wantUUID) {
		t.Fatal("expected active background turn slot to be occupied")
	}
	if err := holdAdapter.Verify(context.Background(), engine.CollabResumeTarget{Kind: "codex-cli", Locator: wantUUID}); err == nil {
		t.Fatal("expected Verify to reject concurrent wake while turn is active")
	}

	if _, err := ControlHumanGate(st, "stop"); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(2 * time.Second)
	for holdAdapter.hasActiveTurn(wantUUID) && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	if holdAdapter.hasActiveTurn(wantUUID) {
		t.Fatal("ControlHumanGate(stop) failed to cancel and clean up live background codex turn")
	}
}

func TestCollabGlobalMaxAutoTurnsCircuitBreakerAndCapabilitiesHTTP(t *testing.T) {
	st, a, b, aid, bid := lifecycleFixture(t)
	wantUUID := "33333333-abcd-1234-abcd-123456789abc"
	if _, err := st.SetCollabLocator(engine.Admin, bid, "codex-cli", wantUUID, true); err != nil {
		t.Fatal(err)
	}
	if _, err := st.SetCollabBudget(engine.Admin, aid, bid, 10, 3600); err != nil {
		t.Fatal(err)
	}
	f := &fakeResumeAdapter{}
	st.RegisterCollabResumeAdapter("codex-cli", f)

	tok, err := st.AdminToken()
	if err != nil {
		t.Fatal(err)
	}
	h := Server{Store: st, AdminToken: tok}.Handler()

	req := httptest.NewRequest(http.MethodPut, "http://127.0.0.1:18780/api/v1/collab/wake-breaker", strings.NewReader(`{"max_auto_turns":2}`))
	req.Header.Set("Authorization", "Bearer "+tok)
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	if w.Code != 200 {
		t.Fatalf("PUT wake-breaker failed: %d %s", w.Code, w.Body.String())
	}

	dispatchAndAck := func(body string) engine.CollabWakeRequest {
		m, _, err := st.SendCollabMessage(a, "", engine.CollabSendSpec{FromWorker: aid, To: bid, Kind: "task", Body: body})
		if err != nil {
			t.Fatal(err)
		}
		r, err := st.WakeCollabConversation(context.Background(), a, aid, bid, m.ID)
		if err != nil {
			t.Fatal(err)
		}
		if r.State == "wake_dispatched" {
			reliabilityCall(t, Local(st, b), v2Context("b"), "exec", map[string]any{"capability": "collab", "operation": "inbox"})
			reliabilityCall(t, Local(st, b), v2Context("b"), "exec", map[string]any{"capability": "collab", "operation": "ack", "arguments": map[string]any{"message_ids": []string{m.ID}}})
		}
		return r
	}

	if r := dispatchAndAck("turn 1"); r.State != "wake_dispatched" {
		t.Fatalf("turn 1 expected wake_dispatched, got %+v", r)
	}
	if r := dispatchAndAck("turn 2"); r.State != "wake_dispatched" {
		t.Fatalf("turn 2 expected wake_dispatched, got %+v", r)
	}
	beforeVerifies := f.verifies.Load()
	if r := dispatchAndAck("turn 3 should trip"); r.State != "circuit_open" {
		t.Fatalf("turn 3 expected circuit_open, got %+v", r)
	}
	if f.verifies.Load() != beforeVerifies {
		t.Fatalf("tripped breaker must reject before calling adapter.Verify")
	}

	getReq := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:18780/api/v1/collab/wake-capabilities", nil)
	getReq.Header.Set("Authorization", "Bearer "+tok)
	gw := httptest.NewRecorder()
	h.ServeHTTP(gw, getReq)
	if gw.Code != 200 {
		t.Fatalf("GET wake-capabilities failed: %d %s", gw.Code, gw.Body.String())
	}
	var capResp struct {
		Capabilities []engine.CollabHostCapability `json:"capabilities"`
		Breaker      engine.CollabWakeBreaker      `json:"breaker"`
	}
	if err := json.Unmarshal(gw.Body.Bytes(), &capResp); err != nil {
		t.Fatal(err)
	}
	if !capResp.Breaker.Tripped || capResp.Breaker.UsedAutoTurns != 2 || capResp.Breaker.MaxAutoTurns != 2 {
		t.Fatalf("unexpected breaker state: %+v", capResp.Breaker)
	}
	foundCodex := false
	for _, c := range capResp.Capabilities {
		if c.HostKind == "codex-cli" && c.AdapterRegistered && c.Mode == "deterministic_resume" {
			foundCodex = true
		}
	}
	if !foundCodex {
		t.Fatalf("expected codex-cli deterministic_resume in capabilities: %+v", capResp.Capabilities)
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
	brk, err := reopened.CollabWakeBreakerStatus(engine.Admin)
	if err != nil || !brk.Tripped || brk.UsedAutoTurns != 2 || brk.MaxAutoTurns != 2 {
		t.Fatalf("expected breaker persisted across restart, got %+v err=%v", brk, err)
	}

	if brk, err := reopened.ResetCollabWakeBreaker(engine.Admin); err != nil || brk.Tripped || brk.UsedAutoTurns != 0 {
		t.Fatalf("expected reset breaker, got %+v err=%v", brk, err)
	}
}

func TestCodexCLIAdapterRealBinaryZeroTurnVerify(t *testing.T) {
	bin, err := exec.LookPath("codex")
	if err != nil {
		t.Skip("codex CLI not installed in PATH")
	}
	root := t.TempDir()
	home := filepath.Join(root, "home")
	codexHome := filepath.Join(home, ".codex")
	work := filepath.Join(root, "work")
	for _, d := range []string{home, codexHome, work} {
		if err := os.MkdirAll(d, 0700); err != nil {
			t.Fatal(err)
		}
	}
	adapter := NewCodexCLIAdapter(nil, bin)
	adapter.Env = []string{
		"HOME=" + home,
		"CODEX_HOME=" + codexHome,
		"PATH=" + os.Getenv("PATH"),
		"LANG=en_US.UTF-8",
	}
	defer adapter.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	err = adapter.Verify(ctx, engine.CollabResumeTarget{
		Worker:  "codex#1",
		Kind:    "codex-cli",
		Locator: "00000000-0000-0000-0000-000000000001",
		Cwd:     work,
	})
	if err == nil {
		t.Fatal("expected real codex app-server to reject unknown UUID")
	}
	if !strings.Contains(err.Error(), "-32600") {
		t.Fatalf("expected codex thread/read -32600 error, got: %v", err)
	}
}

func TestCodexCLIAdapterResumeIdentityAndFloodCleanup(t *testing.T) {
	st, _, _, _, _ := lifecycleFixture(t)
	thread := "44444444-abcd-1234-abcd-123456789abc"
	target := engine.CollabResumeTarget{Kind: "codex-cli", Locator: thread}
	logFile := filepath.Join(t.TempDir(), "rpc.log")
	bad := newFakeCodexAdapter(t, st, thread, "idle", "", false, logFile)
	bad.Env = append(bad.Env, "FAKE_CODEX_WRONG_RESUME=1")
	defer bad.Close()
	if err := bad.Resume(context.Background(), target, "test"); err == nil || !strings.Contains(err.Error(), "identity mismatch") {
		t.Fatal(err)
	}
	log, err := os.ReadFile(logFile)
	if err != nil || strings.Contains(string(log), "turn/start:") {
		t.Fatal(string(log), err)
	}
	a := newFakeCodexAdapter(t, st, thread, "idle", "", false, "")
	a.Env = append(a.Env, "FAKE_CODEX_FLOOD=1")
	defer a.Close()
	if err := a.Resume(context.Background(), target, "test"); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(3 * time.Second)
	for a.hasActiveTurn(thread) && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if a.hasActiveTurn(thread) {
		t.Fatal("notification flood blocked shutdown")
	}
}
func TestCodexCLIAdapterCloseDuringHandshake(t *testing.T) {
	st, _, _, _, _ := lifecycleFixture(t)
	thread := "55555555-abcd-1234-abcd-123456789abc"
	a := newFakeCodexAdapter(t, st, thread, "idle", "", true, "")
	finished := make(chan struct{})
	go func() {
		defer close(finished)
		_ = a.Resume(context.Background(), engine.CollabResumeTarget{Kind: "codex-cli", Locator: thread}, "test")
	}()
	deadline := time.Now().Add(2 * time.Second)
	for !a.hasActiveTurn(thread) && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	a.Close()
	if a.hasActiveTurn(thread) {
		t.Fatal("close returned while handshake active")
	}
	<-finished
	if err := a.Resume(context.Background(), engine.CollabResumeTarget{Kind: "codex-cli", Locator: thread}, "test"); err == nil {
		t.Fatal("closed adapter resumed")
	}
}
