package gateway

import (
	"bytes"
	"context"
	"embed"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/http"
	"net/http/httptrace"
	"net/url"
	"strconv"
	"strings"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"magterm/internal/engine"
	"magterm/internal/mcp"
	"magterm/internal/pluginrt"
	"magterm/internal/tunnel"
)

//go:embed web/* web/icons/*
var assets embed.FS

func DesktopChromeScript() string {
	css, _ := assets.ReadFile("web/desktop.css")
	bird, _ := assets.ReadFile("web/favicon.svg")
	css = append(css, []byte(".native-desktop .brand .bird-mark{display:block;width:20px;height:20px;background:currentColor;mask:url(data:image/svg+xml;base64,"+base64.StdEncoding.EncodeToString(bird)+") center/contain no-repeat;-webkit-mask:url(data:image/svg+xml;base64,"+base64.StdEncoding.EncodeToString(bird)+") center/contain no-repeat;}")...)
	encoded, _ := json.Marshal(string(css))
	drag, _ := assets.ReadFile("web/desktop-drag.js")
	return `(()=>{document.documentElement.classList.add("native-desktop");const style=document.createElement("style");style.textContent=` + string(encoded) + `;document.head.append(style);const old=document.querySelector(".brand > svg");if(old){const mark=document.createElement("span");mark.className="bird-mark";mark.setAttribute("aria-hidden","true");old.replaceWith(mark);}})();` + "\n" + string(drag)
}

type Server struct {
	Store              *engine.Store
	WiringHomeOverride string
	AdminToken         string
	BaseURL            string
	Tunnels            *tunnel.Manager
	AllowRemote        bool
	ScopedMCPPort      int
	Browser            *BrowserConsole
	EmbeddedRelay      *EmbeddedRelay
	MCPIngress         *MCPIngressManager
	Updater            *UpdateManager
	Previews           *PortPreviews
	Pairing            *NearbyPairing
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
	case errors.Is(err, engine.ErrCapacity), errors.Is(err, engine.ErrAXRateLimited), errors.Is(err, engine.ErrMemoRateLimited):
		status = 429
	}
	v := map[string]string{"error": err.Error()}
	if e := engine.ErrorEffect(err); e != "" {
		v["effect"] = string(e)
	}
	write(w, status, v)
}

func decodeBytes(raw []byte, out any) error {
	d := json.NewDecoder(bytes.NewReader(raw))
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

func decode(w http.ResponseWriter, r *http.Request, out any) error {
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 4<<20))
	if err != nil {
		return err
	}
	return decodeBytes(raw, out)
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

func allowedHost(host string, allowRemote bool) bool {
	if host == "127.0.0.1" || host == "localhost" || host == "::1" || host == "[::1]" {
		return true
	}
	if !allowRemote {
		return false
	}
	if ip := net.ParseIP(host); ip != nil {
		return true
	}
	return strings.HasSuffix(host, ".ts.net") || strings.HasSuffix(host, ".local")
}

func buildStreamChunk(j engine.Job, sl engine.StreamSlice, encoding string) engine.StreamChunk {
	toUTF8 := func(b []byte) string {
		if len(b) == 0 {
			return ""
		}
		if utf8.Valid(b) {
			return string(b)
		}
		return strings.ToValidUTF8(string(b), "\ufffd")
	}
	ch := engine.StreamChunk{
		Job:         j,
		StdoutBytes: len(sl.Stdout),
		StderrBytes: len(sl.Stderr),
		Cursor:      sl.Cursor,
		NextCursor:  sl.NextCursor,
		Offset:      sl.NextCursor,
		More:        sl.More,
	}
	if strings.EqualFold(encoding, "base64") {
		if len(sl.Stdout) > 0 {
			ch.StdoutBase64 = base64.StdEncoding.EncodeToString(sl.Stdout)
		}
		if len(sl.Stderr) > 0 {
			ch.StderrBase64 = base64.StdEncoding.EncodeToString(sl.Stderr)
		}
	} else {
		ch.Stdout = toUTF8(sl.Stdout)
		ch.Stderr = toUTF8(sl.Stderr)
		ch.Text = toUTF8(sl.Merged)
	}
	return ch
}

func (s Server) Handler() http.Handler {
	mux := http.NewServeMux()
	s.registerRelayMesh(mux)
	s.registerNearby(mux)
	s.registerPortForward(mux)
	s.registerTopologyRoutes(mux)
	s.registerTerminalSettings(mux)
	s.registerMCPIngressRoutes(mux)
	s.registerWallRoutes(mux)
	web, _ := fs.Sub(assets, "web")
	static := http.FileServer(http.FS(web))
	mux.Handle("GET /{$}", static)
	mux.Handle("GET /style.css", static)
	mux.Handle("GET /app.js", static)
	mux.Handle("GET /kernel.js", static)
	mux.Handle("GET /modules/", static)
	mux.Handle("GET /favicon.svg", static)
	mux.Handle("GET /icons/", static)
	pluginrt.Mount(mux, s.Store, func(next http.HandlerFunc) http.HandlerFunc {
		return s.auth(func(w http.ResponseWriter, r *http.Request, p engine.Principal) {
			if !p.Admin {
				fail(w, engine.ErrDenied)
				return
			}
			next(w, r)
		})
	})
	if s.Browser != nil {
		mux.HandleFunc("GET /api/v1/web-console", s.auth(func(w http.ResponseWriter, r *http.Request, p engine.Principal) {
			if !p.Admin {
				fail(w, engine.ErrDenied)
				return
			}
			write(w, 200, s.Browser.Status())
		}))
		mux.HandleFunc("PUT /api/v1/web-console", s.auth(func(w http.ResponseWriter, r *http.Request, p engine.Principal) {
			if !p.Admin {
				fail(w, engine.ErrDenied)
				return
			}
			var input struct {
				Enabled *bool `json:"enabled"`
			}
			if err := decode(w, r, &input); err != nil {
				fail(w, err)
				return
			}
			if input.Enabled == nil {
				fail(w, errors.New("缺少 enabled"))
				return
			}
			status, err := s.Browser.SetEnabled(*input.Enabled)
			respond(w, status, err)
		}))
	}
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) {
		write(w, 200, map[string]string{"status": "ok", "version": engine.Version, "protocol_version": ProtocolVersion, "catalog_hash": ProtocolCatalogHash(), "primitive_schema_hash": PrimitiveSchemaHash(), "dynamic_catalog_hash": DiscoveryContractHash()})
	})

	mux.HandleFunc("GET /api/v1/me", s.auth(func(w http.ResponseWriter, r *http.Request, p engine.Principal) {
		scopedPort := s.ScopedMCPPort
		if scopedPort <= 0 {
			scopedPort = engine.DefaultScopedMCPPort
		}
		write(w, 200, map[string]any{
			"name":            p.Name,
			"admin":           p.Admin,
			"workspace":       p.Workspace,
			"grants":          p.Grants,
			"version":         engine.Version,
			"shell":           engine.UserShell(),
			"allow_remote":    s.AllowRemote,
			"scoped_mcp_port": scopedPort,
			"wall_signboard":  BuildWallSignboard(s.Store, p),
		})
	}))

	mux.HandleFunc("POST /api/v1/env/refresh", s.auth(func(w http.ResponseWriter, r *http.Request, p engine.Principal) {
		if !p.Admin {
			fail(w, engine.ErrDenied)
			return
		}
		env := engine.RefreshLoginEnv()
		write(w, 200, map[string]any{"refreshed": true, "vars": len(env), "shell": engine.UserShell()})
	}))

	mux.HandleFunc("GET /api/v1/workspaces", s.auth(func(w http.ResponseWriter, r *http.Request, p engine.Principal) {
		node := r.URL.Query().Get("node")
		if s.proxyNodeHTTP(w, r, p, node, "/api/v1/workspaces") {
			return
		}
		if sshNode, err := s.nativeSSHNode(p, node); err != nil {
			fail(w, err)
			return
		} else if sshNode != nil {
			_, _, _, rHome, _ := s.Store.Mux.Snapshot(sshNode.Name)
			write(w, 200, sshNode.RemoteWorkspaces(rHome))
			return
		}
		v, e := s.Store.Workspaces(p)
		respond(w, v, e)
	}))
	mux.HandleFunc("POST /api/v1/workspaces", s.auth(func(w http.ResponseWriter, r *http.Request, p engine.Principal) {
		node := r.URL.Query().Get("node")
		if s.proxyNodeHTTP(w, r, p, node, "/api/v1/workspaces") {
			return
		}
		var v engine.Workspace
		if e := decode(w, r, &v); e != nil {
			fail(w, e)
			return
		}
		if sshNode, err := s.nativeSSHNode(p, node); err != nil {
			fail(w, err)
			return
		} else if sshNode != nil {
			updated, uErr := s.Store.UpdateNode(p, sshNode.Name, engine.NodeCreate{
				Name:        sshNode.Name,
				Label:       sshNode.Label,
				Mode:        sshNode.Mode,
				SSHTarget:   sshNode.SSHTarget,
				SSHPort:     sshNode.SSHPort,
				SSHIdentity: sshNode.SSHIdentity,
				SSHConfig:   sshNode.SSHConfig,
				DefaultCwd:  v.Root,
				Tags:        sshNode.Tags,
			})
			if uErr != nil {
				fail(w, uErr)
				return
			}
			write(w, 200, updated.RemoteWorkspaces("")[0])
			return
		}
		out, e := s.Store.AddWorkspace(p, v)
		respond(w, out, e)
	}))
	mux.HandleFunc("PATCH /api/v1/workspaces/{name}", s.auth(func(w http.ResponseWriter, r *http.Request, p engine.Principal) {
		node := r.URL.Query().Get("node")
		if s.proxyNodeHTTP(w, r, p, node, "/api/v1/workspaces/"+url.PathEscape(r.PathValue("name"))) {
			return
		}
		var v engine.Workspace
		if e := decode(w, r, &v); e != nil {
			fail(w, e)
			return
		}
		if sshNode, err := s.nativeSSHNode(p, node); err != nil {
			fail(w, err)
			return
		} else if sshNode != nil {
			updated, uErr := s.Store.UpdateNode(p, sshNode.Name, engine.NodeCreate{
				Name:        sshNode.Name,
				Label:       sshNode.Label,
				Mode:        sshNode.Mode,
				SSHTarget:   sshNode.SSHTarget,
				SSHPort:     sshNode.SSHPort,
				SSHIdentity: sshNode.SSHIdentity,
				SSHConfig:   sshNode.SSHConfig,
				DefaultCwd:  v.Root,
				Tags:        sshNode.Tags,
			})
			if uErr != nil {
				fail(w, uErr)
				return
			}
			write(w, 200, updated.RemoteWorkspaces("")[0])
			return
		}
		out, e := s.Store.UpdateWorkspace(p, r.PathValue("name"), v)
		respond(w, out, e)
	}))
	mux.HandleFunc("DELETE /api/v1/workspaces/{name}", s.auth(func(w http.ResponseWriter, r *http.Request, p engine.Principal) {
		node := r.URL.Query().Get("node")
		if s.proxyNodeHTTP(w, r, p, node, "/api/v1/workspaces/"+url.PathEscape(r.PathValue("name"))) {
			return
		}
		e := s.Store.DeleteWorkspace(p, r.PathValue("name"))
		respond(w, map[string]bool{"deleted": e == nil}, e)
	}))

	mux.HandleFunc("GET /api/v1/clients", s.auth(func(w http.ResponseWriter, r *http.Request, p engine.Principal) {
		v, e := s.Store.Clients(p)
		respond(w, v, e)
	}))
	mux.HandleFunc("POST /api/v1/clients", s.auth(func(w http.ResponseWriter, r *http.Request, p engine.Principal) {
		var v struct {
			Name      string               `json:"name"`
			Workspace string               `json:"workspace"`
			Grants    *engine.ClientGrants `json:"grants,omitempty"`
			AutoGrant bool                 `json:"auto_grant,omitempty"`
		}
		if e := decode(w, r, &v); e != nil {
			fail(w, e)
			return
		}
		grants := engine.DefaultClientGrants()
		if v.Grants != nil {
			grants = *v.Grants
		}
		t, e := s.Store.NewClientWithGrants(p, v.Name, v.Workspace, grants)
		if e == nil && v.AutoGrant {
			autoGrantDefaultCapabilities(s.Store, v.Name)
		}
		if e == nil && s.MCPIngress != nil {
			s.MCPIngress.Reconcile()
		}
		respond(w, map[string]string{"token": t}, e)
	}))
	mux.HandleFunc("POST /api/v1/clients/{name}/revoke", s.auth(func(w http.ResponseWriter, r *http.Request, p engine.Principal) {
		name := r.PathValue("name")
		var prevLocal *engine.LocalClient
		if ls, err := s.Store.LocalClients(p); err == nil {
			for i := range ls {
				if ls[i].Name == name {
					prevLocal = &ls[i]
					break
				}
			}
		}
		var e error
		if s.Tunnels != nil {
			e = s.Tunnels.Revoke(p, name)
		} else {
			e = s.Store.Revoke(p, name)
		}
		var outcomes []wiringOutcome
		if e == nil && prevLocal != nil {
			outcomes = s.unwireLocalAgent(*prevLocal)
		}
		if e == nil && s.MCPIngress != nil {
			s.MCPIngress.Reconcile()
		}
		respond(w, map[string]any{"revoked": e == nil, "wiring_outcomes": outcomes}, e)
	}))
	mux.HandleFunc("PATCH /api/v1/clients/{name}", s.auth(func(w http.ResponseWriter, r *http.Request, p engine.Principal) {
		name := r.PathValue("name")
		var prevLocal *engine.LocalClient
		if ls, err := s.Store.LocalClients(p); err == nil {
			for i := range ls {
				if ls[i].Name == name {
					prevLocal = &ls[i]
					break
				}
			}
		}
		var v struct {
			Label     string               `json:"label"`
			Workspace string               `json:"workspace"`
			Grants    *engine.ClientGrants `json:"grants,omitempty"`
		}
		if e := decode(w, r, &v); e != nil {
			fail(w, e)
			return
		}
		var e error
		if s.Tunnels != nil {
			e = s.Tunnels.EditWithGrants(p, name, v.Label, v.Workspace, v.Grants)
		} else {
			e = s.Store.EditClientWithGrants(p, name, v.Label, v.Workspace, v.Grants)
		}
		var outcomes []wiringOutcome
		_ = prevLocal
		if e == nil && s.MCPIngress != nil {
			s.MCPIngress.Reconcile()
		}
		respond(w, map[string]any{"updated": e == nil, "wiring_outcomes": outcomes}, e)
	}))
	mux.HandleFunc("DELETE /api/v1/clients/{name}", s.auth(func(w http.ResponseWriter, r *http.Request, p engine.Principal) {
		name := r.PathValue("name")
		var prevLocal *engine.LocalClient
		if ls, err := s.Store.LocalClients(p); err == nil {
			for i := range ls {
				if ls[i].Name == name {
					prevLocal = &ls[i]
					break
				}
			}
		}
		var e error
		var outcomes []wiringOutcome
		if prevLocal != nil {
			e = s.Store.Revoke(p, name)
			if e == nil {
				outcomes = s.unwireLocalAgent(*prevLocal)
				if len(outcomes) > 0 && !wiringAll(outcomes, "restored") && r.URL.Query().Get("retain_config") != "true" {
					write(w, 200, map[string]any{"deleted": false, "revoked": true, "wiring_outcomes": outcomes})
					return
				}
				e = s.Store.ArchiveClient(p, name)
			}
		} else if s.Tunnels != nil {
			e = s.Tunnels.Delete(p, name)
		} else {
			e = s.Store.Revoke(p, name)
			if e == nil {
				e = s.Store.ArchiveClient(p, name)
			}
		}
		if e == nil && s.MCPIngress != nil {
			s.MCPIngress.Reconcile()
		}
		respond(w, map[string]any{"deleted": e == nil, "wiring_outcomes": outcomes}, e)
	}))

	s.registerTunnels(mux)
	s.registerMCPObservation(mux)
	s.registerCapabilities(mux)
	s.registerSkills(mux)
	s.registerMCPServers(mux)
	s.registerMCPOAuth(mux)
	s.registerConnectionEvents(mux)
	s.registerLocalClients(mux)
	s.registerUpdateRoutes(mux)
	s.registerNodes(mux)
	s.registerDesktop(mux)
	s.registerHumanGate(mux)
	s.registerCollabAdminRoutes(mux)
	s.registerMemoRoutes(mux)
	s.registerIssueRoutes(mux)
	s.registerAXRoutes(mux)
	s.registerMobileRemoteAdminRoutes(mux)
	mountMobileCompanionRoutes(mux, s.Store, s.BaseURL)
	mountShortJoinHTTPRoutes(mux, s.Store.Dir, "", "/m")

	mux.HandleFunc("GET /api/v1/sessions", s.auth(func(w http.ResponseWriter, r *http.Request, p engine.Principal) {
		node := r.URL.Query().Get("node")
		if s.proxyNodeHTTP(w, r, p, node, "/api/v1/sessions") {
			return
		}
		filter := strings.TrimSpace(node)
		if filter == "" {
			filter = "local"
		}
		v, e := s.Store.SessionsByNode(p, filter)
		respond(w, v, e)
	}))
	mux.HandleFunc("POST /api/v1/sessions", s.auth(s.startTaskHTTP(true)))

	mux.HandleFunc("GET /api/v1/jobs", s.auth(func(w http.ResponseWriter, r *http.Request, p engine.Principal) {
		node := r.URL.Query().Get("node")
		if s.proxyNodeHTTP(w, r, p, node, "/api/v1/jobs") {
			return
		}
		filter := strings.TrimSpace(node)
		if filter == "" {
			filter = "local"
		}
		v, e := s.Store.Tasks(p, engine.TaskQuery{Node: filter, Limit: 200})
		respond(w, v, e)
	}))
	mux.HandleFunc("POST /api/v1/jobs", s.auth(s.startTaskHTTP(false)))

	mux.HandleFunc("GET /api/v1/jobs/{id}", s.auth(func(w http.ResponseWriter, r *http.Request, p engine.Principal) {
		if s.rpcJobHTTP(w, r, p, "detail") {
			return
		}
		node := r.URL.Query().Get("node")
		if s.proxyNodeHTTP(w, r, p, node, "/api/v1/jobs/"+url.PathEscape(r.PathValue("id"))) {
			return
		}
		v, e := s.Store.Task(p, r.PathValue("id"), strings.TrimSpace(node))
		respond(w, v, e)
	}))
	mux.HandleFunc("POST /api/v1/jobs/{id}/stop", s.auth(func(w http.ResponseWriter, r *http.Request, p engine.Principal) {
		if s.rpcJobHTTP(w, r, p, "stop") {
			return
		}
		node := r.URL.Query().Get("node")
		if s.proxyNodeHTTP(w, r, p, node, "/api/v1/jobs/"+url.PathEscape(r.PathValue("id"))+"/stop") {
			return
		}
		v, e := s.Store.CancelTask(p, r.PathValue("id"), strings.TrimSpace(node))
		respond(w, v, e)
	}))
	mux.HandleFunc("GET /api/v1/jobs/{id}/result", s.auth(func(w http.ResponseWriter, r *http.Request, p engine.Principal) {
		if !s.rpcJobHTTP(w, r, p, "result") {
			fail(w, engine.ErrNotFound)
		}
	}))
	mux.HandleFunc("GET /api/v1/jobs/{id}/logs", s.auth(func(w http.ResponseWriter, r *http.Request, p engine.Principal) {
		node := r.URL.Query().Get("node")
		if !isLocalNode(node) {
			if sshNode, _ := s.nativeSSHNode(p, node); sshNode == nil {
				q := r.URL.Query()
				q.Del("node")
				qs := q.Encode()
				path := "/api/v1/jobs/" + url.PathEscape(r.PathValue("id")) + "/logs"
				if qs != "" {
					path += "?" + qs
				}
				s.proxyNodeHTTP(w, r, p, node, path)
				return
			}
		}
		rawOffset := r.URL.Query().Get("offset")
		if rawOffset == "" {
			rawOffset = r.URL.Query().Get("cursor")
		}
		cursor := int64(-1)
		if rawOffset != "" {
			parsed, e := strconv.ParseInt(rawOffset, 10, 64)
			if e != nil {
				fail(w, e)
				return
			}
			cursor = parsed
		}
		waitMs, _ := strconv.Atoi(r.URL.Query().Get("wait_ms"))
		streamFilter := r.URL.Query().Get("stream")
		encoding := r.URL.Query().Get("encoding")
		j, sl, e := s.Store.WaitOutput(r.Context(), p, r.PathValue("id"), cursor, waitMs, 65536, streamFilter)
		if e != nil {
			fail(w, e)
			return
		}
		write(w, 200, buildStreamChunk(j, sl, encoding))
	}))

	mux.HandleFunc("GET /api/v1/jobs/{id}/events", s.auth(func(w http.ResponseWriter, r *http.Request, p engine.Principal) {
		id := r.PathValue("id")
		node := r.URL.Query().Get("node")
		if !isLocalNode(node) {
			if sshNode, err := s.nativeSSHNode(p, node); err != nil {
				fail(w, err)
				return
			} else if sshNode == nil {
				if !p.Admin {
					fail(w, engine.ErrDenied)
					return
				}
				q := r.URL.Query()
				q.Del("node")
				q.Set("wait_ms", "8000")
				rem, rErr := s.remoteForNode(p, node)
				if rErr != nil {
					fail(w, rErr)
					return
				}
				raw, rErr := rem.Request(r.Context(), http.MethodGet, "/api/v1/jobs/"+url.PathEscape(id)+"/logs?"+q.Encode(), nil)
				if rErr != nil {
					fail(w, rErr)
					return
				}
				w.Header().Set("Content-Type", "text/event-stream")
				w.Header().Set("Cache-Control", "no-cache")
				w.WriteHeader(200)
				_, _ = fmt.Fprintf(w, "data: %s\n\n", strings.TrimSpace(string(raw)))
				if fl, ok := w.(http.Flusher); ok {
					fl.Flush()
				}
				return
			}
		}

		flusher, ok := w.(http.Flusher)
		if !ok {
			fail(w, errors.New("当前连接不支持流式推送"))
			return
		}
		cursor := int64(0)
		if rawCur := r.URL.Query().Get("cursor"); rawCur != "" {
			if parsed, pErr := strconv.ParseInt(rawCur, 10, 64); pErr == nil {
				cursor = parsed
			}
		}
		streamFilter := r.URL.Query().Get("stream")
		encoding := r.URL.Query().Get("encoding")

		if _, err := s.Store.Job(p, id); err != nil {
			fail(w, err)
			return
		}

		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("Cache-Control", "no-cache")
		w.Header().Set("Connection", "keep-alive")
		w.Header().Set("X-Accel-Buffering", "no")
		w.WriteHeader(200)

		first := true
		for r.Context().Err() == nil {
			waitMs := MaxMCPYieldMs
			if first {
				waitMs = 0
			}
			j, sl, err := s.Store.WaitOutput(r.Context(), p, id, cursor, waitMs, 65536, streamFilter)
			if err != nil {
				return
			}
			hasBytes := sl.NextCursor > cursor || len(sl.Merged) > 0
			if first || hasBytes || !j.Active() {
				chunk := buildStreamChunk(j, sl, encoding)
				b, _ := json.Marshal(chunk)
				if _, wErr := fmt.Fprintf(w, "data: %s\n\n", string(b)); wErr != nil {
					return
				}
				flusher.Flush()
				cursor = sl.NextCursor
				first = false
				if !j.Active() && !sl.More {
					return
				}
			} else {
				if _, wErr := io.WriteString(w, ": keepalive\n\n"); wErr != nil {
					return
				}
				flusher.Flush()
			}
		}
	}))

	mux.HandleFunc("POST /api/v1/jobs/{id}/io", s.auth(func(w http.ResponseWriter, r *http.Request, p engine.Principal) {
		node := r.URL.Query().Get("node")
		if s.proxyNodeHTTP(w, r, p, node, "/api/v1/jobs/"+url.PathEscape(r.PathValue("id"))+"/io") {
			return
		}
		var req struct {
			Stdin       string `json:"stdin,omitempty"`
			StdinBase64 string `json:"stdin_base64,omitempty"`
			EOF         bool   `json:"eof,omitempty"`
			Signal      string `json:"signal,omitempty"`
			Cols        uint16 `json:"cols,omitempty"`
			Rows        uint16 `json:"rows,omitempty"`
			Cursor      *int64 `json:"cursor,omitempty"`
			Stream      string `json:"stream,omitempty"`
			Encoding    string `json:"encoding,omitempty"`
			WaitMs      int    `json:"wait_ms,omitempty"`
		}
		if e := decode(w, r, &req); e != nil {
			fail(w, e)
			return
		}
		id := r.PathValue("id")
		if req.Cols > 0 && req.Rows > 0 {
			if _, e := s.Store.ResizeSession(r.Context(), p, id, req.Cols, req.Rows); e != nil {
				fail(w, e)
				return
			}
		}
		if req.Stdin != "" || req.StdinBase64 != "" || req.EOF {
			var data []byte
			if req.StdinBase64 != "" {
				var dErr error
				data, dErr = base64.StdEncoding.DecodeString(req.StdinBase64)
				if dErr != nil {
					fail(w, errors.New("stdin_base64 无效"))
					return
				}
			} else if req.Stdin != "" {
				data = []byte(req.Stdin)
			}
			if e := s.Store.WriteInput(r.Context(), p, id, data, req.EOF); e != nil {
				fail(w, e)
				return
			}
		}
		if req.Signal != "" {
			if _, e := s.Store.SendSignal(r.Context(), p, id, req.Signal); e != nil {
				fail(w, e)
				return
			}
		}
		cursor := int64(-1)
		if req.Cursor != nil {
			cursor = *req.Cursor
		}
		j, sl, e := s.Store.WaitOutput(r.Context(), p, id, cursor, req.WaitMs, 65536, req.Stream)
		if e != nil {
			fail(w, e)
			return
		}
		write(w, 200, buildStreamChunk(j, sl, req.Encoding))
	}))

	mux.HandleFunc("POST /api/v1/tools/{name}", s.auth(func(w http.ResponseWriter, r *http.Request, p engine.Principal) {
		raw, e := io.ReadAll(http.MaxBytesReader(w, r.Body, 4<<20))
		if e != nil {
			fail(w, e)
			return
		}
		var check any
		if e := decodeBytes(raw, &check); e != nil {
			fail(w, e)
			return
		}
		base := s.BaseURL
		if base == "" {
			base = "http://" + r.Host
		}
		sessKey := r.Header.Get(workerSessionHeader)
		if sessKey == "" {
			sessKey = r.Header.Get("Mcp-Session-Id")
		}
		callCtx := engine.WithCollabSession(r.Context(), sessKey)
		if callMeta := decodeMCPCallMetaFromHTTP(r); len(callMeta) > 0 {
			callCtx = engine.WithCollabCallMeta(callCtx, callMeta)
		}
		serveWithCollabDeliveryReceipt(w, r.WithContext(callCtx), func(dw http.ResponseWriter, dr *http.Request) {
			dispatchStart := time.Now()
			v, e := LocalWithBase(s.Store, p, base)(dr.Context(), r.PathValue("name"), raw)
			dw.Header().Set(gatewayTimingHeader, strconv.FormatInt(time.Since(dispatchStart).Microseconds(), 10))
			if e == nil && !p.Admin {
				s.Store.MCP.Record(p.Name, "gateway/call", v.IsError)
			}
			respond(dw, v, e)
		})
	}))

	mux.HandleFunc("POST /api/v1/delegated-tools/{name}", s.auth(func(w http.ResponseWriter, r *http.Request, owner engine.Principal) {
		p, e := delegatedPrincipal(owner, r.Header.Get(delegatedActorHeader), r.Header.Get(delegatedPTYHeader), "local")
		if e != nil {
			fail(w, engine.WithEffect(e, engine.EffectNone))
			return
		}
		raw, e := io.ReadAll(http.MaxBytesReader(w, r.Body, 4<<20))
		if e != nil || !delegatedToolAllowed(r.PathValue("name"), raw) {
			fail(w, engine.WithEffect(engine.ErrDenied, engine.EffectNone))
			return
		}
		rep, e := LocalWithBase(s.Store, p, s.BaseURL)(r.Context(), r.PathValue("name"), raw)
		respond(w, rep, e)
	}))

	mcpHTTP := mcp.NewStreamableHTTPHandler(func(r *http.Request) *mcp.Server {
		p, e := s.principal(r)
		if e != nil {
			return nil
		}
		base := s.BaseURL
		if base == "" {
			base = "http://" + r.Host
		}
		sessKey := r.Header.Get("Mcp-Session-Id")
		if sessKey == "" {
			sessKey = r.Header.Get(workerSessionHeader)
		}
		hdrMeta := decodeMCPCallMetaFromHTTP(r)
		disp := LocalWithBase(s.Store, p, base)
		return StoreMCP(s.Store, p, func(ctx context.Context, tool string, raw json.RawMessage) (ToolReply, error) {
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
		MintSessionID:       func(*http.Request) string { return engine.MintStatelessMCPSessionID(s.Store.Dir) },
	})
	mux.Handle("/mcp", s.auth(func(w http.ResponseWriter, r *http.Request, p engine.Principal) {
		serveWithCollabDeliveryReceipt(w, r, mcpHTTP.ServeHTTP)
	}))

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		host, _, e := net.SplitHostPort(r.Host)
		if e != nil {
			host = r.Host
		}
		if !allowedHost(host, s.AllowRemote) {
			http.Error(w, "无效的本机或受信任节点地址", 403)
			return
		}
		if origin := r.Header.Get("Origin"); origin != "" && origin != "http://"+r.Host && origin != "https://"+r.Host {
			http.Error(w, "已拒绝跨源请求", 403)
			return
		}
		if r.Header.Get("Sec-Fetch-Site") == "cross-site" && !(r.Method == "GET" && r.URL.Path == oauthCallbackPath) {
			http.Error(w, "已拒绝跨站请求", 403)
			return
		}
		if s.Browser != nil && browserAsset(r.URL.Path) && r.Context().Value(browserRequestKey{}) != true && !strings.Contains(r.UserAgent(), "MagtermDesktop/1") {
			status := s.Browser.Status()
			if status.Enabled && r.URL.Path == "/" {
				http.Redirect(w, r, status.URL+"/", http.StatusTemporaryRedirect)
				return
			}
			w.Header().Set("Cache-Control", "no-store")
			http.Error(w, "Web 控制台当前未开启。请在 Magterm「扩展与系统 → 软件升级与环境」中打开允许浏览器访问，或在终端运行 magterm dashboard。", http.StatusServiceUnavailable)
			return
		}
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Content-Security-Policy", "default-src 'self'; script-src 'self'; style-src 'self' 'unsafe-inline'; img-src 'self' data:; connect-src 'self'; frame-ancestors 'none'; base-uri 'none'; form-action 'self'")
		mux.ServeHTTP(w, r)
	})
}

type Remote struct {
	Base, Token    string
	HTTP           *http.Client
	ExecutionActor string
	ExecutionPTY   bool
	WorkerSession  string
}

func NewRemote(base, token string) Remote {
	return Remote{
		Base:  strings.TrimRight(base, "/"),
		Token: token,
		HTTP:  &http.Client{Timeout: 35 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }},
	}
}

func (r Remote) Request(ctx context.Context, method, path string, body io.Reader) (json.RawMessage, error) {
	var connected atomic.Bool
	ctx = httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{GotConn: func(httptrace.GotConnInfo) { connected.Store(true) }})
	effect := func() engine.Effect {
		if method == http.MethodGet || method == http.MethodHead || !connected.Load() {
			return engine.EffectNone
		}
		return engine.EffectUnknown
	}
	req, e := http.NewRequestWithContext(ctx, method, r.Base+path, body)
	if e != nil {
		return nil, engine.WithEffect(e, engine.EffectNone)
	}
	req.Header.Set("Authorization", "Bearer "+r.Token)
	req.Header.Set("Content-Type", "application/json")
	if r.WorkerSession != "" {
		req.Header.Set(workerSessionHeader, r.WorkerSession)
	}
	if encMeta := encodeMCPCallMetaHeader(engine.CollabCallMetaFromContext(ctx)); encMeta != "" {
		req.Header.Set(mcpCallMetaHeader, encMeta)
	}
	if r.ExecutionActor != "" {
		req.Header.Set(delegatedActorHeader, r.ExecutionActor)
		pty := "0"
		if r.ExecutionPTY {
			pty = "1"
		}
		req.Header.Set(delegatedPTYHeader, pty)
	}
	req.GetBody = nil
	clock, _ := ctx.Value(httpTimingKey{}).(*HTTPCallClock)
	resp, e := r.HTTP.Do(req)
	if e != nil {
		return nil, engine.WithEffect(fmt.Errorf("服务不可用：%w", e), effect())
	}
	defer resp.Body.Close()
	if clock != nil {
		clock.receivedHeaders(resp.Header.Get(gatewayTimingHeader))
	}
	raw, e := io.ReadAll(io.LimitReader(resp.Body, (16<<20)+1))
	if clock != nil && e == nil {
		clock.mark(&clock.body)
	}
	if e != nil {
		return nil, engine.WithEffect(e, effect())
	}
	if len(raw) > 16<<20 {
		return nil, engine.WithEffect(errors.New("gateway response exceeds 16 MiB transport limit; use smaller pages or exact message retrieval"), effect())
	}
	if resp.StatusCode/100 != 2 {
		var v map[string]string
		_ = json.Unmarshal(raw, &v)
		ef := engine.Effect(v["effect"])
		if ef != engine.EffectNone && ef != engine.EffectUnknown {
			ef = effect()
		}
		return nil, engine.WithEffect(fmt.Errorf("HTTP %d: %s", resp.StatusCode, v["error"]), ef)
	}
	return raw, nil
}

func (r Remote) Dispatch(ctx context.Context, name string, raw json.RawMessage) (ToolReply, error) {
	return r.dispatchRoute(ctx, "", name, raw)
}
func (r Remote) dispatchRoute(ctx context.Context, child, name string, raw json.RawMessage) (ToolReply, error) {
	prefix := "/api/v1/"
	if r.ExecutionActor != "" {
		prefix += "delegated-"
	}
	path := prefix + "tools/" + name
	if child != "" {
		path = prefix + "routed-tools/" + url.PathEscape(child) + "/" + name
	}
	// Long live IO must not inherit the ordinary 35s remote timeout. A
	// constrained host carries its shorter slice budget through the same route.
	if liveInteractionCall(name, raw) && r.HTTP != nil && interactionTransport(raw) == 0 {
		hc := *r.HTTP
		hc.Timeout = 75 * time.Second
		r.HTTP = &hc
	}
	data, e := r.Request(ctx, "POST", path, bytes.NewReader(raw))
	if e != nil {
		return ToolReply{}, e
	}
	var v ToolReply
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	e = dec.Decode(&v)
	if e == nil && r.ExecutionActor != "" && v.Text == "" && v.Structured == nil {
		e = errors.New("远端不支持任务归属协议，请升级端点")
	}
	return v, engine.WithEffect(e, engine.EffectUnknown)
}

func writeRemoteJSON(w http.ResponseWriter, raw json.RawMessage) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(200)
	_, _ = w.Write(raw)
}

func (s Server) startTaskHTTP(session bool) func(http.ResponseWriter, *http.Request, engine.Principal) {
	path := "/api/v1/jobs"
	if session {
		path = "/api/v1/sessions"
	}
	return func(w http.ResponseWriter, r *http.Request, p engine.Principal) {
		qNode := strings.TrimSpace(r.URL.Query().Get("node"))
		if s.proxyNodeHTTP(w, r, p, qNode, path) {
			return
		}
		var v engine.Spec
		if e := decode(w, r, &v); e != nil {
			fail(w, e)
			return
		}
		if v.Node == "" && !isLocalNode(qNode) {
			v.Node = qNode
		}
		if !isLocalNode(qNode) && v.Node != qNode {
			fail(w, engine.ErrDenied)
			return
		}
		if !isLocalNode(v.Node) {
			if !p.AllowsNode(v.Node) {
				fail(w, engine.ErrDenied)
				return
			}
			n, e := s.Store.Node(v.Node)
			if e != nil {
				fail(w, e)
				return
			}
			if !n.IsNativeSSH() {
				if !p.IsOwner() {
					fail(w, engine.ErrDenied)
					return
				}
				rem, e := pinnedRemote(s.Store, n, 35*time.Second)
				if e != nil {
					fail(w, e)
					return
				}
				v.Node = ""
				b, e := json.Marshal(v)
				if e != nil {
					fail(w, e)
					return
				}
				raw, e := rem.Request(r.Context(), http.MethodPost, path, bytes.NewReader(b))
				if e != nil {
					fail(w, e)
					return
				}
				writeRemoteJSON(w, raw)
				return
			}
		}

		if session {
			j, sl, _, e := s.Store.SessionOpenWithIdempotency(r.Context(), p, v)
			if e != nil {
				fail(w, e)
				return
			}
			write(w, 200, buildStreamChunk(j, sl, "utf8"))
			return
		}
		j, _, e := s.Store.StartWithIdempotency(p, v)
		respond(w, j, e)
	}
}
