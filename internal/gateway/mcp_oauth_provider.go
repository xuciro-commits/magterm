package gateway

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"html"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"magterm/internal/engine"
)

type statelessOAuthProvider struct {
	store       *engine.Store
	onReconcile func()
}

func newStatelessOAuthProvider(store *engine.Store, onReconcile func()) *statelessOAuthProvider {
	return &statelessOAuthProvider{
		store:       store,
		onReconcile: onReconcile,
	}
}

func (op *statelessOAuthProvider) signingKey() ([]byte, error) {
	fk, err := op.store.FabricKey()
	if err != nil {
		return nil, err
	}
	sum := sha256.Sum256(append([]byte("magterm-oauth21-v1:"), fk.Seed...))
	return sum[:], nil
}

func signOAuthEnvelope(key []byte, kind string, v any) (string, error) {
	raw, err := json.Marshal(v)
	if err != nil {
		return "", err
	}
	b64 := base64.RawURLEncoding.EncodeToString(raw)
	mac := hmac.New(sha256.New, key)
	mac.Write([]byte(kind + "." + b64))
	sig := base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
	return b64 + "." + sig, nil
}

func verifyOAuthEnvelope(key []byte, kind, token string, out any) error {
	b64, sig, ok := strings.Cut(token, ".")
	if !ok || b64 == "" || sig == "" {
		return errors.New("malformed token")
	}
	mac := hmac.New(sha256.New, key)
	mac.Write([]byte(kind + "." + b64))
	want := base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
	if subtle.ConstantTimeCompare([]byte(sig), []byte(want)) != 1 {
		return errors.New("invalid token signature")
	}
	raw, err := base64.RawURLEncoding.DecodeString(b64)
	if err != nil {
		return err
	}
	return json.Unmarshal(raw, out)
}

func (op *statelessOAuthProvider) deriveDCRSecret(key []byte, clientID string) string {
	mac := hmac.New(sha256.New, key)
	mac.Write([]byte("dcr-secret:" + clientID))
	return "mtoas_" + hex.EncodeToString(mac.Sum(nil)[:24])
}

type dcrClientClaims struct {
	Name         string   `json:"n,omitempty"`
	RedirectURIs []string `json:"r"`
	AuthMethod   string   `json:"m,omitempty"`
	IssuedAt     int64    `json:"iat"`
}

type oauthCodeClaims struct {
	ClientName    string `json:"sub"`
	DigestPrefix  string `json:"dig"`
	OAuthClientID string `json:"cid"`
	RedirectURI   string `json:"red"`
	Challenge     string `json:"cc"`
	Resource      string `json:"res,omitempty"`
	Scope         string `json:"scp,omitempty"`
	Nonce         string `json:"jti"`
	Exp           int64  `json:"exp"`
}

type oauthTokenClaims struct {
	ClientName    string `json:"sub"`
	DigestPrefix  string `json:"dig"`
	OAuthClientID string `json:"cid,omitempty"`
	Resource      string `json:"res,omitempty"`
	Scope         string `json:"scp,omitempty"`
	Exp           int64  `json:"exp"`
}

func (op *statelessOAuthProvider) AuthenticateAccessToken(rawTok string) (engine.Principal, error) {
	body, ok := strings.CutPrefix(strings.TrimSpace(rawTok), "mtoat_")
	if !ok {
		return engine.Principal{}, engine.ErrDenied
	}
	key, err := op.signingKey()
	if err != nil {
		return engine.Principal{}, err
	}
	var claims oauthTokenClaims
	if err := verifyOAuthEnvelope(key, "at", body, &claims); err != nil {
		return engine.Principal{}, engine.ErrDenied
	}
	if time.Now().Unix() > claims.Exp {
		return engine.Principal{}, engine.ErrDenied
	}
	p, _, err := op.store.ClientPrincipalForOAuth(claims.ClientName, claims.DigestPrefix)
	return p, err
}

func resolvePublicOriginAndPrefix(r *http.Request) (origin, prefix string) {
	if o := strings.TrimSpace(r.Header.Get("X-Magterm-Public-Origin")); o != "" {
		origin = strings.TrimRight(o, "/")
	} else {
		scheme := strings.TrimSpace(strings.Split(r.Header.Get("X-Forwarded-Proto"), ",")[0])
		if scheme != "https" && scheme != "http" {
			if r.TLS != nil {
				scheme = "https"
			} else {
				scheme = "http"
			}
		}
		host := strings.TrimSpace(strings.Split(r.Header.Get("X-Forwarded-Host"), ",")[0])
		if host == "" {
			host = r.Host
		}
		if host == "" {
			host = "127.0.0.1:18781"
		}
		origin = scheme + "://" + host
	}
	prefix = strings.TrimRight(strings.TrimSpace(r.Header.Get("X-Magterm-Ingress-Prefix")), "/")
	return origin, prefix
}

func validOAuthRedirectURI(raw string) (*url.URL, bool) {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.Fragment != "" || u.Host == "" {
		return nil, false
	}
	scheme := strings.ToLower(u.Scheme)
	host := strings.ToLower(u.Hostname())
	if scheme == "https" {
		return u, true
	}
	if scheme == "http" && (host == "localhost" || host == "127.0.0.1" || host == "::1") {
		return u, true
	}
	return nil, false
}

func redirectMatchesRegistered(registered []string, candidate string) bool {
	cu, ok := validOAuthRedirectURI(candidate)
	if !ok {
		return false
	}
	for _, reg := range registered {
		if reg == candidate {
			return true
		}
		// RFC 8252 §7.3: native loopback clients may vary ephemeral port.
		ru, rOK := validOAuthRedirectURI(reg)
		if rOK && strings.EqualFold(ru.Scheme, "http") && strings.EqualFold(cu.Scheme, "http") &&
			strings.EqualFold(ru.Hostname(), cu.Hostname()) && ru.Path == cu.Path {
			return true
		}
	}
	return false
}

func writeOAuthJSON(w http.ResponseWriter, code int, v any) {
	writeScopedMCPHeaders(w)
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Pragma", "no-cache")
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

func (op *statelessOAuthProvider) ServeProtectedResourceMeta(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodOptions {
		writeScopedMCPHeaders(w)
		w.WriteHeader(http.StatusNoContent)
		return
	}
	origin, prefix := resolvePublicOriginAndPrefix(r)
	resourcePath := prefix
	if resourcePath == "" {
		resourcePath = "/mcp"
	}
	issuer := origin + prefix
	writeOAuthJSON(w, http.StatusOK, map[string]any{
		"resource":                 origin + resourcePath,
		"authorization_servers":    []string{issuer},
		"bearer_methods_supported": []string{"header"},
		"scopes_supported":         []string{"mcp", "openid", "profile", "email"},
	})
}

func (op *statelessOAuthProvider) ServeAuthServerMeta(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodOptions {
		writeScopedMCPHeaders(w)
		w.WriteHeader(http.StatusNoContent)
		return
	}
	origin, prefix := resolvePublicOriginAndPrefix(r)
	issuer := origin + prefix
	writeOAuthJSON(w, http.StatusOK, map[string]any{
		"issuer":                                issuer,
		"authorization_endpoint":                issuer + "/oauth/authorize",
		"token_endpoint":                        issuer + "/oauth/token",
		"registration_endpoint":                 issuer + "/oauth/register",
		"jwks_uri":                              issuer + "/oauth/jwks",
		"response_types_supported":              []string{"code"},
		"response_modes_supported":              []string{"query"},
		"grant_types_supported":                 []string{"authorization_code", "refresh_token"},
		"token_endpoint_auth_methods_supported": []string{"none", "client_secret_post", "client_secret_basic"},
		"code_challenge_methods_supported":      []string{"S256"},
		"scopes_supported":                      []string{"mcp", "openid", "profile", "email"},
		"subject_types_supported":               []string{"public"},
		"id_token_signing_alg_values_supported": []string{"EdDSA"},
	})
}

func (op *statelessOAuthProvider) ServeJWKS(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodOptions {
		writeScopedMCPHeaders(w)
		w.WriteHeader(http.StatusNoContent)
		return
	}
	fk, err := op.store.FabricKey()
	if err != nil {
		writeOAuthJSON(w, http.StatusInternalServerError, map[string]string{"error": "server_error"})
		return
	}
	writeOAuthJSON(w, http.StatusOK, map[string]any{
		"keys": []map[string]any{{
			"kty": "OKP",
			"crv": "Ed25519",
			"use": "sig",
			"alg": "EdDSA",
			"kid": fk.NodeID,
			"x":   base64.RawURLEncoding.EncodeToString(fk.Pub),
		}},
	})
}

func (op *statelessOAuthProvider) ServeRegister(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodOptions {
		writeScopedMCPHeaders(w)
		w.WriteHeader(http.StatusNoContent)
		return
	}
	if r.Method != http.MethodPost {
		http.Error(w, "Method Not Allowed", http.StatusMethodNotAllowed)
		return
	}
	var req struct {
		ClientName              string   `json:"client_name"`
		RedirectURIs            []string `json:"redirect_uris"`
		GrantTypes              []string `json:"grant_types"`
		ResponseTypes           []string `json:"response_types"`
		TokenEndpointAuthMethod string   `json:"token_endpoint_auth_method"`
		Scope                   string   `json:"scope"`
	}
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10))
	if err := dec.Decode(&req); err != nil || len(req.RedirectURIs) == 0 || len(req.RedirectURIs) > 16 {
		writeOAuthJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid_client_metadata", "error_description": "redirect_uris required"})
		return
	}
	cleanRedirects := make([]string, 0, len(req.RedirectURIs))
	for _, ru := range req.RedirectURIs {
		if _, ok := validOAuthRedirectURI(ru); !ok {
			writeOAuthJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid_redirect_uri", "error_description": "redirect_uri must be https or loopback http"})
			return
		}
		cleanRedirects = append(cleanRedirects, strings.TrimSpace(ru))
	}
	authMethod := strings.TrimSpace(req.TokenEndpointAuthMethod)
	if authMethod == "" {
		authMethod = "none"
	}
	name := strings.TrimSpace(req.ClientName)
	if len([]rune(name)) > 80 {
		name = string([]rune(name)[:80])
	}
	key, err := op.signingKey()
	if err != nil {
		writeOAuthJSON(w, http.StatusInternalServerError, map[string]string{"error": "server_error"})
		return
	}
	now := time.Now().Unix()
	tok, err := signOAuthEnvelope(key, "dcr", dcrClientClaims{
		Name:         name,
		RedirectURIs: cleanRedirects,
		AuthMethod:   authMethod,
		IssuedAt:     now,
	})
	if err != nil {
		writeOAuthJSON(w, http.StatusInternalServerError, map[string]string{"error": "server_error"})
		return
	}
	clientID := "mtoac_" + tok
	resp := map[string]any{
		"client_id":                  clientID,
		"client_id_issued_at":        now,
		"client_name":                name,
		"redirect_uris":              cleanRedirects,
		"grant_types":                []string{"authorization_code", "refresh_token"},
		"response_types":             []string{"code"},
		"token_endpoint_auth_method": authMethod,
	}
	if authMethod == "client_secret_post" || authMethod == "client_secret_basic" {
		resp["client_secret"] = op.deriveDCRSecret(key, clientID)
		resp["client_secret_expires_at"] = 0
	}
	writeOAuthJSON(w, http.StatusCreated, resp)
}

func (op *statelessOAuthProvider) ServeAuthorize(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodPost {
		http.Error(w, "Method Not Allowed", http.StatusMethodNotAllowed)
		return
	}
	_ = r.ParseForm()
	q := r.URL.Query()
	val := func(k string) string {
		if v := strings.TrimSpace(r.PostFormValue(k)); v != "" {
			return v
		}
		return strings.TrimSpace(q.Get(k))
	}

	clientID := val("client_id")
	redirectURI := val("redirect_uri")
	responseType := val("response_type")
	state := val("state")
	challenge := val("code_challenge")
	challengeMethod := val("code_challenge_method")
	resource := val("resource")
	scope := val("scope")

	ru, ok := validOAuthRedirectURI(redirectURI)
	if !ok || clientID == "" {
		http.Error(w, "invalid client_id or redirect_uri", http.StatusBadRequest)
		return
	}
	key, err := op.signingKey()
	if err != nil {
		http.Error(w, "server error", http.StatusInternalServerError)
		return
	}

	appLabel := clientID
	if dcrBody, isDCR := strings.CutPrefix(clientID, "mtoac_"); isDCR {
		var dc dcrClientClaims
		if err := verifyOAuthEnvelope(key, "dcr", dcrBody, &dc); err != nil || !redirectMatchesRegistered(dc.RedirectURIs, redirectURI) {
			http.Error(w, "unregistered client_id or mismatched redirect_uri", http.StatusBadRequest)
			return
		}
		if dc.Name != "" {
			appLabel = dc.Name
		} else {
			appLabel = ru.Hostname()
		}
	}

	redirectWithErr := func(errCode, desc string) {
		qOut := ru.Query()
		qOut.Set("error", errCode)
		if desc != "" {
			qOut.Set("error_description", desc)
		}
		if state != "" {
			qOut.Set("state", state)
		}
		ru.RawQuery = qOut.Encode()
		http.Redirect(w, r, ru.String(), http.StatusFound)
	}

	if responseType != "code" {
		redirectWithErr("unsupported_response_type", "only authorization code is supported")
		return
	}
	if challenge == "" || (challengeMethod != "" && !strings.EqualFold(challengeMethod, "S256")) {
		redirectWithErr("invalid_request", "PKCE S256 code_challenge is required")
		return
	}

	if r.Method == http.MethodGet {
		op.renderAuthorizePage(w, appLabel, ru.Host, clientID, redirectURI, state, challenge, resource, scope, "", http.StatusOK)
		return
	}

	if val("decision") == "deny" {
		redirectWithErr("access_denied", "user denied authorization")
		return
	}
	if LocalAgentActedRecently(op.store, SelfApprovalGuardDelay) {
		_ = op.store.Audit("oauth", "oauth.self_approve_blocked", clientID)
		op.renderAuthorizePage(w, appLabel, ru.Host, clientID, redirectURI, state, challenge, resource, scope, "安全拦截：本机智能体在过去 10 秒内刚刚执行过操作，严禁操作期间代点或自批授权；请先暂停智能体或静置 10 秒后由本人点击授权", http.StatusForbidden)
		return
	}

	cred := strings.TrimSpace(r.PostFormValue("credential"))
	var targetClient, digestPrefix string
	if p, authErr := op.store.Auth(cred, ""); authErr == nil && !p.Admin && p.Grants.AllowRemoteIngress {
		_, pfx, cErr := op.store.ClientPrincipalForOAuth(p.Name, "")
		if cErr == nil {
			targetClient = p.Name
			digestPrefix = pfx
		}
	} else if adminTok, aErr := op.store.AdminToken(); aErr == nil && adminTok != "" && subtle.ConstantTimeCompare([]byte(cred), []byte(adminTok)) == 1 {
		name, pfx, eErr := op.store.EnsureDefaultRemoteMCPClient(engine.Admin)
		if eErr == nil {
			targetClient = name
			digestPrefix = pfx
			if op.onReconcile != nil {
				op.onReconcile()
			}
		}
	}

	if targetClient == "" || digestPrefix == "" {
		time.Sleep(200 * time.Millisecond)
		op.renderAuthorizePage(w, appLabel, ru.Host, clientID, redirectURI, state, challenge, resource, scope, "令牌无效，或该客户端未开启远程 MCP 权限", http.StatusUnauthorized)
		return
	}

	nonceBytes := make([]byte, 16)
	_, _ = rand.Read(nonceBytes)
	codeBody, err := signOAuthEnvelope(key, "code", oauthCodeClaims{
		ClientName:    targetClient,
		DigestPrefix:  digestPrefix,
		OAuthClientID: clientID,
		RedirectURI:   redirectURI,
		Challenge:     challenge,
		Resource:      resource,
		Scope:         scope,
		Nonce:         hex.EncodeToString(nonceBytes),
		Exp:           time.Now().Unix() + 90,
	})
	if err != nil {
		http.Error(w, "failed to issue authorization code", http.StatusInternalServerError)
		return
	}

	origin, prefix := resolvePublicOriginAndPrefix(r)
	qOut := ru.Query()
	qOut.Set("code", "mtoacode_"+codeBody)
	if state != "" {
		qOut.Set("state", state)
	}
	qOut.Set("iss", origin+prefix)
	ru.RawQuery = qOut.Encode()
	w.Header().Set("Cache-Control", "no-store")
	http.Redirect(w, r, ru.String(), http.StatusFound)
}

func (op *statelessOAuthProvider) renderAuthorizePage(w http.ResponseWriter, appLabel, callbackHost, clientID, redirectURI, state, challenge, resource, scope, errMsg string, status int) {
	hostName, _ := os.Hostname()
	if hostName == "" {
		hostName = "Magterm Gateway"
	}
	errHTML := ""
	if errMsg != "" {
		errHTML = `<p class="err">` + html.EscapeString(errMsg) + `</p>`
	}
	page := `<!doctype html><html lang="zh-CN"><head><meta charset="utf-8"><meta name="viewport" content="width=device-width,initial-scale=1"><meta name="color-scheme" content="light dark"><title>授权连接 · Magterm MCP</title><style>
:root{color-scheme:light dark;--bg:#f6f7f9;--card:#ffffff;--ink:#111827;--muted:#6b7280;--line:#e5e7eb;--pri:#0f172a;--pri-ink:#ffffff;--err:#dc2626}
@media(prefers-color-scheme:dark){:root{--bg:#0b0d10;--card:#14181f;--ink:#f3f4f6;--muted:#9ca3af;--line:#262c36;--pri:#f3f4f6;--pri-ink:#0b0d10;--err:#f87171}}
*{box-sizing:border-box}body{margin:0;min-height:100vh;display:grid;place-items:center;padding:20px;background:var(--bg);color:var(--ink);font:14px/1.5 -apple-system,BlinkMacSystemFont,"Segoe UI",Roboto,sans-serif}
.card{width:100%;max-width:420px;background:var(--card);border:1px solid var(--line);border-radius:16px;padding:24px;box-shadow:0 12px 32px rgba(0,0,0,.12)}
h1{margin:0 0 6px;font-size:18px}p{margin:0 0 14px;color:var(--muted);font-size:13px}
.meta{background:var(--bg);border:1px solid var(--line);border-radius:10px;padding:10px 12px;margin-bottom:16px;font-size:12.5px}
.meta div{display:flex;justify-content:space-between;gap:8px;padding:3px 0}.meta b{color:var(--ink);word-break:break-all}
label{display:block;font-weight:600;margin-bottom:6px;font-size:13px}
input[type=password]{width:100%;padding:10px 12px;border-radius:10px;border:1px solid var(--line);background:var(--bg);color:var(--ink);font-size:14px;margin-bottom:14px}
.acts{display:flex;gap:10px}.acts button{flex:1;padding:10px 14px;border-radius:10px;border:1px solid var(--line);font-weight:600;font-size:14px;cursor:pointer}
button.pri{background:var(--pri);color:var(--pri-ink);border-color:var(--pri)}button.sec{background:transparent;color:var(--ink)}
.err{color:var(--err);font-weight:500;margin-bottom:12px}
</style></head><body><div class="card">
<h1>允许外部智能体接入 Magterm</h1>
<p>确认将该远程智能体连接至你的网关，授权后可随时在 Magterm 面板一键撤销。</p>
<div class="meta">
  <div><span>目标网关</span><b>` + html.EscapeString(hostName) + `</b></div>
  <div><span>请求方</span><b>` + html.EscapeString(appLabel) + `</b></div>
  <div><span>回调域名</span><b>` + html.EscapeString(callbackHost) + `</b></div>
</div>` + errHTML + `
<form method="post">
  <input type="hidden" name="response_type" value="code">
  <input type="hidden" name="client_id" value="` + html.EscapeString(clientID) + `">
  <input type="hidden" name="redirect_uri" value="` + html.EscapeString(redirectURI) + `">
  <input type="hidden" name="state" value="` + html.EscapeString(state) + `">
  <input type="hidden" name="code_challenge" value="` + html.EscapeString(challenge) + `">
  <input type="hidden" name="code_challenge_method" value="S256">
  <input type="hidden" name="resource" value="` + html.EscapeString(resource) + `">
  <input type="hidden" name="scope" value="` + html.EscapeString(scope) + `">
  <label for="cred">验证令牌（输入 mt_ 远程令牌或管理员令牌）</label>
  <input id="cred" name="credential" type="password" autocomplete="off" autofocus placeholder="粘贴 mt_... 或运行 magterm token 获取">
  <div class="acts">
    <button type="submit" name="decision" value="deny" class="sec">拒绝</button>
    <button type="submit" name="decision" value="approve" class="pri">允许接入</button>
  </div>
</form></div></body></html>`

	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Frame-Options", "DENY")
	w.Header().Set("Content-Security-Policy", "default-src 'none'; style-src 'unsafe-inline'; form-action *")
	w.WriteHeader(status)
	_, _ = w.Write([]byte(page))
}

func (op *statelessOAuthProvider) ServeToken(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodOptions {
		writeScopedMCPHeaders(w)
		w.WriteHeader(http.StatusNoContent)
		return
	}
	if r.Method != http.MethodPost {
		http.Error(w, "Method Not Allowed", http.StatusMethodNotAllowed)
		return
	}

	var form map[string]string
	ct := strings.ToLower(r.Header.Get("Content-Type"))
	if strings.Contains(ct, "application/json") {
		_ = json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10)).Decode(&form)
	} else {
		r.Body = http.MaxBytesReader(w, r.Body, 64<<10)
		_ = r.ParseForm()
		form = make(map[string]string, len(r.Form))
		for k, vs := range r.Form {
			if len(vs) > 0 {
				form[k] = vs[0]
			}
		}
	}
	get := func(k string) string { return strings.TrimSpace(form[k]) }

	clientID := get("client_id")
	clientSecret := get("client_secret")
	if basicID, basicSec, hasBasic := r.BasicAuth(); hasBasic {
		if clientID == "" {
			clientID = strings.TrimSpace(basicID)
		}
		if clientSecret == "" {
			clientSecret = strings.TrimSpace(basicSec)
		}
	}

	key, err := op.signingKey()
	if err != nil {
		writeOAuthJSON(w, http.StatusInternalServerError, map[string]string{"error": "server_error"})
		return
	}

	// Optional client_secret check (supports DCR confidential mode + pre-configured Magterm client ID/secret)
	if clientSecret != "" {
		if strings.HasPrefix(clientID, "mtoac_") {
			wantSec := op.deriveDCRSecret(key, clientID)
			if subtle.ConstantTimeCompare([]byte(clientSecret), []byte(wantSec)) != 1 {
				writeOAuthJSON(w, http.StatusUnauthorized, map[string]string{"error": "invalid_client"})
				return
			}
		} else if strings.HasPrefix(clientSecret, "mt_") {
			p, aErr := op.store.Auth(clientSecret, "")
			if aErr != nil || p.Admin || !p.Grants.AllowRemoteIngress || (clientID != "" && clientID != p.Name && clientID != "mcp-public-client") {
				writeOAuthJSON(w, http.StatusUnauthorized, map[string]string{"error": "invalid_client"})
				return
			}
		}
	}

	now := time.Now().Unix()
	grantType := get("grant_type")

	switch grantType {
	case "authorization_code":
		rawCode, ok := strings.CutPrefix(get("code"), "mtoacode_")
		if !ok || rawCode == "" {
			writeOAuthJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid_grant"})
			return
		}
		var cc oauthCodeClaims
		if err := verifyOAuthEnvelope(key, "code", rawCode, &cc); err != nil || now > cc.Exp {
			writeOAuthJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid_grant", "error_description": "authorization code expired or invalid"})
			return
		}

		if clientID != "" && cc.OAuthClientID != "" && clientID != cc.OAuthClientID {
			writeOAuthJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid_grant", "error_description": "client_id mismatch"})
			return
		}
		if red := get("redirect_uri"); red != "" && cc.RedirectURI != "" && red != cc.RedirectURI {
			writeOAuthJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid_grant", "error_description": "redirect_uri mismatch"})
			return
		}
		verifier := get("code_verifier")
		vSum := sha256.Sum256([]byte(verifier))
		gotChallenge := base64.RawURLEncoding.EncodeToString(vSum[:])
		if verifier == "" || subtle.ConstantTimeCompare([]byte(gotChallenge), []byte(cc.Challenge)) != 1 {
			writeOAuthJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid_grant", "error_description": "PKCE code_verifier mismatch"})
			return
		}
		if _, _, err := op.store.ClientPrincipalForOAuth(cc.ClientName, cc.DigestPrefix); err != nil {
			writeOAuthJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid_grant", "error_description": "client revoked"})
			return
		}
		// Consume only after verifying PKCE, client, redirect and current grant.
		// Commit before issuing tokens, so a lost reply or restart cannot
		// resurrect an already used code.
		consumed, err := op.store.ConsumeIngressOAuthCode(cc.Nonce, cc.Exp, time.Now().Unix())
		if err != nil {
			writeOAuthJSON(w, http.StatusInternalServerError, map[string]string{"error": "server_error"})
			return
		}
		if !consumed {
			writeOAuthJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid_grant", "error_description": "authorization code already used or expired"})
			return
		}

		res := get("resource")
		if res == "" {
			res = cc.Resource
		}
		scp := cc.Scope
		if scp == "" {
			scp = "mcp"
		}
		op.issueTokens(w, key, cc.ClientName, cc.DigestPrefix, cc.OAuthClientID, res, scp, now)

	case "refresh_token":
		rawRT, ok := strings.CutPrefix(get("refresh_token"), "mtort_")
		if !ok || rawRT == "" {
			writeOAuthJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid_grant"})
			return
		}
		var tc oauthTokenClaims
		if err := verifyOAuthEnvelope(key, "rt", rawRT, &tc); err != nil || now > tc.Exp {
			writeOAuthJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid_grant"})
			return
		}
		if clientID != "" && tc.OAuthClientID != "" && clientID != tc.OAuthClientID {
			writeOAuthJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid_grant"})
			return
		}
		if _, _, err := op.store.ClientPrincipalForOAuth(tc.ClientName, tc.DigestPrefix); err != nil {
			writeOAuthJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid_grant", "error_description": "client revoked or rotated"})
			return
		}
		res := get("resource")
		if res == "" {
			res = tc.Resource
		}
		scp := tc.Scope
		if scp == "" {
			scp = "mcp"
		}
		op.issueTokens(w, key, tc.ClientName, tc.DigestPrefix, tc.OAuthClientID, res, scp, now)

	default:
		writeOAuthJSON(w, http.StatusBadRequest, map[string]string{"error": "unsupported_grant_type"})
	}
}

func (op *statelessOAuthProvider) issueTokens(w http.ResponseWriter, key []byte, clientName, digestPrefix, oauthClientID, resource, scope string, now int64) {
	const accessTTL = 3600
	const refreshTTL = 90 * 24 * 3600
	atBody, err1 := signOAuthEnvelope(key, "at", oauthTokenClaims{
		ClientName:    clientName,
		DigestPrefix:  digestPrefix,
		OAuthClientID: oauthClientID,
		Resource:      resource,
		Scope:         scope,
		Exp:           now + accessTTL,
	})
	rtBody, err2 := signOAuthEnvelope(key, "rt", oauthTokenClaims{
		ClientName:    clientName,
		DigestPrefix:  digestPrefix,
		OAuthClientID: oauthClientID,
		Resource:      resource,
		Scope:         scope,
		Exp:           now + refreshTTL,
	})
	if err1 != nil || err2 != nil {
		writeOAuthJSON(w, http.StatusInternalServerError, map[string]string{"error": "server_error"})
		return
	}
	writeOAuthJSON(w, http.StatusOK, map[string]any{
		"access_token":  "mtoat_" + atBody,
		"refresh_token": "mtort_" + rtBody,
		"token_type":    "Bearer",
		"expires_in":    accessTTL,
		"scope":         scope,
	})
}

var _ = net.JoinHostPort
