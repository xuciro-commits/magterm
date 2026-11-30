package gateway

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"

	"magterm/internal/engine"
)

const oauthCallbackPath = "/oauth/mcp/callback"

var oauthLocks [64]sync.Mutex

func oauthLock(id string) *sync.Mutex { h := sha256.Sum256([]byte(id)); return &oauthLocks[h[0]%64] }
func oauthHash(value string) string {
	h := sha256.Sum256([]byte(value))
	return hex.EncodeToString(h[:])
}
func oauthURL(raw string) (*url.URL, error) {
	u, e := url.Parse(raw)
	if e != nil || u.Hostname() == "" || u.User != nil || u.Fragment != "" || u.Opaque != "" || len(raw) > 4096 {
		return nil, errors.New("OAuth URL 无效")
	}
	if u.Scheme != "https" && (u.Scheme != "http" || !loopbackHost(u.Hostname())) {
		return nil, errors.New("OAuth 要求 HTTPS 或回环地址")
	}
	return u, nil
}
func loopbackHost(h string) bool {
	ip := net.ParseIP(h)
	return ip != nil && ip.IsLoopback() || h == "localhost"
}
func oauthClient() *http.Client {
	return &http.Client{Timeout: 12 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
}
func oauthJSON(ctx context.Context, endpoint string, out any) (int, error) {
	if _, e := oauthURL(endpoint); e != nil {
		return 0, e
	}
	req, e := http.NewRequestWithContext(ctx, "GET", endpoint, nil)
	if e != nil {
		return 0, e
	}
	req.Header.Set("Accept", "application/json")
	res, e := oauthClient().Do(req)
	if e != nil {
		return 0, errors.New("OAuth 元数据连接失败")
	}
	defer res.Body.Close()
	if res.StatusCode != 200 {
		return res.StatusCode, errors.New("OAuth 元数据不可用")
	}
	raw, e := io.ReadAll(io.LimitReader(res.Body, 1<<20+1))
	if e != nil || len(raw) > 1<<20 || json.Unmarshal(raw, out) != nil {
		return 200, errors.New("OAuth 元数据格式无效")
	}
	return 200, nil
}

type oauthStart struct {
	Revision int64  `json:"revision"`
	Issuer   string `json:"issuer"`
	ClientID string `json:"client_id"`
	Scope    string `json:"scope"`
}

func discoverOAuth(ctx context.Context, resource string, in oauthStart) (engine.MCPOAuth, error) {
	r, e := oauthURL(resource)
	if e != nil {
		return engine.MCPOAuth{}, e
	}
	issuer, e := oauthURL(in.Issuer)
	if e != nil || issuer.RawQuery != "" {
		return engine.MCPOAuth{}, errors.New("需要明确可信的 OAuth issuer")
	}
	if r.RawQuery != "" || len(in.ClientID) == 0 || len(in.ClientID) > 1024 || len(in.Scope) > 2048 {
		return engine.MCPOAuth{}, errors.New("OAuth resource、client ID 或 scope 无效")
	}
	origin := r.Scheme + "://" + r.Host
	var pr struct {
		Resource             string   `json:"resource"`
		AuthorizationServers []string `json:"authorization_servers"`
	}
	// RFC 9728 path-specific well-known first, root only on 404.
	status, e := oauthJSON(ctx, origin+"/.well-known/oauth-protected-resource"+strings.TrimSuffix(r.EscapedPath(), "/"), &pr)
	if status == 404 && r.Path != "" && r.Path != "/" {
		_, e = oauthJSON(ctx, origin+"/.well-known/oauth-protected-resource", &pr)
	}
	if e != nil || pr.Resource != resource || !slices.Contains(pr.AuthorizationServers, in.Issuer) {
		return engine.MCPOAuth{}, errors.New("受保护资源元数据未确认指定 resource 与 issuer")
	}
	var md struct {
		Issuer                string   `json:"issuer"`
		AuthorizationEndpoint string   `json:"authorization_endpoint"`
		TokenEndpoint         string   `json:"token_endpoint"`
		PKCE                  []string `json:"code_challenge_methods_supported"`
		AuthMethods           []string `json:"token_endpoint_auth_methods_supported"`
		GrantTypes            []string `json:"grant_types_supported"`
		ResponseTypes         []string `json:"response_types_supported"`
		IssuerResponse        bool     `json:"authorization_response_iss_parameter_supported"`
	}
	_, e = oauthJSON(ctx, issuer.Scheme+"://"+issuer.Host+"/.well-known/oauth-authorization-server"+strings.TrimSuffix(issuer.EscapedPath(), "/"), &md)
	if e != nil || md.Issuer != in.Issuer || !slices.Contains(md.PKCE, "S256") {
		return engine.MCPOAuth{}, errors.New("授权服务器 issuer 或 PKCE S256 验证失败")
	}
	if len(md.AuthMethods) > 0 && !slices.Contains(md.AuthMethods, "none") {
		return engine.MCPOAuth{}, errors.New("此授权服务器不支持已注册的 public client")
	}
	if len(md.GrantTypes) > 0 && !slices.Contains(md.GrantTypes, "authorization_code") {
		return engine.MCPOAuth{}, errors.New("授权服务器不支持 authorization_code")
	}
	if len(md.ResponseTypes) > 0 && !slices.Contains(md.ResponseTypes, "code") {
		return engine.MCPOAuth{}, errors.New("授权服务器不支持 code response")
	}
	if _, e = oauthURL(md.AuthorizationEndpoint); e != nil {
		return engine.MCPOAuth{}, e
	}
	if _, e = oauthURL(md.TokenEndpoint); e != nil {
		return engine.MCPOAuth{}, e
	}
	return engine.MCPOAuth{Issuer: in.Issuer, AuthorizationURL: md.AuthorizationEndpoint, TokenURL: md.TokenEndpoint, Resource: resource, ClientID: in.ClientID, Scope: in.Scope, RequireIssuer: md.IssuerResponse}, nil
}

type oauthTokenResponse struct {
	Access  string `json:"access_token"`
	Refresh string `json:"refresh_token"`
	Type    string `json:"token_type"`
	Expires int64  `json:"expires_in"`
	Error   string `json:"error"`
}

var errOAuthGrant = errors.New("OAuth 授权失效，请重新连接")

func oauthExchange(ctx context.Context, v engine.MCPOAuth, form url.Values) (oauthTokenResponse, error) {
	var out oauthTokenResponse
	if _, e := oauthURL(v.TokenURL); e != nil {
		return out, e
	}
	form.Set("client_id", v.ClientID)
	form.Set("resource", v.Resource)
	req, e := http.NewRequestWithContext(ctx, "POST", v.TokenURL, strings.NewReader(form.Encode()))
	if e != nil {
		return out, e
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")
	res, e := oauthClient().Do(req)
	if e != nil {
		return out, errors.New("OAuth 令牌请求失败")
	}
	defer res.Body.Close()
	raw, e := io.ReadAll(io.LimitReader(res.Body, 1<<20+1))
	if e != nil || len(raw) > 1<<20 || json.Unmarshal(raw, &out) != nil {
		return oauthTokenResponse{}, errors.New("OAuth 令牌响应无效")
	}
	if out.Error == "invalid_grant" {
		return oauthTokenResponse{}, errOAuthGrant
	}
	if res.StatusCode != 200 || out.Error != "" || out.Access == "" || !strings.EqualFold(out.Type, "Bearer") || len(out.Access) > 16384 || len(out.Refresh) > 16384 || strings.ContainsAny(out.Access, "\r\n\x00") || strings.ContainsAny(out.Refresh, "\r\n\x00") {
		return oauthTokenResponse{}, errors.New("OAuth 令牌请求被拒绝")
	}
	// Expiry is required for this profile; never invent an unlimited lifetime.
	if out.Expires <= 0 || out.Expires > 31536000 {
		return oauthTokenResponse{}, errors.New("OAuth 令牌缺少有效期限")
	}
	return out, nil
}
func oauthAccess(ctx context.Context, s *engine.Store, cfg engine.MCPServer) (engine.MCPOAuth, error) {
	lock := oauthLock(cfg.ID)
	lock.Lock()
	defer lock.Unlock()
	v, e := s.MCPOAuth(cfg.ID)
	if e != nil || v.Revision != cfg.Revision || v.Resource != cfg.Endpoint {
		return v, engine.ErrDenied
	}
	if v.Access != "" && (v.Expires > time.Now().Unix()+15 || v.Refresh == "" && v.Expires > time.Now().Unix()) {
		return v, nil
	}
	if v.Refresh == "" {
		return v, errOAuthGrant
	}
	tok, e := oauthExchange(ctx, v, url.Values{"grant_type": {"refresh_token"}, "refresh_token": {v.Refresh}})
	if e != nil {
		if errors.Is(e, errOAuthGrant) {
			_ = s.SaveMCPOAuthTokens(v, "", "", 0)
		}
		return v, e
	}
	if tok.Refresh == "" {
		tok.Refresh = v.Refresh
	}
	if e = s.SaveMCPOAuthTokens(v, tok.Access, tok.Refresh, time.Now().Unix()+tok.Expires); e != nil {
		return v, e
	}
	return s.MCPOAuth(cfg.ID)
}

type oauthRoundTripper struct {
	store     *engine.Store
	cfg       engine.MCPServer
	authorize func() error
}

func (a oauthRoundTripper) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.URL.String() != a.cfg.Endpoint {
		return nil, engine.ErrDenied
	}
	if e := a.authorize(); e != nil {
		return nil, e
	}
	v, e := oauthAccess(r.Context(), a.store, a.cfg)
	if e != nil {
		return nil, e
	}
	if e = a.authorize(); e != nil {
		return nil, e
	}
	req := r.Clone(r.Context())
	req.Header.Set("Authorization", "Bearer "+v.Access)
	res, e := http.DefaultTransport.RoundTrip(req)
	if e == nil && res.StatusCode == 401 {
		_ = a.store.InvalidateMCPOAuth(v)
	} // no automatic replay
	return res, e
}
func (s Server) oauthRedirect() string {
	u, e := url.Parse(s.BaseURL)
	if e != nil || !loopbackHost(u.Hostname()) || u.Scheme != "http" {
		return ""
	}
	return u.Scheme + "://" + u.Host + oauthCallbackPath
}
func (s Server) registerMCPOAuth(mux *http.ServeMux) {
	admin := func(fn func(http.ResponseWriter, *http.Request, engine.Principal)) http.HandlerFunc {
		return s.auth(func(w http.ResponseWriter, r *http.Request, p engine.Principal) {
			if !p.Admin {
				fail(w, engine.ErrDenied)
				return
			}
			w.Header().Set("Cache-Control", "no-store")
			fn(w, r, p)
		})
	}
	mux.HandleFunc("GET /api/v1/mcp-servers/{id}/oauth", admin(func(w http.ResponseWriter, r *http.Request, p engine.Principal) {
		v, e := s.Store.MCPOAuth(r.PathValue("id"))
		status := "unconfigured"
		if e == nil {
			status = v.Status(time.Now().Unix())
		} else if !errors.Is(e, engine.ErrNotFound) {
			fail(w, e)
			return
		}
		write(w, 200, map[string]any{"status": status, "issuer": v.Issuer, "client_id": v.ClientID, "scope": v.Scope, "expires": v.Expires, "redirect_uri": s.oauthRedirect()})
	}))
	mux.HandleFunc("POST /api/v1/mcp-servers/{id}/oauth", admin(func(w http.ResponseWriter, r *http.Request, p engine.Principal) {
		var in oauthStart
		if e := decode(w, r, &in); e != nil {
			fail(w, e)
			return
		}
		cfg, e := s.Store.MCPServer(r.PathValue("id"))
		if e != nil {
			fail(w, e)
			return
		}
		redirect := s.oauthRedirect()
		if cfg.Enabled || cfg.Transport != "http" || cfg.Revision != in.Revision || redirect == "" {
			fail(w, errors.New("需要停用 HTTP 资源、刷新版本并通过本机网关授权"))
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), 25*time.Second)
		defer cancel()
		v, e := discoverOAuth(ctx, cfg.Endpoint, in)
		if e != nil {
			fail(w, e)
			return
		}
		state, e := engine.Random(32)
		if e != nil {
			fail(w, e)
			return
		}
		verifier, e := engine.Random(32)
		if e != nil {
			fail(w, e)
			return
		}
		v.ID = cfg.ID
		v.Revision = cfg.Revision
		v.Redirect = redirect
		v.StateHash = oauthHash(state)
		v.Verifier = verifier
		v.Deadline = time.Now().Add(5 * time.Minute).Unix()
		u, _ := url.Parse(v.AuthorizationURL)
		q := u.Query()
		challenge := sha256.Sum256([]byte(verifier))
		for k, val := range map[string]string{"response_type": "code", "client_id": v.ClientID, "redirect_uri": redirect, "resource": v.Resource, "state": state, "code_challenge": base64.RawURLEncoding.EncodeToString(challenge[:]), "code_challenge_method": "S256"} {
			q.Set(k, val)
		}
		if v.Scope != "" {
			q.Set("scope", v.Scope)
		}
		u.RawQuery = q.Encode()
		if e = s.Store.ConfigureMCPOAuth(p, v); e != nil {
			fail(w, e)
			return
		}
		write(w, 200, map[string]any{"authorization_url": u.String(), "redirect_uri": redirect, "expires_in": 300})
	}))
	mux.HandleFunc("DELETE /api/v1/mcp-servers/{id}/oauth", admin(func(w http.ResponseWriter, r *http.Request, p engine.Principal) {
		var in struct {
			Revision int64 `json:"revision"`
		}
		if e := decode(w, r, &in); e != nil {
			fail(w, e)
			return
		}
		e := s.Store.DisconnectMCPOAuth(p, r.PathValue("id"), in.Revision)
		respond(w, map[string]bool{"disconnected": e == nil}, e)
	}))
	mux.HandleFunc("GET "+oauthCallbackPath, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("Referrer-Policy", "no-referrer")
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		host, _, _ := net.SplitHostPort(r.RemoteAddr)
		if !loopbackHost(host) || s.oauthRedirect() == "" || "http://"+r.Host+oauthCallbackPath != s.oauthRedirect() {
			http.Error(w, "OAuth callback requires local browser", 403)
			return
		}
		q := r.URL.Query()
		if len(q["state"]) != 1 || len(q.Get("state")) != 64 {
			http.Error(w, "Invalid or expired OAuth state", 400)
			return
		}
		v, e := s.Store.MCPOAuthByState(oauthHash(q.Get("state")))
		if e != nil {
			http.Error(w, "Invalid or expired OAuth state", 400)
			return
		}
		if v.Redirect != s.oauthRedirect() || (v.RequireIssuer && !q.Has("iss")) || (q.Has("iss") && (len(q["iss"]) != 1 || q.Get("iss") != v.Issuer)) {
			http.Error(w, "Invalid OAuth issuer", 400)
			return
		}
		if e = s.Store.ConsumeMCPOAuth(v); e != nil {
			http.Error(w, "OAuth state already consumed", 400)
			return
		}
		if q.Has("error") || len(q["code"]) != 1 || q.Get("code") == "" || len(q.Get("code")) > 8192 {
			http.Error(w, "OAuth authorization declined; reconnect from Magterm", 400)
			return
		}
		tok, e := oauthExchange(r.Context(), v, url.Values{"grant_type": {"authorization_code"}, "code": {q.Get("code")}, "redirect_uri": {v.Redirect}, "code_verifier": {v.Verifier}})
		if e == nil {
			e = s.Store.SaveMCPOAuthTokens(v, tok.Access, tok.Refresh, time.Now().Unix()+tok.Expires)
		}
		if e != nil {
			http.Error(w, "OAuth exchange failed; reconnect from Magterm", 400)
			return
		}
		fmt.Fprintln(w, "授权成功。请返回 Magterm，刷新资源详情后启用并分配权限。")
	})
}
