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

func installMockGlassBinary(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	logPath := filepath.Join(dir, "glass.log")
	binPath := filepath.Join(dir, "mock-glass")
	script := `#!/usr/bin/env python3
import json, os, sys

log_file = os.environ.get("MOCK_GLASS_LOG", "")
if log_file:
    with open(log_file, "a", encoding="utf-8") as f:
        f.write(json.dumps(sys.argv[1:]) + "\n")

args = sys.argv[1:]
if args and args[0] == "status":
    print(json.dumps({"running": True, "remote_ready": True, "status": {"capturing": True, "accessibility": True}}))
    sys.exit(0)

if args and args[0] == "link":
    if "--revoke" in args:
        print(json.dumps({"revoked": True}))
        sys.exit(0)
    print(json.dumps({
        "id": "glpass_99",
        "url": "https://glassdesk.dev/app#secret_one_time_credential_xyz",
        "summary": "Works once within 15m, grants 30m access.",
        "link_expires": 1999999999
    }))
    sys.exit(0)

sys.exit(1)
`
	if err := os.WriteFile(binPath, []byte(script), 0755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("MAGTERM_GLASS_BIN", binPath)
	t.Setenv("MOCK_GLASS_LOG", logPath)
	return logPath
}

func TestGlassSidecarPrivateOwnerTakeoverAndAutoRevoke(t *testing.T) {
	logPath := installMockGlassBinary(t)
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
	ctx := context.Background()

	// 1. Discover lists glass sidecar without proxy_allowed=true bloat
	disc, err := Local(s, agent)(ctx, "nodes", json.RawMessage(`{"action":"discover"}`))
	if err != nil || !strings.Contains(disc.Text, `"id":"glass"`) {
		t.Fatalf("expected glass sidecar discovered on wall, got %v %+v", err, disc)
	}

	// 2. Agent calls request_takeover -> secret Glass URL MUST NOT leak into Agent's reply!
	rep, err := Local(s, agent)(ctx, "exec", json.RawMessage(`{"capability":"glass","operation":"request_takeover","wait_ms":15,"arguments":{"prompt":"图形滑块卡住，请用 iPad 滑一下","duration":"30m","anywhere":true}}`))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(rep.Text, "secret_one_time_credential_xyz") {
		t.Fatalf("SECURITY LEAK: Glass credential URL leaked into Agent tool output: %s", rep.Text)
	}
	rawStruct, _ := json.Marshal(rep.Structured)
	if strings.Contains(string(rawStruct), "secret_one_time_credential_xyz") {
		t.Fatalf("SECURITY LEAK: Glass credential URL leaked into Agent structured output: %s", string(rawStruct))
	}
	jobID, _ := rep.Structured["job"].(string)
	if rep.Structured["state"] != engine.StateWaitingForHuman || rep.Structured["glass_link_delivered_to_owner"] != true {
		t.Fatalf("expected waiting_for_human with glass_link_delivered_to_owner=true, got %+v", rep)
	}

	adminTok, _ := s.AdminToken()
	gw := httptest.NewServer(Server{Store: s, AdminToken: adminTok}.Handler())
	defer gw.Close()

	// 3. Owner Console GET /api/v1/human-asks DOES receive the private takeover_url!
	asksReq, _ := http.NewRequest(http.MethodGet, gw.URL+"/api/v1/human-asks", nil)
	asksReq.Header.Set("Authorization", "Bearer "+adminTok)
	asksResp, err := http.DefaultClient.Do(asksReq)
	if err != nil || asksResp.StatusCode != 200 {
		t.Fatalf("GET /api/v1/human-asks failed: %v %v", err, asksResp)
	}
	var asksPayload struct {
		Asks []map[string]any `json:"asks"`
	}
	_ = json.NewDecoder(asksResp.Body).Decode(&asksPayload)
	asksResp.Body.Close()
	if len(asksPayload.Asks) != 1 || asksPayload.Asks[0]["takeover_url"] != "https://glassdesk.dev/app#secret_one_time_credential_xyz" {
		t.Fatalf("expected owner human-asks to carry takeover_url, got: %+v", asksPayload.Asks)
	}

	// 4. Owner completes takeover and clicks Approve -> automatically revokes glpass_99 on Glass!
	ansBody, _ := json.Marshal(map[string]any{"approved": true, "reply": "滑块已通过"})
	ansReq, _ := http.NewRequest(http.MethodPost, gw.URL+"/api/v1/human-asks/"+jobID+"/answer", bytes.NewReader(ansBody))
	ansReq.Header.Set("Authorization", "Bearer "+adminTok)
	ansResp, err := http.DefaultClient.Do(ansReq)
	if err != nil || ansResp.StatusCode != 200 {
		t.Fatalf("answer failed: %v %v", err, ansResp)
	}
	ansResp.Body.Close()

	deadline := time.Now().Add(1500 * time.Millisecond)
	for time.Now().Before(deadline) {
		b, _ := os.ReadFile(logPath)
		if strings.Contains(string(b), `"--revoke"`) && strings.Contains(string(b), `"glpass_99"`) {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	b, _ := os.ReadFile(logPath)
	if !strings.Contains(string(b), `"--revoke"`) || !strings.Contains(string(b), `"glpass_99"`) {
		t.Fatalf("expected automatic glass link --revoke glpass_99 on handoff completion, log:\n%s", string(b))
	}

	// 5. Agent resumes via io(id=jobID) cleanly
	done, err := Local(s, agent)(ctx, "io", json.RawMessage(`{"id":"`+jobID+`","wait_ms":100}`))
	if err != nil || done.IsError || !strings.Contains(done.Text, "滑块已通过") {
		t.Fatalf("expected agent to resume cleanly after visual takeover, got %v %+v", err, done)
	}
}
