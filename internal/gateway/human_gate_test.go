package gateway

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"magterm/internal/engine"
)

func TestHumanGatePersistenceFailClosedAndResume(t *testing.T) {
	dir := t.TempDir()
	s, err := engine.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	SetOSIdleEnabledForTest(s, false)

	wsDir := t.TempDir()
	if _, err := s.AddWorkspace(engine.Admin, engine.Workspace{Name: "ws", Root: wsDir}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.NewClient(engine.Admin, "agent", "ws"); err != nil {
		t.Fatal(err)
	}
	agent := engine.Principal{Name: "agent", Workspace: "ws", Grants: engine.ClientGrants{AllowedNodes: []string{"local"}}}
	ctx := context.Background()

	// 1. Pause holds mutating call until Resume wakes it seamlessly.
	if _, err := ControlHumanGate(s, "pause"); err != nil {
		t.Fatal(err)
	}
	doneCh := make(chan error, 1)
	go func() {
		_, cErr := Local(s, agent)(ctx, "exec", json.RawMessage(`{"command":"echo resumed-ok","wait_ms":2000}`))
		doneCh <- cErr
	}()
	select {
	case err := <-doneCh:
		t.Fatalf("expected call to hold while paused, returned early: %v", err)
	case <-time.After(90 * time.Millisecond):
	}
	if _, err := ControlHumanGate(s, "resume"); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-doneCh:
		if err != nil {
			t.Fatalf("expected resumed call to succeed, got: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("resumed call timed out")
	}

	// 2. Stop persists across Store close + reopen; "resume" cannot unlock "stop", only "allow" can.
	if _, err := ControlHumanGate(s, "stop"); err != nil {
		t.Fatal(err)
	}
	_ = s.Close()
	ResetGateCacheForDir(dir)

	s2, err := engine.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer s2.Close()
	SetOSIdleEnabledForTest(s2, false)

	if !IsHumanGateStopped(s2) {
		t.Fatal("expected Stopped to survive daemon restart")
	}
	if _, err := ControlHumanGate(s2, "resume"); err != nil {
		t.Fatal(err)
	}
	if !IsHumanGateStopped(s2) {
		t.Fatal("resume must not unlock Stopped state")
	}
	_, stopErr := Local(s2, agent)(ctx, "exec", json.RawMessage(`{"command":"echo blocked"}`))
	if stopErr == nil || engine.ErrorEffect(stopErr) != engine.EffectNone {
		t.Fatalf("expected stopped refusal with effect=none, got: %v (effect=%q)", stopErr, engine.ErrorEffect(stopErr))
	}

	// 3. Corrupted agent-status.json must fail closed to Stopped: true.
	if err := os.WriteFile(filepath.Join(dir, "agent-status.json"), []byte("{corrupt"), 0600); err != nil {
		t.Fatal(err)
	}
	ResetGateCacheForDir(dir)
	if !IsHumanGateStopped(s2) {
		t.Fatal("corrupted agent-status.json must fail closed to Stopped")
	}

	// 4. Explicit "allow" unlocks and allows execution again.
	if _, err := ControlHumanGate(s2, "allow"); err != nil {
		t.Fatal(err)
	}
	rep, err := Local(s2, agent)(ctx, "exec", json.RawMessage(`{"command":"echo unlocked"}`))
	if err != nil || !strings.Contains(rep.Text, "unlocked") {
		t.Fatalf("expected execution after allow, got %v %+v", err, rep)
	}
}

func TestHumanGateStopCancelsInFlightCuaBatchAndVirtualDisplay(t *testing.T) {
	installMockCuaBinary(t)
	s, err := engine.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	SetOSIdleEnabledForTest(s, false)

	if _, err := s.AddWorkspace(engine.Admin, engine.Workspace{Name: "ws", Root: t.TempDir()}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.NewClient(engine.Admin, "agent", "ws"); err != nil {
		t.Fatal(err)
	}
	if err := s.SetCapabilityGrant(engine.Admin, "agent", "cua-driver", "local", true); err != nil {
		t.Fatal(err)
	}
	agent := engine.Principal{Name: "agent", Workspace: "ws", Grants: engine.ClientGrants{AllowedNodes: []string{"local"}}}
	ctx := context.Background()

	// Create virtual display + start slow CUA batch job
	if _, err := Local(s, agent)(ctx, "exec", json.RawMessage(`{"capability":"cua-driver","operation":"agent_display","arguments":{"action":"create"}}`)); err != nil {
		t.Fatal(err)
	}
	y, err := Local(s, agent)(ctx, "exec", json.RawMessage(`{"capability":"cua-driver","operation":"run_steps","wait_ms":20,"arguments":{"delay_ms":2000,"steps":[{"click":{"role":"button","name":"Run"}}]}}`))
	if err != nil {
		t.Fatal(err)
	}
	jobID, _ := y.Structured["job"].(string)
	if !strings.HasPrefix(jobID, "mcpjob-") {
		t.Fatalf("expected running mcpjob, got %+v", y)
	}

	adminTok, _ := s.AdminToken()
	srv := httptest.NewServer(Server{Store: s, AdminToken: adminTok}.Handler())
	defer srv.Close()

	// Trigger emergency Stop over HTTP API
	req, _ := http.NewRequest(http.MethodPost, srv.URL+"/api/v1/human-gate", bytes.NewReader([]byte(`{"op":"stop"}`)))
	req.Header.Set("Authorization", "Bearer "+adminTok)
	resp, err := http.DefaultClient.Do(req)
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("POST /api/v1/human-gate stop failed: %v %v", err, resp)
	}
	resp.Body.Close()

	// Virtual display cleaned up & in-flight MCP job cancelled within ~350ms
	if len(ActiveVirtualDisplays()) != 0 {
		t.Fatalf("expected virtual displays cleaned on stop, got %+v", ActiveVirtualDisplays())
	}
	deadline := time.Now().Add(1500 * time.Millisecond)
	for time.Now().Before(deadline) {
		j, jErr := s.MCPJob(engine.Admin, jobID)
		if jErr == nil && j.State == "cancelled" {
			return
		}
		time.Sleep(40 * time.Millisecond)
	}
	j, _ := s.MCPJob(engine.Admin, jobID)
	t.Fatalf("expected in-flight CUA job cancelled after Stop, got state=%q", j.State)
}

func TestPhysicalDisplayCourtesyYieldAndVirtualDisplayExemption(t *testing.T) {
	installMockCuaBinary(t)
	s, err := engine.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	SetOSIdleEnabledForTest(s, false)

	if _, err := s.AddWorkspace(engine.Admin, engine.Workspace{Name: "ws", Root: t.TempDir()}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.NewClient(engine.Admin, "agent", "ws"); err != nil {
		t.Fatal(err)
	}
	if err := s.SetCapabilityGrant(engine.Admin, "agent", "cua-driver", "local", true); err != nil {
		t.Fatal(err)
	}
	agent := engine.Principal{Name: "agent", Workspace: "ws", Grants: engine.ClientGrants{AllowedNodes: []string{"local"}}}
	ctx := context.Background()

	// Simulate active physical keyboard input right now
	RecordHumanInputAt(s, time.Now())

	// 1. Read-only get_window_state never blocks on human input.
	t0 := time.Now()
	if _, err := Local(s, agent)(ctx, "exec", json.RawMessage(`{"capability":"cua-driver","operation":"get_window_state","arguments":{"pid":1,"window_id":1}}`)); err != nil {
		t.Fatalf("read-only get_window_state should not block: %v", err)
	}
	if time.Since(t0) > 500*time.Millisecond {
		t.Fatalf("read-only call waited unexpectedly: %v", time.Since(t0))
	}

	// 2. Physical-screen mutating click with short wait_ms yields cleanly with effect=none.
	_, clickErr := Local(s, agent)(ctx, "exec", json.RawMessage(`{"capability":"cua-driver","operation":"type_text","wait_ms":70,"arguments":{"element_token":"s00000042:3","text":"hi"}}`))
	if clickErr == nil || engine.ErrorEffect(clickErr) != engine.EffectNone {
		t.Fatalf("expected physical courtesy yield with effect=none, got: %v (effect=%q)", clickErr, engine.ErrorEffect(clickErr))
	}

	// 3. Virtual display session is exempt from physical-screen courtesy wait!
	if _, err := Local(s, agent)(ctx, "exec", json.RawMessage(`{"capability":"cua-driver","operation":"agent_display","arguments":{"action":"create","session":"magterm-agent"}}`)); err != nil {
		t.Fatal(err)
	}
	RecordHumanInputAt(s, time.Now())
	t1 := time.Now()
	if _, err := Local(s, agent)(ctx, "exec", json.RawMessage(`{"capability":"cua-driver","operation":"type_text","wait_ms":200,"arguments":{"session":"magterm-agent","element_token":"s00000042:3","text":"bg-ok"}}`)); err != nil {
		t.Fatalf("virtual display session should not wait on physical keyboard: %v", err)
	}
	if time.Since(t1) > 600*time.Millisecond {
		t.Fatalf("virtual display action waited too long: %v", time.Since(t1))
	}

	// 4. Human input 4.86s ago waits ~140ms until 5s quiet window completes and then succeeds!
	RecordHumanInputAt(s, time.Now().Add(-4860*time.Millisecond))
	t2 := time.Now()
	if _, err := Local(s, agent)(ctx, "exec", json.RawMessage(`{"capability":"cua-driver","operation":"type_text","wait_ms":1000,"arguments":{"element_token":"s00000042:3","text":"after-quiet"}}`)); err != nil {
		t.Fatalf("expected action to succeed once 5s quiet reached: %v", err)
	}
	if time.Since(t2) < 100*time.Millisecond {
		t.Fatalf("expected ~140ms courtesy wait before acting, elapsed=%v", time.Since(t2))
	}
}

func TestAntiSelfApprovalLockBlocksRecentAgentOAuthConsent(t *testing.T) {
	s, err := engine.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	SetOSIdleEnabledForTest(s, false)

	if _, err := s.AddWorkspace(engine.Admin, engine.Workspace{Name: "ws", Root: t.TempDir()}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.NewClient(engine.Admin, "agent", "ws"); err != nil {
		t.Fatal(err)
	}
	agent := engine.Principal{Name: "agent", Workspace: "ws", Grants: engine.ClientGrants{AllowedNodes: []string{"local"}}}
	adminTok, _ := s.AdminToken()
	srv := httptest.NewServer(NewScopedMCPHandler(s, ""))
	defer srv.Close()

	// Register a dynamic OAuth client
	regBody := `{"client_name":"Test Connector","redirect_uris":["https://claude.ai/api/mcp/auth_callback"]}`
	regResp, err := http.Post(srv.URL+"/oauth/register", "application/json", strings.NewReader(regBody))
	if err != nil || regResp.StatusCode != 201 {
		t.Fatalf("DCR failed: %v %v", err, regResp)
	}
	var reg struct {
		ClientID string `json:"client_id"`
	}
	_ = json.NewDecoder(regResp.Body).Decode(&reg)
	regResp.Body.Close()

	verifier := "dBjftJeZ4CVP-mB92K27uhbUJU1p1r_wW1gFWFOEjXk"
	sum := sha256.Sum256([]byte(verifier))
	challenge := base64.RawURLEncoding.EncodeToString(sum[:])

	postApprove := func() *http.Response {
		form := url.Values{
			"response_type":         {"code"},
			"client_id":             {reg.ClientID},
			"redirect_uri":          {"https://claude.ai/api/mcp/auth_callback"},
			"code_challenge":        {challenge},
			"code_challenge_method": {"S256"},
			"state":                 {"xyz"},
			"decision":              {"approve"},
			"credential":            {adminTok},
		}
		cl := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
		resp, err := cl.PostForm(srv.URL+"/oauth/authorize", form)
		if err != nil {
			t.Fatal(err)
		}
		return resp
	}

	// 1. Quiet host -> OAuth approval succeeds with 302 redirect + code
	r1 := postApprove()
	r1.Body.Close()
	if r1.StatusCode != http.StatusFound || !strings.Contains(r1.Header.Get("Location"), "code=") {
		t.Fatalf("expected 302 code redirect when no agent acted, got status=%d loc=%s", r1.StatusCode, r1.Header.Get("Location"))
	}

	// 2. Local agent acts -> OAuth approval within 10s MUST be refused (403 Forbidden)!
	if _, err := Local(s, agent)(context.Background(), "exec", json.RawMessage(`{"command":"echo acting"}`)); err != nil {
		t.Fatal(err)
	}
	r2 := postApprove()
	r2.Body.Close()
	if r2.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 anti-self-approval block within 10s of agent action, got %d", r2.StatusCode)
	}
}

func TestDarwinHardwareHIDIdleProbe(t *testing.T) {
	if runtime.GOOS == "darwin" && !consoleOwnedByCurrentUser() {
		t.Skip("headless macOS session without active Aqua console")
	}
	if runtime.GOOS != "darwin" {
		t.Skip("darwin CoreGraphics HID probe test")
	}
	idle, ok := osPhysicalHumanIdle()
	if !ok || idle < 0 {
		t.Fatalf("expected CoreGraphics HID idle probe ok=true idle>=0, got ok=%v idle=%v", ok, idle)
	}
}
