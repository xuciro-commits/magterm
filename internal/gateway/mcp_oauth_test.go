package gateway

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"magterm/internal/engine"
	"magterm/internal/mcp"
)

// All credentials and services in this test are synthetic and loopback-only.
func TestMCPOAuthLifecycle(t *testing.T) {
	var provider *httptest.Server
	var exchanges, refreshes, invocations atomic.Int32
	var challenge, callback string
	var reject atomic.Bool
	m := mcp.NewServer(nil, nil)
	mcp.AddTool(m, &mcp.Tool{Name: "protected"}, func(context.Context, *mcp.CallToolRequest, struct{}) (*mcp.CallToolResult, any, error) {
		invocations.Add(1)
		return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: "protected result"}}}, nil, nil
	})
	mh := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return m }, nil)
	provider = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/.well-known/oauth-protected-resource/mcp":
			write(w, 200, map[string]any{"resource": provider.URL + "/mcp", "authorization_servers": []string{provider.URL}})
		case "/.well-known/oauth-authorization-server":
			write(w, 200, map[string]any{"issuer": provider.URL, "authorization_endpoint": provider.URL + "/authorize", "token_endpoint": provider.URL + "/token", "code_challenge_methods_supported": []string{"S256"}, "token_endpoint_auth_methods_supported": []string{"none"}})
		case "/token":
			if e := r.ParseForm(); e != nil {
				t.Error(e)
				w.WriteHeader(400)
				return
			}
			if r.Form.Get("resource") != provider.URL+"/mcp" || r.Form.Get("client_id") != "public-test" {
				t.Error("missing resource/client binding")
				w.WriteHeader(400)
				return
			}
			switch r.Form.Get("grant_type") {
			case "authorization_code":
				exchanges.Add(1)
				h := sha256.Sum256([]byte(r.Form.Get("code_verifier")))
				if base64.RawURLEncoding.EncodeToString(h[:]) != challenge || r.Form.Get("redirect_uri") != callback || r.Form.Get("code") != "test-code" {
					t.Error("PKCE or redirect mismatch")
					w.WriteHeader(400)
					return
				}
				write(w, 200, map[string]any{"access_token": "fixture-access-1", "refresh_token": "fixture-refresh-1", "token_type": "Bearer", "expires_in": 120})
			case "refresh_token":
				n := refreshes.Add(1)
				if n == 1 && r.Form.Get("refresh_token") != "fixture-refresh-1" {
					t.Error("bad fixture refresh")
				}
				if n == 2 && r.Form.Get("refresh_token") != "fixture-refresh-2" {
					t.Error("refresh rotation lost")
				}
				if n == 2 {
					write(w, 400, map[string]string{"error": "invalid_grant"})
					return
				}
				write(w, 200, map[string]any{"access_token": "fixture-access-2", "refresh_token": "fixture-refresh-2", "token_type": "Bearer", "expires_in": 120})
			default:
				w.WriteHeader(400)
			}
		case "/mcp":
			a := r.Header.Get("Authorization")
			if reject.Load() || a != "Bearer fixture-access-1" && a != "Bearer fixture-access-2" {
				w.WriteHeader(401)
				return
			}
			mh.ServeHTTP(w, r)
		default:
			w.WriteHeader(404)
		}
	}))
	defer provider.Close()
	s, e := engine.Open(t.TempDir())
	if e != nil {
		t.Fatal(e)
	}
	defer s.Close()
	cfg, e := s.AddMCPServer(engine.Admin, engine.MCPServer{Name: "oauth", Transport: "http", Endpoint: provider.URL + "/mcp", Bearer: "old-static"})
	if e != nil {
		t.Fatal(e)
	}
	admin, _ := s.AdminToken()
	if _, e = s.AddWorkspace(engine.Admin, engine.Workspace{Name: "test", Root: t.TempDir(), Shell: true}); e != nil {
		t.Fatal(e)
	}
	agent, e := s.NewClient(engine.Admin, "untrusted", "test")
	if e != nil {
		t.Fatal(e)
	}
	gw := httptest.NewUnstartedServer(nil)
	base := "http://" + gw.Listener.Addr().String()
	gw.Config.Handler = Server{Store: s, AdminToken: admin, BaseURL: base}.Handler()
	gw.Start()
	defer gw.Close()
	callback = base + oauthCallbackPath
	req := func(method, p, token string, body any, expect int) []byte {
		t.Helper()
		var b io.Reader
		if body != nil {
			raw, _ := json.Marshal(body)
			b = bytes.NewReader(raw)
		}
		r, _ := http.NewRequest(method, base+p, b)
		r.Header.Set("Content-Type", "application/json")
		if token != "" {
			r.Header.Set("Authorization", "Bearer "+token)
		} else {
			r.Header.Set("Sec-Fetch-Site", "cross-site")
		}
		resp, e := http.DefaultClient.Do(r)
		if e != nil {
			t.Fatal(e)
		}
		defer resp.Body.Close()
		raw, _ := io.ReadAll(resp.Body)
		if resp.StatusCode != expect {
			t.Fatal(resp.StatusCode, string(raw))
		}
		return raw
	}
	path := "/api/v1/mcp-servers/" + cfg.ID + "/oauth"
	in := oauthStart{Revision: cfg.Revision, Issuer: provider.URL, ClientID: "public-test", Scope: "read"}
	req("POST", path, agent, in, 403)
	raw := req("POST", path, admin, in, 200)
	var out struct {
		URL string `json:"authorization_url"`
	}
	if e = json.Unmarshal(raw, &out); e != nil {
		t.Fatal(e)
	}
	u, e := url.Parse(out.URL)
	if e != nil {
		t.Fatal(e)
	}
	challenge = u.Query().Get("code_challenge")
	state := u.Query().Get("state")
	if challenge == "" || state == "" || u.Query().Get("resource") != provider.URL+"/mcp" || u.Query().Get("redirect_uri") != callback {
		t.Fatal("bad authorization link")
	}
	req("GET", oauthCallbackPath+"?state="+strings.Repeat("0", 64)+"&code=test-code", "", nil, 400)
	req("PUT", "/api/v1/mcp-servers/"+cfg.ID, admin, map[string]bool{"enabled": true}, 400)
	cb := oauthCallbackPath + "?" + url.Values{"state": {state}, "code": {"test-code"}, "iss": {provider.URL}}.Encode()
	req("GET", cb, "", nil, 200)
	req("GET", cb, "", nil, 400)
	if exchanges.Load() != 1 {
		t.Fatal("callback replay")
	}
	for _, p := range []string{path, "/api/v1/mcp-servers"} {
		raw = req("GET", p, admin, nil, 200)
		for _, secret := range []string{"fixture-access", "fixture-refresh", "old-static", state} {
			if bytes.Contains(raw, []byte(secret)) {
				t.Fatal("fixture value exposed")
			}
		}
	}
	req("PUT", "/api/v1/mcp-servers/"+cfg.ID, admin, map[string]bool{"enabled": true}, 200)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	invoke := func() ToolReply {
		t.Helper()
		r, e := invokeLibraryMCP(ctx, s, engine.Admin, "local", ExecArgs{Capability: cfg.ID, Operation: "protected"})
		if e != nil {
			t.Fatal(e)
		}
		return r
	}
	if r := invoke(); r.Text != "protected result" {
		t.Fatal(r.Text)
	}
	v, e := s.MCPOAuth(cfg.ID)
	if e != nil {
		t.Fatal(e)
	}
	if e = s.InvalidateMCPOAuth(v); e != nil {
		t.Fatal(e)
	}
	if r := invoke(); r.Text != "protected result" || refreshes.Load() != 1 {
		t.Fatal(r.Text, refreshes.Load())
	}
	reject.Store(true)
	if r := invoke(); !r.IsError {
		t.Fatal("401 not surfaced")
	}
	if refreshes.Load() != 1 || invocations.Load() != 2 {
		t.Fatal("replayed rejected RPC")
	}
	if r := invoke(); !r.IsError || refreshes.Load() != 2 {
		t.Fatal("invalid grant not surfaced")
	}
	v, e = s.MCPOAuth(cfg.ID)
	if e != nil || v.Access != "" || v.Refresh != "" {
		t.Fatal("invalid grant retained")
	}
	req("DELETE", path, admin, map[string]int64{"revision": v.Revision}, 200)
	cfg, e = s.MCPServer(cfg.ID)
	if e != nil || cfg.Enabled || cfg.Bearer != "" {
		t.Fatal("disconnect left credentials or enabled binding")
	}
}
