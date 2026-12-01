package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os/exec"
	"strings"
	"time"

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
	base, tok, err := s.Store.ResolveNodeEndpoint(node)
	if err != nil {
		return Remote{}, err
	}
	n, e := s.Store.Node(node)
	if e != nil {
		return Remote{}, e
	}
	r := NewRemote(base, tok)
	r.HTTP = s.Store.NodeHTTPClient(n, 35*time.Second)
	return r, nil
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
	if n, err := s.Store.Node(node); err == nil && n.IsNativeSSH() {
		return false
	}
	if !p.Admin && remotePath != "/api/v1/runtime" && remotePath != "/api/v1/workspaces" {
		fail(w, engine.ErrDenied)
		return true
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

// Child management is administrative, not an implicit grant to route MCP calls.
func (s Server) childGateway(p engine.Principal, name string) (Remote, error) {
	if !p.Admin {
		return Remote{}, engine.ErrDenied
	}
	n, err := s.Store.Node(name)
	if err != nil {
		return Remote{}, err
	}
	if !n.IsGateway() {
		return Remote{}, errors.New("此设备是终端，不是网关")
	}
	return s.remoteForNode(p, name)
}

func (s Server) registerGatewayChildren(mux *http.ServeMux) {
	handler := func(w http.ResponseWriter, r *http.Request, p engine.Principal) {
		rem, err := s.childGateway(p, r.PathValue("name"))
		if err != nil {
			fail(w, err)
			return
		}
		path := "/api/v1/nodes"
		var body io.Reader
		if r.Method != http.MethodGet {
			child := r.PathValue("child")
			if child != "" {
				if child == "local" {
					fail(w, engine.ErrDenied)
					return
				}
				// Only manage SSH terminals in this one-level tree.
				raw, e := rem.Request(r.Context(), http.MethodGet, path, nil)
				if e != nil {
					fail(w, e)
					return
				}
				var views []engine.NodeView
				if e = json.Unmarshal(raw, &views); e != nil {
					fail(w, e)
					return
				}
				found := false
				for _, n := range views {
					if n.Name == child && (n.IsNativeSSH() || n.Mode == "callback_terminal") {
						found = true
						break
					}
				}
				if !found {
					fail(w, engine.ErrNotFound)
					return
				}
				path += "/" + url.PathEscape(child)
			}
			if r.Method == http.MethodPost || r.Method == http.MethodPatch {
				var v engine.NodeCreate
				if e := decode(w, r, &v); e != nil {
					fail(w, e)
					return
				}
				if v.Mode != "ssh" && v.Mode != "reliable_ssh" && !(r.Method == http.MethodPatch && v.Mode == "callback_terminal") {
					fail(w, errors.New("网关下仅支持添加 SSH 终端"))
					return
				}
				if v.Token != "" || v.URL != "" {
					fail(w, errors.New("终端不需要网关令牌或地址"))
					return
				}
				raw, e := json.Marshal(v)
				if e != nil {
					fail(w, e)
					return
				}
				body = bytes.NewReader(raw)
			}
		}
		raw, err := rem.Request(r.Context(), r.Method, path, body)
		if err != nil {
			fail(w, err)
			return
		}
		if n, e := s.Store.Node(r.PathValue("name")); e == nil {
			if views, e := readGatewayDirectory(r.Context(), s.Store, n); e == nil {
				b, _ := json.Marshal(views)
				_, _ = s.Store.DB.Exec("INSERT INTO topology_cache(gateway,views,created) VALUES(?,?,?) ON CONFLICT(gateway) DO UPDATE SET views=excluded.views,created=excluded.created", n.Name, string(b), n.Created)
			}
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(raw)
	}
	for _, pattern := range []string{
		"GET /api/v1/nodes/{name}/children",
		"POST /api/v1/nodes/{name}/children",
		"PATCH /api/v1/nodes/{name}/children/{child}",
		"DELETE /api/v1/nodes/{name}/children/{child}",
	} {
		mux.HandleFunc(pattern, s.auth(handler))
	}
}

func (s Server) registerNodes(mux *http.ServeMux) {
	s.registerGatewayChildren(mux)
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
		ctx, cancel := context.WithTimeout(r.Context(), 3500*time.Millisecond)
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
			Mode string `json:"mode"`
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
					fail(w, errors.New("网关未返回本机遥测"))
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

func NewScopedMCPHandler(store *engine.Store, baseURL string) http.Handler {
	mux := http.NewServeMux()
	registerDeviceLinkIngress(mux, store)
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
		return StoreMCP(store, p, LocalWithBase(store, p, baseURL))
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
