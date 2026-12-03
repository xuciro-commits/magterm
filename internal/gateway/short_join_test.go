package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"magterm/internal/engine"
	"magterm/internal/relay"
)

func waitForCondition(t *testing.T, timeout time.Duration, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(25 * time.Millisecond)
	}
	t.Fatalf("condition did not become true within %v", timeout)
}

func TestShortJoinWebClaimOneTimeBurnAndCircuitBreaker(t *testing.T) {
	hub := relay.NewHub()
	relaySrv := httptest.NewServer(hub.HTTPHandler("1.2.8"))
	defer relaySrv.Close()

	dir := t.TempDir()
	store, err := engine.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	if err := store.SetRelayAddress(relaySrv.URL); err != nil {
		t.Fatal(err)
	}
	// Explicitly disable mobile remote so we prove short-join alone opens the reverse tunnel!
	if err := SetMobileRemoteEnabled(dir, false); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	mgr := NewMCPIngressManager(store, "http://127.0.0.1:18780", 18781, nil)
	mgr.Start(ctx)
	defer mgr.Close()

	srv := Server{Store: store, AdminToken: "adm-tok", MCPIngress: mgr}
	gwSrv := httptest.NewServer(srv.Handler())
	defer gwSrv.Close()

	// 1. Mint invite via POST /api/v1/relay/join
	reqBody, _ := json.Marshal(map[string]any{
		"name":  "win-office",
		"label": "办公室 Windows",
		"role":  "terminal",
	})
	req, _ := http.NewRequest(http.MethodPost, gwSrv.URL+"/api/v1/relay/join", bytes.NewReader(reqBody))
	req.Header.Set("Authorization", "Bearer adm-tok")
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(resp.Body)
		t.Fatalf("mint join status=%d body=%s", resp.StatusCode, string(b))
	}
	var minted map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&minted); err != nil {
		t.Fatal(err)
	}

	shortCode, _ := minted["short_code"].(string)
	claimURL, _ := minted["claim_url"].(string)
	if len(shortCode) != 9 || shortCode[4] != '-' {
		t.Fatalf("unexpected short_code format: %q", shortCode)
	}
	if claimURL != relaySrv.URL+"/j" {
		t.Fatalf("expected claim_url=%s/j, got %q", relaySrv.URL, claimURL)
	}

	// Wait for reverse tunnel + zero-plaintext slot hash registration on relay
	waitForCondition(t, 4*time.Second, func() bool {
		return hub.OnlineMCPIngresses() == 1
	})
	time.Sleep(60 * time.Millisecond)

	// 2. Landing HTML on GET /j
	landResp, err := http.Get(claimURL)
	if err != nil {
		t.Fatal(err)
	}
	landHTML, _ := io.ReadAll(landResp.Body)
	landResp.Body.Close()
	if landResp.StatusCode != http.StatusOK || !strings.Contains(string(landHTML), "code-input") {
		t.Fatalf("unexpected /j response status=%d", landResp.StatusCode)
	}

	// 3. First web claim succeeds (case-insensitive, with spaces/hyphens)
	claimPayload, _ := json.Marshal(map[string]string{"code": " " + strings.ToLower(shortCode) + " "})
	cResp1, err := http.Post(relaySrv.URL+"/j/claim", "application/json", bytes.NewReader(claimPayload))
	if err != nil {
		t.Fatal(err)
	}
	var cData1 struct {
		OK       bool              `json:"ok"`
		Label    string            `json:"label"`
		Commands map[string]string `json:"commands"`
	}
	_ = json.NewDecoder(cResp1.Body).Decode(&cData1)
	cResp1.Body.Close()
	if cResp1.StatusCode != http.StatusOK || !cData1.OK || cData1.Commands["ps1_cmd"] == "" || cData1.Commands["sh_cmd"] == "" {
		t.Fatalf("expected 1st claim 200 OK with ps1_cmd & sh_cmd, got status=%d ok=%v", cResp1.StatusCode, cData1.OK)
	}

	// 4. Second web claim with the exact same code is immediately rejected with 410 Gone
	cResp2, err := http.Post(relaySrv.URL+"/j/claim", "application/json", bytes.NewReader(claimPayload))
	if err != nil {
		t.Fatal(err)
	}
	cResp2.Body.Close()
	if cResp2.StatusCode != http.StatusGone {
		t.Fatalf("expected 2nd claim 410 Gone (burned), got %d", cResp2.StatusCode)
	}

	// 5. Refresh code via POST /api/v1/relay/join/refresh -> test 3-strike circuit breaker
	refBody, _ := json.Marshal(map[string]string{"name": "win-office"})
	refReq, _ := http.NewRequest(http.MethodPost, gwSrv.URL+"/api/v1/relay/join/refresh", bytes.NewReader(refBody))
	refReq.Header.Set("Authorization", "Bearer adm-tok")
	refReq.Header.Set("Content-Type", "application/json")
	refResp, err := http.DefaultClient.Do(refReq)
	if err != nil {
		t.Fatal(err)
	}
	var refreshed map[string]any
	_ = json.NewDecoder(refResp.Body).Decode(&refreshed)
	refResp.Body.Close()
	if refResp.StatusCode != http.StatusOK {
		t.Fatalf("refresh failed status=%d", refResp.StatusCode)
	}
	code2, _ := refreshed["short_code"].(string)
	if code2 == "" || code2 == shortCode {
		t.Fatalf("expected brand-new short code on refresh, got %q", code2)
	}
	// Re-open tunnel after previous burn reconciled it
	waitForCondition(t, 4*time.Second, func() bool {
		return hub.OnlineMCPIngresses() == 1
	})
	time.Sleep(60 * time.Millisecond)

	full2, slot2, ok := relay.NormalizeShortJoinCode(code2)
	if !ok {
		t.Fatalf("invalid refreshed code %q", code2)
	}
	wrongSec := "2222"
	if full2[4:] == wrongSec {
		wrongSec = "3333"
	}
	wrongBody, _ := json.Marshal(map[string]string{"code": slot2 + wrongSec})

	for attempt := 1; attempt <= 3; attempt++ {
		wr, err := http.Post(relaySrv.URL+"/j/claim", "application/json", bytes.NewReader(wrongBody))
		if err != nil {
			t.Fatal(err)
		}
		wr.Body.Close()
		wantStatus := http.StatusUnauthorized
		if attempt == 3 {
			wantStatus = http.StatusGone
		}
		if wr.StatusCode != wantStatus {
			t.Fatalf("attempt %d: expected status %d, got %d", attempt, wantStatus, wr.StatusCode)
		}
	}

	// Even the real secret must now fail with 410 because 3 wrong attempts tripped the circuit breaker!
	rightBody, _ := json.Marshal(map[string]string{"code": full2})
	afterLock, err := http.Post(relaySrv.URL+"/j/claim", "application/json", bytes.NewReader(rightBody))
	if err != nil {
		t.Fatal(err)
	}
	afterLock.Body.Close()
	if afterLock.StatusCode != http.StatusGone {
		t.Fatalf("expected locked code to return 410 Gone even with right secret, got %d", afterLock.StatusCode)
	}
}

func TestShortJoinCLICurlAndPowerShellOverLegacy127Relay(t *testing.T) {
	// Simulate a live v1.2.7 relay that only has /healthz + /mcp (no /j routes mounted on relay itself).
	hub := relay.NewHub()
	legacyMux := http.NewServeMux()
	legacyMux.HandleFunc("/healthz", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"role":          "magterm-relay",
			"status":        "ok",
			"version":       "1.2.7",
			"mcp_ingresses": hub.OnlineMCPIngresses(),
		})
	})
	// Mount full handler except strip /j by delegating /v2/ and /mcp to hub.HTTPHandler
	fullRelay := hub.HTTPHandler("1.2.7")
	legacyMux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/j" || strings.HasPrefix(r.URL.Path, "/j/") {
			http.NotFound(w, r)
			return
		}
		fullRelay.ServeHTTP(w, r)
	})
	relaySrv := httptest.NewServer(legacyMux)
	defer relaySrv.Close()

	dir := t.TempDir()
	store, err := engine.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	if err := store.SetRelayAddress(relaySrv.URL); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	mgr := NewMCPIngressManager(store, "http://127.0.0.1:18780", 18781, nil)
	mgr.Start(ctx)
	defer mgr.Close()

	srv := Server{Store: store, AdminToken: "adm-tok", MCPIngress: mgr}
	gwSrv := httptest.NewServer(srv.Handler())
	defer gwSrv.Close()

	// Mint 1st code -> verify v1.2.7 auto-fallback to /mcp?j
	reqBody, _ := json.Marshal(map[string]any{"name": "win-remote", "label": "远端 Win11", "role": "terminal"})
	req, _ := http.NewRequest(http.MethodPost, gwSrv.URL+"/api/v1/relay/join", bytes.NewReader(reqBody))
	req.Header.Set("Authorization", "Bearer adm-tok")
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	var minted map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&minted)
	resp.Body.Close()

	claimURL, _ := minted["claim_url"].(string)
	rawCode, _ := minted["short_code_raw"].(string)
	if claimURL != relaySrv.URL+"/mcp?j" {
		t.Fatalf("expected legacy v1.2.7 fallback claim_url=%s/mcp?j, got %q", relaySrv.URL, claimURL)
	}

	waitForCondition(t, 4*time.Second, func() bool {
		return hub.OnlineMCPIngresses() == 1
	})

	// PowerShell irm fetch -> returns PowerShell script & burns code!
	psReq, _ := http.NewRequest(http.MethodGet, relaySrv.URL+"/mcp?j="+rawCode, nil)
	psReq.Header.Set("User-Agent", "Mozilla/5.0 (Windows NT 10.0; Win64; x64) WindowsPowerShell/5.1.22621.2506")
	psResp, err := http.DefaultClient.Do(psReq)
	if err != nil {
		t.Fatal(err)
	}
	psScript, _ := io.ReadAll(psResp.Body)
	psResp.Body.Close()
	if psResp.StatusCode != http.StatusOK || !strings.Contains(string(psScript), "Get-Command magterm") {
		t.Fatalf("expected PowerShell script on irm UA, status=%d body=%s", psResp.StatusCode, string(psScript))
	}

	// Second fetch returns 410 Gone
	psResp2, err := http.DefaultClient.Do(psReq)
	if err != nil {
		t.Fatal(err)
	}
	psResp2.Body.Close()
	if psResp2.StatusCode != http.StatusGone {
		t.Fatalf("expected 410 Gone on 2nd irm fetch, got %d", psResp2.StatusCode)
	}

	// Refresh code -> Linux curl fetch -> returns POSIX sh script!
	refBody, _ := json.Marshal(map[string]string{"name": "win-remote"})
	refReq, _ := http.NewRequest(http.MethodPost, gwSrv.URL+"/api/v1/relay/join/refresh", bytes.NewReader(refBody))
	refReq.Header.Set("Authorization", "Bearer adm-tok")
	refReq.Header.Set("Content-Type", "application/json")
	refResp, err := http.DefaultClient.Do(refReq)
	if err != nil {
		t.Fatal(err)
	}
	var refreshed map[string]any
	_ = json.NewDecoder(refResp.Body).Decode(&refreshed)
	refResp.Body.Close()
	rawCode2, _ := refreshed["short_code_raw"].(string)

	waitForCondition(t, 4*time.Second, func() bool {
		return hub.OnlineMCPIngresses() == 1
	})

	shReq, _ := http.NewRequest(http.MethodGet, relaySrv.URL+"/mcp?j="+rawCode2, nil)
	shReq.Header.Set("User-Agent", "curl/8.7.1")
	shResp, err := http.DefaultClient.Do(shReq)
	if err != nil {
		t.Fatal(err)
	}
	shScript, _ := io.ReadAll(shResp.Body)
	shResp.Body.Close()
	if shResp.StatusCode != http.StatusOK || !strings.Contains(string(shScript), "command -v magterm") {
		t.Fatalf("expected POSIX sh script on curl UA, status=%d body=%s", shResp.StatusCode, string(shScript))
	}
}
