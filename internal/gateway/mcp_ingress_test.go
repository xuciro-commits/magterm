package gateway

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"magterm/internal/engine"
	"magterm/internal/relay"
)

func TestPublicRelayMCPIngressMultiGatewayAndEmbedded(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// 1. Start a single shared stateless #pk_ HTTPS Public Relay
	tlsDir := filepath.Join(t.TempDir(), "relay-tls")
	mTLS, err := relay.OpenManagedTLS(tlsDir)
	if err != nil {
		t.Fatal(err)
	}
	hub := relay.NewHub()
	relaySrv := httptest.NewUnstartedServer(hub.HTTPHandler("test"))
	relaySrv.Listener = tls.NewListener(relaySrv.Listener, mTLS.Config())
	relaySrv.Start()
	defer relaySrv.Close()
	relayHTTPS := strings.Replace(relaySrv.URL, "http:", "https:", 1)
	pinnedRelay := relayHTTPS + "#" + mTLS.Pin()

	// 2. Start Gateway A + Gateway B (Multi-Gateway entrypoints sharing the same Relay!)
	setupGateway := func(name, marker string) (*engine.Store, string, *MCPIngressManager, *EmbeddedRelay, func()) {
		dir := filepath.Join(t.TempDir(), name)
		st, e := engine.Open(dir)
		if e != nil {
			t.Fatal(e)
		}
		wsDir := filepath.Join(t.TempDir(), name+"-ws")
		mkdirTestDir(t, wsDir)
		if _, e = st.AddWorkspace(engine.Admin, engine.Workspace{Name: "main", Root: wsDir}); e != nil {
			t.Fatal(e)
		}
		if e = st.SetRelayAddress(pinnedRelay); e != nil {
			t.Fatal(e)
		}
		adminTok, e := st.AdminToken()
		if e != nil {
			t.Fatal(e)
		}
		emb := NewEmbeddedRelay(dir)
		mgr := NewMCPIngressManager(st, "", 18781, emb)
		srv := httptest.NewServer(Server{
			Store:         st,
			AdminToken:    adminTok,
			EmbeddedRelay: emb,
			MCPIngress:    mgr,
		}.Handler())
		mgr.handler = NewScopedMCPHandler(st, srv.URL)
		emb.BindScopedMCP(mgr.handler)
		mgr.Start(ctx)
		return st, srv.URL, mgr, emb, func() {
			mgr.Close()
			emb.Close()
			srv.Close()
			_ = st.Close()
		}
	}

	stA, _, mgrA, embA, closeA := setupGateway("gw-a", "ALPHA")
	defer closeA()
	stB, _, mgrB, _, closeB := setupGateway("gw-b", "BETA")
	defer closeB()

	tokA, err := stA.NewClientWithGrants(engine.Admin, "claude-cloud", "main", engine.ClientGrants{
		AllowPTY:           true,
		AllowedNodes:       []string{"*"},
		AllowRemoteIngress: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	mgrA.Reconcile()

	tokB, err := stB.NewClientWithGrants(engine.Admin, "dify-cloud", "main", engine.ClientGrants{
		AllowPTY:           true,
		AllowedNodes:       []string{"*"},
		AllowRemoteIngress: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	mgrB.Reconcile()

	// Wait for both Gateways to come online on the shared Relay
	deadline := time.Now().Add(4 * time.Second)
	for time.Now().Before(deadline) {
		if hub.OnlineMCPIngresses() == 2 && mgrA.Status().Bridges[0].Online && mgrB.Status().Bridges[0].Online {
			break
		}
		time.Sleep(30 * time.Millisecond)
	}
	if got := hub.OnlineMCPIngresses(); got != 2 {
		t.Fatalf("expected 2 concurrent MCP ingresses on shared relay, got %d", got)
	}

	hc := &http.Client{
		Timeout:   10 * time.Second,
		Transport: &http.Transport{TLSClientConfig: &tls.Config{InsecureSkipVerify: true}},
	}
	callMCP := func(urlStr, bearer, rpcBody string) (int, string) {
		req, e := http.NewRequest(http.MethodPost, urlStr, strings.NewReader(rpcBody))
		if e != nil {
			t.Fatal(e)
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json, text/event-stream")
		if bearer != "" {
			req.Header.Set("Authorization", "Bearer "+bearer)
		}
		resp, e := hc.Do(req)
		if e != nil {
			t.Fatal(e)
		}
		defer resp.Body.Close()
		raw, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(raw)
	}

	urlA := mgrA.Status().Bridges[0].BaseURL + "/" + tokA // Capability single-URL (no Authorization header needed!)
	urlB := mgrB.Status().Bridges[0].BaseURL              // Standard Bearer-header URL

	// 3. Verify Agent -> Relay -> Gateway A -> Equipment exec via single capability URL
	code, outA := callMCP(urlA, "", `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"exec","arguments":{"workspace":"main","command":"printf GW_A_OK"}}}`)
	if code != 200 || !strings.Contains(outA, "GW_A_OK") {
		t.Fatalf("Gateway A single-URL MCP exec failed: HTTP %d: %s", code, outA)
	}

	// 4. Verify Agent -> Relay -> Gateway B -> Equipment exec via Bearer header on same Relay
	code, outB := callMCP(urlB, tokB, `{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"exec","arguments":{"workspace":"main","command":"printf GW_B_OK"}}}`)
	if code != 200 || !strings.Contains(outB, "GW_B_OK") {
		t.Fatalf("Gateway B Bearer MCP exec failed: HTTP %d: %s", code, outB)
	}

	// 5. Verify cross-isolation: tokB cannot invoke Gateway A's ingress
	codeCross, _ := callMCP(mgrA.Status().Bridges[0].BaseURL+"/"+tokB, "", `{"jsonrpc":"2.0","id":3,"method":"tools/list","params":{}}`)
	if codeCross != 403 {
		t.Fatalf("expected 403 for cross-gateway token, got %d", codeCross)
	}

	// 6. Verify EmbeddedRelay direct HTTPS MCP bridge (:18444 serving /mcp/{mt_token} directly)
	est, err := embA.Configure(true, 0, "127.0.0.1")
	if err != nil {
		t.Fatal(err)
	}
	embDirectURL := relay.PublicMCPBase(est.URL) + "/mcp/" + tokA
	codeEmb, outEmb := callMCP(embDirectURL, "", `{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"exec","arguments":{"workspace":"main","command":"printf EMB_MCP_OK"}}}`)
	if codeEmb != 200 || !strings.Contains(outEmb, "EMB_MCP_OK") {
		t.Fatalf("EmbeddedRelay direct MCP failed: HTTP %d: %s", codeEmb, outEmb)
	}

	// 7. Verify Token Rotation & Revocation
	newTokA, err := stA.RotateClientToken(engine.Admin, "claude-cloud")
	if err != nil {
		t.Fatal(err)
	}
	if oldCode, _ := callMCP(urlA, "", `{"jsonrpc":"2.0","id":5,"method":"tools/list","params":{}}`); oldCode != 403 {
		t.Fatalf("expected rotated-out token to return 403, got %d", oldCode)
	}
	var listResp struct {
		Result struct {
			Tools []any `json:"tools"`
		} `json:"result"`
	}
	newCode, newBody := callMCP(mgrA.Status().Bridges[0].BaseURL+"/"+newTokA, "", `{"jsonrpc":"2.0","id":6,"method":"tools/list","params":{}}`)
	if newCode != 200 || json.Unmarshal([]byte(newBody), &listResp) != nil || len(listResp.Result.Tools) == 0 {
		t.Fatalf("rotated token tools/list failed: HTTP %d: %s", newCode, newBody)
	}

	if err := stA.Revoke(engine.Admin, "claude-cloud"); err != nil {
		t.Fatal(err)
	}
	mgrA.Reconcile()
	for time.Now().Before(time.Now().Add(2 * time.Second)) {
		if hub.OnlineMCPIngresses() == 1 {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	if got := hub.OnlineMCPIngresses(); got != 1 {
		t.Fatalf("expected Gateway A idle MCP ingress to disconnect after revoke, got %d", got)
	}
}

func mkdirTestDir(t *testing.T, p string) {
	t.Helper()
	if err := os.MkdirAll(p, 0700); err != nil {
		t.Fatal(err)
	}
}
