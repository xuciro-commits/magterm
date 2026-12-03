package gateway

import (
	"context"
	"crypto/sha256"
	"crypto/tls"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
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
	revokeDeadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(revokeDeadline) {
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

func TestPublicRelayStatelessOAuth21Flow(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// 1. Start #pk_ HTTPS Public Relay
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

	// 2. Start Gateway & enable Remote MCP client
	dir := filepath.Join(t.TempDir(), "gw")
	st, err := engine.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	wsDir := filepath.Join(t.TempDir(), "ws")
	mkdirTestDir(t, wsDir)
	if _, err = st.AddWorkspace(engine.Admin, engine.Workspace{Name: "main", Root: wsDir}); err != nil {
		t.Fatal(err)
	}
	if err = st.SetRelayAddress(pinnedRelay); err != nil {
		t.Fatal(err)
	}
	adminTok, _ := st.AdminToken()
	emb := NewEmbeddedRelay(dir)
	defer emb.Close()
	mgr := NewMCPIngressManager(st, "", 18781, emb)
	defer mgr.Close()
	srv := httptest.NewServer(Server{
		Store:         st,
		AdminToken:    adminTok,
		EmbeddedRelay: emb,
		MCPIngress:    mgr,
	}.Handler())
	defer srv.Close()
	mgr.handler = NewScopedMCPHandlerWithHook(st, srv.URL, mgr.Reconcile)
	emb.BindScopedMCP(mgr.handler)
	mgr.Start(ctx)

	cliTok, err := st.NewClientWithGrants(engine.Admin, "remote-mcp", "main", engine.ClientGrants{
		AllowPTY:           true,
		AllowedNodes:       []string{"*"},
		AllowRemoteIngress: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	mgr.Reconcile()

	for time.Now().Before(time.Now().Add(4 * time.Second)) {
		if hub.OnlineMCPIngresses() == 1 && mgr.Status().Bridges[0].Online {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	mcpBase := mgr.Status().Bridges[0].BaseURL // https://<relay>/mcp/in_<hex>
	ingressID := mgr.Status().IngressID

	hc := &http.Client{
		Timeout:       10 * time.Second,
		Transport:     &http.Transport{TLSClientConfig: &tls.Config{InsecureSkipVerify: true}},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}

	// Step A: Unauthenticated POST to /mcp/{ingress} returns 401 + RFC 9728 WWW-Authenticate resource_metadata
	req401, _ := http.NewRequest(http.MethodPost, mcpBase, strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{}}`))
	req401.Header.Set("Content-Type", "application/json")
	resp401, err := hc.Do(req401)
	if err != nil {
		t.Fatal(err)
	}
	resp401.Body.Close()
	wwwAuth := resp401.Header.Get("WWW-Authenticate")
	wantMeta := relayHTTPS + "/.well-known/oauth-protected-resource/mcp/" + ingressID
	if resp401.StatusCode != http.StatusUnauthorized || !strings.Contains(wwwAuth, wantMeta) {
		t.Fatalf("expected 401 with resource_metadata=%s, got %d (%q)", wantMeta, resp401.StatusCode, wwwAuth)
	}

	// Step B: Protected Resource & Authorization Server Discovery (RFC 8414 + Gemini subpath + OIDC)
	var prMeta struct {
		Resource    string   `json:"resource"`
		AuthServers []string `json:"authorization_servers"`
	}
	respPR, err := hc.Get(wantMeta)
	if err != nil {
		t.Fatal(err)
	}
	_ = json.NewDecoder(respPR.Body).Decode(&prMeta)
	respPR.Body.Close()
	if prMeta.Resource != mcpBase || len(prMeta.AuthServers) == 0 || prMeta.AuthServers[0] != mcpBase {
		t.Fatalf("unexpected protected-resource metadata: %+v", prMeta)
	}

	var asMeta struct {
		Issuer   string `json:"issuer"`
		AuthURL  string `json:"authorization_endpoint"`
		TokenURL string `json:"token_endpoint"`
		RegURL   string `json:"registration_endpoint"`
	}
	for _, discURL := range []string{
		relayHTTPS + "/.well-known/oauth-authorization-server/mcp/" + ingressID,
		mcpBase + "/.well-known/oauth-authorization-server",
		mcpBase + "/.well-known/openid-configuration",
	} {
		rDisc, dErr := hc.Get(discURL)
		if dErr != nil || rDisc.StatusCode != 200 {
			t.Fatalf("discovery %s failed: %v status=%v", discURL, dErr, rDisc)
		}
		_ = json.NewDecoder(rDisc.Body).Decode(&asMeta)
		rDisc.Body.Close()
		if asMeta.Issuer != mcpBase || asMeta.RegURL != mcpBase+"/oauth/register" {
			t.Fatalf("discovery %s returned unexpected metadata: %+v", discURL, asMeta)
		}
	}

	// Step C: RFC 7591 Dynamic Client Registration (Claude callback)
	callbackURI := "https://claude.ai/api/mcp/auth_callback"
	regResp, err := hc.Post(asMeta.RegURL, "application/json", strings.NewReader(`{"client_name":"Claude","redirect_uris":["`+callbackURI+`"],"token_endpoint_auth_method":"none"}`))
	if err != nil {
		t.Fatal(err)
	}
	var regOut struct {
		ClientID string `json:"client_id"`
	}
	_ = json.NewDecoder(regResp.Body).Decode(&regOut)
	regResp.Body.Close()
	if regResp.StatusCode != http.StatusCreated || !strings.HasPrefix(regOut.ClientID, "mtoac_") {
		t.Fatalf("DCR failed: status=%d id=%q", regResp.StatusCode, regOut.ClientID)
	}

	// Step D: PKCE S256 Authorization Consent (GET consent page -> POST approve)
	verifier := "magterm_pkce_verifier_secret_0123456789_abcdefghijklmnopqrstuvwxyz"
	codeChallenge := sha256B64Test(verifier)
	authQuery := "?response_type=code&client_id=" + regOut.ClientID +
		"&redirect_uri=" + callbackURI +
		"&code_challenge=" + codeChallenge +
		"&code_challenge_method=S256&state=xyz123&resource=" + mcpBase
	getConsent, err := hc.Get(asMeta.AuthURL + authQuery)
	if err != nil {
		t.Fatal(err)
	}
	consentHTML, _ := io.ReadAll(getConsent.Body)
	getConsent.Body.Close()
	if getConsent.StatusCode != 200 || !strings.Contains(string(consentHTML), "允许外部智能体接入") {
		t.Fatalf("consent GET failed: status=%d", getConsent.StatusCode)
	}

	postBody := "decision=approve&response_type=code&client_id=" + regOut.ClientID +
		"&redirect_uri=" + callbackURI +
		"&code_challenge=" + codeChallenge +
		"&code_challenge_method=S256&state=xyz123&resource=" + mcpBase +
		"&credential=" + cliTok
	postConsent, err := hc.Post(asMeta.AuthURL, "application/x-www-form-urlencoded", strings.NewReader(postBody))
	if err != nil {
		t.Fatal(err)
	}
	postConsent.Body.Close()
	loc := postConsent.Header.Get("Location")
	if postConsent.StatusCode != http.StatusFound || !strings.HasPrefix(loc, callbackURI+"?") {
		t.Fatalf("expected 302 redirect to %s, got %d Location=%q", callbackURI, postConsent.StatusCode, loc)
	}
	authCode := extractQueryParamTest(loc, "code")
	if !strings.HasPrefix(authCode, "mtoacode_") || extractQueryParamTest(loc, "state") != "xyz123" {
		t.Fatalf("bad callback redirect query: %s", loc)
	}

	// Step E: Token exchange (verify PKCE mismatch fails without burning code? No, single-use burns or checks PKCE: test valid exchange first, then replay!)
	tokForm := "grant_type=authorization_code&code=" + authCode +
		"&client_id=" + regOut.ClientID +
		"&redirect_uri=" + callbackURI +
		"&code_verifier=" + verifier +
		"&resource=" + mcpBase
	tokResp, err := hc.Post(asMeta.TokenURL, "application/x-www-form-urlencoded", strings.NewReader(tokForm))
	if err != nil {
		t.Fatal(err)
	}
	var tokOut struct {
		AccessToken  string `json:"access_token"`
		RefreshToken string `json:"refresh_token"`
		TokenType    string `json:"token_type"`
	}
	_ = json.NewDecoder(tokResp.Body).Decode(&tokOut)
	tokResp.Body.Close()
	if tokResp.StatusCode != 200 || !strings.HasPrefix(tokOut.AccessToken, "mtoat_") || !strings.HasPrefix(tokOut.RefreshToken, "mtort_") {
		t.Fatalf("token exchange failed: status=%d out=%+v", tokResp.StatusCode, tokOut)
	}

	// Replay of the same authorization code MUST be rejected
	replayResp, err := hc.Post(asMeta.TokenURL, "application/x-www-form-urlencoded", strings.NewReader(tokForm))
	if err != nil {
		t.Fatal(err)
	}
	replayResp.Body.Close()
	if replayResp.StatusCode != http.StatusBadRequest {
		t.Fatalf("expected replay of authorization code to return 400, got %d", replayResp.StatusCode)
	}

	// Step F: Invoke MCP exec over Public Relay using OAuth 2.1 Bearer access_token
	mcpReq, _ := http.NewRequest(http.MethodPost, mcpBase, strings.NewReader(`{"jsonrpc":"2.0","id":10,"method":"tools/call","params":{"name":"exec","arguments":{"workspace":"main","command":"printf OAUTH21_EXEC_OK"}}}`))
	mcpReq.Header.Set("Content-Type", "application/json")
	mcpReq.Header.Set("Authorization", "Bearer "+tokOut.AccessToken)
	mcpResp, err := hc.Do(mcpReq)
	if err != nil {
		t.Fatal(err)
	}
	mcpBody, _ := io.ReadAll(mcpResp.Body)
	mcpResp.Body.Close()
	if mcpResp.StatusCode != 200 || !strings.Contains(string(mcpBody), "OAUTH21_EXEC_OK") {
		t.Fatalf("OAuth 2.1 MCP exec failed: status=%d body=%s", mcpResp.StatusCode, string(mcpBody))
	}

	// Step G: Refresh token grant
	refForm := "grant_type=refresh_token&refresh_token=" + tokOut.RefreshToken + "&client_id=" + regOut.ClientID
	refResp, err := hc.Post(asMeta.TokenURL, "application/x-www-form-urlencoded", strings.NewReader(refForm))
	if err != nil {
		t.Fatal(err)
	}
	var refOut struct {
		AccessToken string `json:"access_token"`
	}
	_ = json.NewDecoder(refResp.Body).Decode(&refOut)
	refResp.Body.Close()
	if refResp.StatusCode != 200 || !strings.HasPrefix(refOut.AccessToken, "mtoat_") {
		t.Fatalf("refresh_token grant failed: status=%d", refResp.StatusCode)
	}

	// Step H: Rotating underlying client token immediately invalidates stateless OAuth access & refresh tokens!
	if _, err := st.RotateClientToken(engine.Admin, "remote-mcp"); err != nil {
		t.Fatal(err)
	}
	mcpReq2, _ := http.NewRequest(http.MethodPost, mcpBase, strings.NewReader(`{"jsonrpc":"2.0","id":11,"method":"tools/list","params":{}}`))
	mcpReq2.Header.Set("Content-Type", "application/json")
	mcpReq2.Header.Set("Authorization", "Bearer "+refOut.AccessToken)
	mcpResp2, err := hc.Do(mcpReq2)
	if err != nil {
		t.Fatal(err)
	}
	mcpResp2.Body.Close()
	if mcpResp2.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected rotated client to invalidate OAuth access token with 401, got %d", mcpResp2.StatusCode)
	}
	refResp2, err := hc.Post(asMeta.TokenURL, "application/x-www-form-urlencoded", strings.NewReader(refForm))
	if err != nil {
		t.Fatal(err)
	}
	refResp2.Body.Close()
	if refResp2.StatusCode != http.StatusBadRequest {
		t.Fatalf("expected rotated client to invalidate OAuth refresh token with 400, got %d", refResp2.StatusCode)
	}
}

func sha256B64Test(v string) string {
	sum := sha256.Sum256([]byte(v))
	return base64.RawURLEncoding.EncodeToString(sum[:])
}

func extractQueryParamTest(rawURL, key string) string {
	u, err := url.Parse(rawURL)
	if err != nil {
		return ""
	}
	return u.Query().Get(key)
}
