package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"magterm/internal/authinit"
	"magterm/internal/engine"
	"magterm/internal/mcp"
)

func isLocalNode(node string) bool {
	node = strings.TrimSpace(node)
	return node == "" || node == "local"
}

func (s Server) nativeSSHNode(p engine.Principal, node string) (*engine.Node, error) {
	node = strings.TrimSpace(node)
	if isLocalNode(node) {
		return nil, nil
	}
	if !p.AllowsNode(node) {
		return nil, engine.ErrDenied
	}
	n, err := s.Store.Node(node)
	if err != nil {
		return nil, err
	}
	if n.IsNativeSSH() {
		return &n, nil
	}
	return nil, nil
}

func (s Server) remoteForNode(p engine.Principal, node string) (Remote, error) {
	if !p.AllowsNode(node) {
		return Remote{}, engine.ErrDenied
	}
	n, err := s.Store.Node(node)
	if err != nil {
		return Remote{}, err
	}
	return pinnedRemote(s.Store, n, 35*time.Second)
}

func pinnedRemote(s *engine.Store, n engine.Node, timeout time.Duration) (Remote, error) {
	base, tok, err := s.ResolvePinnedNodeEndpoint(n)
	if err != nil {
		return Remote{}, err
	}
	rem := NewRemote(base, tok)
	rem.HTTP = s.NodeHTTPClient(n, timeout)
	return rem, nil
}

func executionRemote(s *engine.Store, p engine.Principal, n engine.Node) (Remote, error) {
	rem, e := pinnedRemote(s, n, 35*time.Second)
	if e != nil {
		return Remote{}, e
	}
	rem.ExecutionActor, e = executionDelegate(s, p)
	if e != nil {
		return Remote{}, e
	}
	rem.ExecutionPTY = p.CanUsePTY(engine.Workspace{})
	return rem, nil
}

func (s Server) proxyNodeHTTP(w http.ResponseWriter, r *http.Request, p engine.Principal, node, remotePath string) bool {
	node = strings.TrimSpace(node)
	if isLocalNode(node) {
		return false
	}
	if !p.AllowsNode(node) {
		fail(w, engine.ErrDenied)
		return true
	}
	metadataRead := r.Method == http.MethodGet && (remotePath == "/api/v1/runtime" || remotePath == "/api/v1/workspaces")
	parent, child, routed := splitDeviceRoute(node)
	if routed {
		if !p.IsOwner() && !metadataRead {
			fail(w, engine.ErrDenied)
			return true
		}
		sep := "?"
		if strings.Contains(remotePath, "?") {
			sep = "&"
		}
		remotePath += sep + "node=" + url.QueryEscape(child)
		node = parent
	}
	n, err := s.Store.Node(node)
	if err != nil {
		fail(w, err)
		return true
	}
	if routed && !n.IsGateway() {
		fail(w, engine.ErrDenied)
		return true
	}
	if n.IsNativeSSH() {
		return false
	}
	if !p.IsOwner() && !metadataRead {
		fail(w, engine.ErrDenied)
		return true
	}
	rem, err := pinnedRemote(s.Store, n, 35*time.Second)
	if err != nil {
		fail(w, err)
		return true
	}

	var body io.Reader
	if r.Body != nil && r.Method != http.MethodGet && r.Method != http.MethodHead {
		body = http.MaxBytesReader(w, r.Body, 16<<20)
	}
	raw, err := rem.Request(r.Context(), r.Method, remotePath, body)
	if err != nil {
		fail(w, err)
		return true
	}
	writeRemoteJSON(w, raw)
	return true
}

type statusCaptureWriter struct {
	http.ResponseWriter
	code           int
	intercepted404 bool
}

func (w *statusCaptureWriter) WriteHeader(statusCode int) {
	w.code = statusCode
	if statusCode == http.StatusNotFound {
		w.intercepted404 = true
		return
	}
	w.ResponseWriter.WriteHeader(statusCode)
}

func (w *statusCaptureWriter) Write(b []byte) (int, error) {
	if w.intercepted404 {
		return len(b), nil
	}
	return w.ResponseWriter.Write(b)
}

func (s Server) registerNodes(mux *http.ServeMux) {
	mux.HandleFunc("POST /api/v1/nodes/permissions", s.auth(func(w http.ResponseWriter, r *http.Request, p engine.Principal) {
		if !p.IsOwner() {
			fail(w, engine.ErrDenied)
			return
		}
		name := r.URL.Query().Get("node")
		if !isLocalNode(name) {
			rec := &statusCaptureWriter{ResponseWriter: w}
			if s.proxyNodeHTTP(rec, r, p, name, "/api/v1/nodes/permissions") {
				if rec.intercepted404 {
					write(w, 400, map[string]string{"error": "对方受控端版本较旧，尚不支持从主控卡片发起系统授权；请先升级该受控端或在对方电脑本地开启"})
				}
				return
			}
			write(w, 400, map[string]string{"error": "SSH 或旧执行器不支持远端系统授权申请；请使用原生受控端"})
			return
		}
		var req struct {
			Item string `json:"item"`
		}
		if e := decode(w, r, &req); e != nil {
			fail(w, e)
			return
		}
		if req.Item == "all" || req.Item == "" {
			write(w, 400, map[string]string{"error": "仅支持单项授权申请"})
			return
		}
		id, e := authinit.Queue(s.Store.Dir, req.Item)
		if e != nil {
			fail(w, e)
			return
		}
		write(w, 200, map[string]any{"request_id": id, "authorization": authinit.Snapshot(s.Store.Dir)})
	}))

	mux.HandleFunc("GET /api/v1/runtime", s.auth(func(w http.ResponseWriter, r *http.Request, p engine.Principal) {
		node := r.URL.Query().Get("node")
		if s.proxyNodeHTTP(w, r, p, node, "/api/v1/runtime") {
			return
		}
		if sshNode, err := s.nativeSSHNode(p, node); err != nil {
			fail(w, err)
			return
		} else if sshNode != nil {
			ctx, cancel := context.WithTimeout(r.Context(), 3*time.Second)
			defer cancel()
			view := s.Store.ProbeOneNode(ctx, *sshNode)
			if view.Runtime != nil {
				write(w, 200, view.Runtime)
				return
			}
			write(w, 200, engine.RuntimeSummary{
				Hostname:  sshNode.Name,
				OS:        "ssh",
				Arch:      "-",
				Shell:     "/bin/sh",
				Version:   "native-ssh",
				MaxActive: engine.MaxActive,
			})
			return
		}
		write(w, 200, s.Store.RuntimeInfo())
	}))

	mux.HandleFunc("GET /api/v1/ssh-hosts", s.auth(func(w http.ResponseWriter, r *http.Request, p engine.Principal) {
		if !p.Admin {
			fail(w, engine.ErrDenied)
			return
		}
		write(w, 200, engine.DiscoverSSHConfigHosts(s.ScopedMCPPort))
	}))

	mux.HandleFunc("GET /api/v1/nodes", s.auth(func(w http.ResponseWriter, r *http.Request, p engine.Principal) {
		base := s.BaseURL
		if base == "" {
			base = "http://" + r.Host
		}
		views, err := s.Store.FleetViews(r.Context(), p, base)
		respond(w, views, err)
	}))

	mux.HandleFunc("POST /api/v1/nodes", s.auth(func(w http.ResponseWriter, r *http.Request, p engine.Principal) {
		var req engine.NodeCreate
		if err := decode(w, r, &req); err != nil {
			fail(w, err)
			return
		}
		n, err := s.Store.AddNode(p, req)
		if err != nil {
			fail(w, err)
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), 3500*time.Millisecond)
		defer cancel()
		write(w, 200, s.Store.ProbeOneNode(ctx, n))
	}))

	mux.HandleFunc("PATCH /api/v1/nodes/{name}", s.auth(func(w http.ResponseWriter, r *http.Request, p engine.Principal) {
		var req engine.NodeCreate
		if err := decode(w, r, &req); err != nil {
			fail(w, err)
			return
		}
		n, err := s.Store.UpdateNode(p, r.PathValue("name"), req)
		if err != nil {
			fail(w, err)
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), 3500*time.Millisecond)
		defer cancel()
		write(w, 200, s.Store.ProbeOneNode(ctx, n))
	}))

	s.registerSelfUninstallRoute(mux)
	mux.HandleFunc("DELETE /api/v1/nodes/{name}", s.auth(func(w http.ResponseWriter, r *http.Request, p engine.Principal) {
		name := r.PathValue("name")
		var remoteUninstall string
		if p.Admin {
			if existing, nErr := s.Store.Node(name); nErr == nil {
				remoteUninstall = s.remoteUninstallBeforeDelete(r.Context(), existing)
			}
		}
		err := s.Store.DeleteNode(p, name)
		if err == nil {
			RevokeShortJoinForNode(s.Store.Dir, name)
		}
		respond(w, map[string]any{
			"deleted":          err == nil,
			"remote_uninstall": remoteUninstall,
		}, err)
	}))

	mux.HandleFunc("POST /api/v1/nodes/{name}/ping", s.auth(func(w http.ResponseWriter, r *http.Request, p engine.Principal) {
		name := r.PathValue("name")
		if !p.AllowsNode(name) {
			fail(w, engine.ErrDenied)
			return
		}
		n, err := s.Store.Node(name)
		if err != nil {
			fail(w, err)
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), 3500*time.Millisecond)
		defer cancel()
		write(w, 200, s.Store.ProbeOneNode(ctx, n))
	}))

	mux.HandleFunc("GET /api/v1/nodes/telemetry", s.auth(func(w http.ResponseWriter, r *http.Request, p engine.Principal) {
		nodeName := strings.TrimSpace(r.URL.Query().Get("node"))
		if nodeName != "" {
			if !p.AllowsNode(nodeName) {
				fail(w, engine.ErrDenied)
				return
			}
			if n, e := s.Store.Node(nodeName); e == nil && !n.IsNativeSSH() {
				rem, e := s.remoteForNode(p, nodeName)
				if e != nil {
					fail(w, e)
					return
				}
				raw, e := rem.Request(r.Context(), http.MethodGet, "/api/v1/nodes/telemetry?node=local", nil)
				if e != nil {
					fail(w, e)
					return
				}
				var data map[string]engine.NodeTelemetry
				if e = json.Unmarshal(raw, &data); e != nil {
					fail(w, e)
					return
				}
				t, ok := data["local"]
				if !ok {
					fail(w, errors.New("远端未返回遥测数据"))
					return
				}
				t.Node = nodeName
				write(w, 200, map[string]engine.NodeTelemetry{nodeName: t})
				return
			}
			t := s.Store.SampleNodeTelemetry(r.Context(), nodeName)
			write(w, 200, map[string]engine.NodeTelemetry{nodeName: t})
			return
		}
		write(w, 200, s.Store.SampleAllTelemetry(r.Context(), p))
	}))

	mux.HandleFunc("PUT /api/v1/nodes/{name}/sudo", s.auth(func(w http.ResponseWriter, r *http.Request, p engine.Principal) {
		if !p.Admin {
			fail(w, engine.ErrDenied)
			return
		}
		var req struct {
			Enabled  bool   `json:"enabled"`
			Password string `json:"password,omitempty"`
		}
		if err := decode(w, r, &req); err != nil {
			fail(w, err)
			return
		}
		res, err := s.Store.SetNodeSudo(r.Context(), p, r.PathValue("name"), req.Enabled, req.Password)
		respond(w, res, err)
	}))
}

func extractScopedMCPToken(r *http.Request) (token string, fromBearer bool) {
	if tok, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer "); ok && strings.TrimSpace(tok) != "" {
		return strings.TrimSpace(tok), true
	}
	if tok := strings.TrimSpace(r.PathValue("token")); tok != "" {
		return tok, false
	}
	return "", false
}

func writeScopedMCPHeaders(w http.ResponseWriter) {
	w.Header().Set("Access-Control-Allow-Origin", "*")
	w.Header().Set("Access-Control-Allow-Methods", "POST, GET, DELETE, OPTIONS")
	w.Header().Set("Access-Control-Allow-Headers", "Authorization, Content-Type, Accept, Mcp-Session-Id, MCP-Protocol-Version, Mcp-Method, Mcp-Name")
	w.Header().Set("Access-Control-Expose-Headers", "Mcp-Session-Id, WWW-Authenticate")
}

func NewScopedMCPHandler(store *engine.Store, baseURL string) http.Handler {
	return NewScopedMCPHandlerWithHook(store, baseURL, nil)
}

func NewScopedMCPHandlerWithHook(store *engine.Store, baseURL string, onReconcile func()) http.Handler {
	mux := http.NewServeMux()
	oauth := newStatelessOAuthProvider(store, onReconcile)

	authPrincipal := func(tok string) (engine.Principal, bool, error) {
		if strings.HasPrefix(tok, "mtoat_") {
			p, err := oauth.AuthenticateAccessToken(tok)
			return p, true, err
		}
		p, err := store.Auth(tok, "")
		if err != nil {
			return engine.Principal{}, false, err
		}
		if p.Admin || !p.Grants.AllowRemoteIngress {
			return engine.Principal{}, false, engine.ErrDenied
		}
		return p, false, nil
	}

	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) {
		write(w, 200, map[string]string{"status": "ok", "mode": "scoped-mcp", "version": engine.Version})
	})

	for _, pat := range []string{
		"/.well-known/oauth-protected-resource",
		"/.well-known/oauth-protected-resource/{rest...}",
		"/mcp/.well-known/oauth-protected-resource",
	} {
		mux.HandleFunc(pat, oauth.ServeProtectedResourceMeta)
	}
	for _, pat := range []string{
		"/.well-known/oauth-authorization-server",
		"/.well-known/oauth-authorization-server/{rest...}",
		"/.well-known/openid-configuration",
		"/.well-known/openid-configuration/{rest...}",
		"/mcp/.well-known/oauth-authorization-server",
		"/mcp/.well-known/openid-configuration",
	} {
		mux.HandleFunc(pat, oauth.ServeAuthServerMeta)
	}
	for _, prefix := range []string{"", "/mcp"} {
		mux.HandleFunc(prefix+"/oauth/register", oauth.ServeRegister)
		mux.HandleFunc(prefix+"/oauth/authorize", oauth.ServeAuthorize)
		mux.HandleFunc(prefix+"/oauth/token", oauth.ServeToken)
		mux.HandleFunc(prefix+"/oauth/jwks", oauth.ServeJWKS)
	}

	mcpHTTP := mcp.NewStreamableHTTPHandler(func(r *http.Request) *mcp.Server {
		tok, _ := extractScopedMCPToken(r)
		if tok == "" {
			return nil
		}
		p, _, err := authPrincipal(tok)
		if err != nil {
			return nil
		}
		sessKey := r.Header.Get("Mcp-Session-Id")
		if sessKey == "" {
			sessKey = r.Header.Get(workerSessionHeader)
		}
		hdrMeta := decodeMCPCallMetaFromHTTP(r)
		disp := LocalWithBase(store, p, baseURL)
		return StoreMCP(store, p, func(ctx context.Context, tool string, raw json.RawMessage) (ToolReply, error) {
			ctx = engine.WithCollabSession(ctx, sessKey)
			if len(hdrMeta) > 0 {
				merged := make(map[string]any, len(hdrMeta)+len(engine.CollabCallMetaFromContext(ctx)))
				for k, v := range hdrMeta {
					merged[k] = v
				}
				for k, v := range engine.CollabCallMetaFromContext(ctx) {
					merged[k] = v
				}
				ctx = engine.WithCollabCallMeta(ctx, merged)
			}
			ctx = engine.WithCollabStreamableHTTP(ctx)
			ctx = applyHTTPConversationTransport(ctx, r.Header.Get("MCP-Protocol-Version"))
			return disp(ctx, tool, raw)
		})
	}, &mcp.StreamableHTTPOptions{
		Stateless:           true,
		JSONResponse:        true,
		MaxRequestBodyBytes: 4 << 20,
		MintSessionID:       func(*http.Request) string { return engine.MintStatelessMCPSessionID(store.Dir) },
	})

	writeUnauthorizedChallenge := func(w http.ResponseWriter, r *http.Request, invalidToken bool) {
		origin, prefix := resolvePublicOriginAndPrefix(r)
		resPath := prefix
		if resPath == "" {
			resPath = "/mcp"
		}
		metaURL := origin + "/.well-known/oauth-protected-resource" + resPath
		hdr := `Bearer realm="magterm", resource_metadata="` + metaURL + `"`
		if invalidToken {
			hdr = `Bearer realm="magterm", error="invalid_token", resource_metadata="` + metaURL + `"`
		}
		w.Header().Set("WWW-Authenticate", hdr)
		write(w, http.StatusUnauthorized, map[string]string{"error": "需要 OAuth 2.1 授权或有效客户端令牌"})
	}

	serveMCP := func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Has("j") || r.URL.Query().Has("dl") {
			serveShortJoinOverMCPQuery(w, r, store.Dir)
			return
		}
		writeScopedMCPHeaders(w)
		if r.Method == http.MethodOptions {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		tok, _ := extractScopedMCPToken(r)
		if tok == "" {
			writeUnauthorizedChallenge(w, r, false)
			return
		}
		_, isOAuthTok, err := authPrincipal(tok)
		if err != nil {
			if isOAuthTok {
				writeUnauthorizedChallenge(w, r, true)
				return
			}
			write(w, http.StatusForbidden, map[string]string{"error": "拒绝未授权或未开启远程入口权限的令牌"})
			return
		}
		if r.Method != http.MethodPost {
			w.Header().Set("Allow", "POST, OPTIONS")
			http.Error(w, "Method Not Allowed", http.StatusMethodNotAllowed)
			return
		}
		serveWithCollabDeliveryReceipt(w, r, mcpHTTP.ServeHTTP)
	}
	mux.HandleFunc("/mcp", serveMCP)
	mux.HandleFunc("/mcp/{token}", serveMCP)
	mountMobileCompanionRoutes(mux, store, baseURL)
	mountShortJoinHTTPRoutes(mux, store.Dir, "", "/m")
	return mux
}
