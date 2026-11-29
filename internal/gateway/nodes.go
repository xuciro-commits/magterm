package gateway

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os/exec"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"quickrun/internal/engine"
)

func isLocalNode(node string) bool {
	node = strings.TrimSpace(node)
	return node == "" || node == "local"
}

func (s Server) remoteForNode(p engine.Principal, node string) (Remote, error) {
	if !p.AllowsNode(node) {
		return Remote{}, engine.ErrDenied
	}
	base, tok, err := s.Store.ResolveNodeEndpoint(node)
	if err != nil {
		return Remote{}, err
	}
	return NewRemote(base, tok), nil
}

func (s Server) proxyNodeHTTP(w http.ResponseWriter, r *http.Request, p engine.Principal, node, remotePath string) bool {
	if isLocalNode(node) {
		return false
	}
	rem, err := s.remoteForNode(p, node)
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
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(200)
	_, _ = w.Write(raw)
	return true
}

func (s Server) registerNodes(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/v1/runtime", s.auth(func(w http.ResponseWriter, r *http.Request, p engine.Principal) {
		node := r.URL.Query().Get("node")
		if s.proxyNodeHTTP(w, r, p, node, "/api/v1/runtime") {
			return
		}
		write(w, 200, s.Store.RuntimeInfo())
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
		ctx, cancel := context.WithTimeout(r.Context(), 2500*time.Millisecond)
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
		ctx, cancel := context.WithTimeout(r.Context(), 2500*time.Millisecond)
		defer cancel()
		write(w, 200, s.Store.ProbeOneNode(ctx, n))
	}))

	mux.HandleFunc("DELETE /api/v1/nodes/{name}", s.auth(func(w http.ResponseWriter, r *http.Request, p engine.Principal) {
		err := s.Store.DeleteNode(p, r.PathValue("name"))
		respond(w, map[string]bool{"deleted": err == nil}, err)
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
		ctx, cancel := context.WithTimeout(r.Context(), 2500*time.Millisecond)
		defer cancel()
		write(w, 200, s.Store.ProbeOneNode(ctx, n))
	}))

	mux.HandleFunc("GET /api/v1/tailscale", s.auth(func(w http.ResponseWriter, r *http.Request, p engine.Principal) {
		if !p.Admin {
			fail(w, engine.ErrDenied)
			return
		}
		write(w, 200, engine.InspectTailscale(s.ScopedMCPPort))
	}))

	mux.HandleFunc("POST /api/v1/tailscale/expose", s.auth(func(w http.ResponseWriter, r *http.Request, p engine.Principal) {
		if !p.Admin {
			fail(w, engine.ErrDenied)
			return
		}
		var req struct {
			Mode string `json:"mode"` // "serve" | "funnel" | "off"
		}
		if err := decode(w, r, &req); err != nil {
			fail(w, err)
			return
		}
		ts := engine.InspectTailscale(s.ScopedMCPPort)
		if !ts.Installed {
			fail(w, errors.New("未检测到本机 Tailscale 客户端，请先安装 Tailscale"))
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), 6*time.Second)
		defer cancel()
		var args []string
		target := fmt.Sprintf("http://127.0.0.1:%d", ts.ScopedMCPPort)
		switch req.Mode {
		case "serve":
			args = []string{"serve", "--bg", target}
		case "funnel":
			args = []string{"funnel", "--bg", target}
		case "off":
			args = []string{"serve", "reset"}
		default:
			fail(w, errors.New("mode 须为 serve、funnel 或 off"))
			return
		}
		out, err := exec.CommandContext(ctx, ts.BinaryPath, args...).CombinedOutput()
		if err != nil {
			fail(w, fmt.Errorf("Tailscale 执行返回：%s (%w)", strings.TrimSpace(string(out)), err))
			return
		}
		write(w, 200, map[string]any{"ok": true, "output": strings.TrimSpace(string(out)), "status": engine.InspectTailscale(s.ScopedMCPPort)})
	}))
}

// NewScopedMCPHandler builds an isolated MCP-only HTTP ingress for Tailscale Serve,
// Tailscale Funnel, and Aperture (/v1/mcp).
// It never exposes Web UI or /api/v1 routes, rejects local-admin tokens, and ONLY admits
// qr_ client tokens explicitly granted `allow_remote_ingress = true`.
func NewScopedMCPHandler(store *engine.Store, baseURL string) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) {
		write(w, 200, map[string]string{"status": "ok", "mode": "scoped-mcp", "version": engine.Version})
	})
	mcpHTTP := mcp.NewStreamableHTTPHandler(func(r *http.Request) *mcp.Server {
		tok, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
		if !ok {
			return nil
		}
		p, err := store.Auth(tok, "")
		if err != nil || p.Admin || !p.Grants.AllowRemoteIngress {
			return nil
		}
		return NewMCP(LocalWithBase(store, p, baseURL))
	}, &mcp.StreamableHTTPOptions{Stateless: true, JSONResponse: true, MaxRequestBodyBytes: 4 << 20})

	mux.HandleFunc("/mcp", func(w http.ResponseWriter, r *http.Request) {
		tok, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
		if !ok {
			write(w, 401, map[string]string{"error": "需要 Bearer 客户端令牌"})
			return
		}
		p, err := store.Auth(tok, "")
		if err != nil || p.Admin {
			write(w, 403, map[string]string{"error": "受限远程 MCP 入口拒绝管理员令牌或无效令牌"})
			return
		}
		if !p.Grants.AllowRemoteIngress {
			write(w, 403, map[string]string{"error": "该客户端未开启「远程网络入口权限」，无法通过受限网关接入"})
			return
		}
		mcpHTTP.ServeHTTP(w, r)
	})

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Sec-Fetch-Site") == "cross-site" {
			http.Error(w, "已拒绝跨站请求", 403)
			return
		}
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		mux.ServeHTTP(w, r)
	})
}
