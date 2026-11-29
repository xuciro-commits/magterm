package gateway

import (
	"context"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"quickrun/internal/engine"
	"quickrun/internal/tunnel"
)

//go:embed web/*
var assets embed.FS

type Server struct {
	Store      *engine.Store
	AdminToken string
	BaseURL    string
	Tunnels    *tunnel.Manager
}

func write(w http.ResponseWriter, code int, value any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(value)
}
func fail(w http.ResponseWriter, err error) {
	status := http.StatusBadRequest
	switch {
	case errors.Is(err, engine.ErrDenied):
		status = 403
	case errors.Is(err, engine.ErrNotFound):
		status = 404
	case errors.Is(err, engine.ErrCapacity):
		status = 429
	}
	write(w, status, map[string]string{"error": err.Error()})
}
func decode(w http.ResponseWriter, r *http.Request, out any) error {
	d := json.NewDecoder(http.MaxBytesReader(w, r.Body, 256<<10))
	d.DisallowUnknownFields()
	if err := d.Decode(out); err != nil {
		return err
	}
	var extra any
	if err := d.Decode(&extra); err != io.EOF {
		return errors.New("请求必须包含一个 JSON 对象")
	}
	return nil
}
func respond(w http.ResponseWriter, value any, err error) {
	if err != nil {
		fail(w, err)
		return
	}
	write(w, 200, value)
}

func (s Server) principal(r *http.Request) (engine.Principal, error) {
	token, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	if !ok {
		return engine.Principal{}, engine.ErrDenied
	}
	return s.Store.Auth(token, s.AdminToken)
}
func (s Server) auth(next func(http.ResponseWriter, *http.Request, engine.Principal)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		p, err := s.principal(r)
		if err != nil {
			write(w, 401, map[string]string{"error": "请先登录或提供有效令牌"})
			return
		}
		next(w, r, p)
	}
}

func (s Server) Handler() http.Handler {
	mux := http.NewServeMux()
	web, _ := fs.Sub(assets, "web")
	static := http.FileServer(http.FS(web))
	mux.Handle("GET /{$}", static)
	mux.Handle("GET /style.css", static)
	mux.Handle("GET /app.js", static)
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) {
		write(w, 200, map[string]string{"status": "ok", "version": engine.Version})
	})
	mux.HandleFunc("GET /api/v1/me", s.auth(func(w http.ResponseWriter, r *http.Request, p engine.Principal) {
		write(w, 200, map[string]any{"name": p.Name, "admin": p.Admin, "workspace": p.Workspace})
	}))
	mux.HandleFunc("GET /api/v1/workspaces", s.auth(func(w http.ResponseWriter, r *http.Request, p engine.Principal) {
		v, e := s.Store.Workspaces(p)
		respond(w, v, e)
	}))
	mux.HandleFunc("POST /api/v1/workspaces", s.auth(func(w http.ResponseWriter, r *http.Request, p engine.Principal) {
		var v engine.Workspace
		if e := decode(w, r, &v); e != nil {
			fail(w, e)
			return
		}
		v, e := s.Store.AddWorkspace(p, v)
		respond(w, v, e)
	}))
	mux.HandleFunc("GET /api/v1/clients", s.auth(func(w http.ResponseWriter, r *http.Request, p engine.Principal) {
		v, e := s.Store.Clients(p)
		respond(w, v, e)
	}))
	mux.HandleFunc("POST /api/v1/clients", s.auth(func(w http.ResponseWriter, r *http.Request, p engine.Principal) {
		var v struct {
			Name      string `json:"name"`
			Workspace string `json:"workspace"`
		}
		if e := decode(w, r, &v); e != nil {
			fail(w, e)
			return
		}
		t, e := s.Store.NewClient(p, v.Name, v.Workspace)
		respond(w, map[string]string{"token": t}, e)
	}))
	mux.HandleFunc("POST /api/v1/clients/{name}/revoke", s.auth(func(w http.ResponseWriter, r *http.Request, p engine.Principal) {
		var e error
		if s.Tunnels != nil {
			e = s.Tunnels.Revoke(p, r.PathValue("name"))
		} else {
			e = s.Store.Revoke(p, r.PathValue("name"))
		}
		respond(w, map[string]bool{"revoked": e == nil}, e)
	}))
	mux.HandleFunc("PATCH /api/v1/clients/{name}", s.auth(func(w http.ResponseWriter, r *http.Request, p engine.Principal) {
		var v struct {
			Label     string `json:"label"`
			Workspace string `json:"workspace"`
		}
		if e := decode(w, r, &v); e != nil {
			fail(w, e)
			return
		}
		var e error
		if s.Tunnels != nil {
			e = s.Tunnels.Edit(p, r.PathValue("name"), v.Label, v.Workspace)
		} else {
			e = s.Store.EditClient(p, r.PathValue("name"), v.Label, v.Workspace)
		}
		respond(w, map[string]bool{"updated": e == nil}, e)
	}))
	mux.HandleFunc("DELETE /api/v1/clients/{name}", s.auth(func(w http.ResponseWriter, r *http.Request, p engine.Principal) {
		name := r.PathValue("name")
		var e error
		if s.Tunnels != nil {
			e = s.Tunnels.Delete(p, name)
		} else {
			e = s.Store.Revoke(p, name)
			if e == nil {
				e = s.Store.ArchiveClient(p, name)
			}
		}
		respond(w, map[string]bool{"deleted": e == nil}, e)
	}))
	s.registerTunnels(mux)
	s.registerLocalClients(mux)
	mux.HandleFunc("GET /api/v1/jobs", s.auth(func(w http.ResponseWriter, r *http.Request, p engine.Principal) {
		v, e := s.Store.Jobs(p)
		respond(w, v, e)
	}))
	mux.HandleFunc("POST /api/v1/jobs", s.auth(func(w http.ResponseWriter, r *http.Request, p engine.Principal) {
		var v engine.Spec
		if e := decode(w, r, &v); e != nil {
			fail(w, e)
			return
		}
		j, e := s.Store.Start(p, v)
		respond(w, j, e)
	}))
	mux.HandleFunc("GET /api/v1/jobs/{id}", s.auth(func(w http.ResponseWriter, r *http.Request, p engine.Principal) {
		v, e := s.Store.Job(p, r.PathValue("id"))
		respond(w, v, e)
	}))
	mux.HandleFunc("POST /api/v1/jobs/{id}/stop", s.auth(func(w http.ResponseWriter, r *http.Request, p engine.Principal) {
		v, e := s.Store.Cancel(p, r.PathValue("id"))
		respond(w, v, e)
	}))
	mux.HandleFunc("GET /api/v1/jobs/{id}/logs", s.auth(func(w http.ResponseWriter, r *http.Request, p engine.Principal) {
		offset, e := strconv.ParseInt(r.URL.Query().Get("offset"), 10, 64)
		tail := r.URL.Query().Get("offset") == ""
		if e != nil && !tail {
			fail(w, e)
			return
		}
		v, e := s.Store.Log(p, r.PathValue("id"), offset, tail)
		respond(w, v, e)
	}))
	mux.HandleFunc("POST /api/v1/tools/{name}", s.auth(func(w http.ResponseWriter, r *http.Request, p engine.Principal) {
		var raw json.RawMessage
		if e := decode(w, r, &raw); e != nil {
			fail(w, e)
			return
		}
		v, e := Local(s.Store, p)(r.Context(), r.PathValue("name"), raw)
		respond(w, v, e)
	}))
	// Stateless transport binds every request to its verified current principal,
	// avoiding reuse of another client's session or stale permissions.
	mcpHTTP := mcp.NewStreamableHTTPHandler(func(r *http.Request) *mcp.Server {
		p, e := s.principal(r)
		if e != nil {
			return nil
		}
		return NewMCP(Local(s.Store, p))
	}, &mcp.StreamableHTTPOptions{Stateless: true, JSONResponse: true, MaxRequestBodyBytes: 256 << 10})
	mux.Handle("/mcp", s.auth(func(w http.ResponseWriter, r *http.Request, p engine.Principal) { mcpHTTP.ServeHTTP(w, r) }))
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		host, _, e := net.SplitHostPort(r.Host)
		if e != nil {
			host = r.Host
		}
		if host != "127.0.0.1" && host != "localhost" && host != "::1" && host != "[::1]" {
			http.Error(w, "无效的本机地址", 403)
			return
		}
		if origin := r.Header.Get("Origin"); origin != "" && origin != "http://"+r.Host {
			http.Error(w, "已拒绝跨源请求", 403)
			return
		}
		if r.Header.Get("Sec-Fetch-Site") == "cross-site" {
			http.Error(w, "已拒绝跨站请求", 403)
			return
		}
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Content-Security-Policy", "default-src 'self'; script-src 'self'; style-src 'self'; connect-src 'self'; frame-ancestors 'none'; base-uri 'none'; form-action 'self'")
		mux.ServeHTTP(w, r)
	})
}

type Remote struct {
	Base, Token string
	HTTP        *http.Client
}

func NewRemote(base, token string) Remote {
	return Remote{strings.TrimRight(base, "/"), token, &http.Client{Timeout: 35 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}}
}
func (r Remote) Request(ctx context.Context, method, path string, body io.Reader) (json.RawMessage, error) {
	req, e := http.NewRequestWithContext(ctx, method, r.Base+path, body)
	if e != nil {
		return nil, e
	}
	req.Header.Set("Authorization", "Bearer "+r.Token)
	req.Header.Set("Content-Type", "application/json")
	resp, e := r.HTTP.Do(req)
	if e != nil {
		return nil, fmt.Errorf("服务不可用：%w", e)
	}
	defer resp.Body.Close()
	raw, e := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if e != nil {
		return nil, e
	}
	if resp.StatusCode/100 != 2 {
		var v map[string]string
		_ = json.Unmarshal(raw, &v)
		return nil, fmt.Errorf("HTTP %d: %s", resp.StatusCode, v["error"])
	}
	return raw, nil
}
func (r Remote) Dispatch(ctx context.Context, name string, raw json.RawMessage) (any, error) {
	data, e := r.Request(ctx, "POST", "/api/v1/tools/"+name, strings.NewReader(string(raw)))
	if e != nil {
		return nil, e
	}
	if name == "run" {
		var v RunResult
		e = json.Unmarshal(data, &v)
		return v, e
	}
	var v any
	e = json.Unmarshal(data, &v)
	return v, e
}
