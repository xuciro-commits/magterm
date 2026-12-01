package gateway

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"sync"
	"time"

	"magterm/internal/engine"
)

// A route is a reference into the owning gateway's directory, never a copied
// SSH configuration. Only one gateway hop is supported.
func splitDeviceRoute(id string) (string, string, bool) {
	parent, child, ok := strings.Cut(id, "/")
	return parent, child, ok && engine.ValidDeviceRoute(id)
}

// topologyDirectory is the shared projection for the device UI, grants and
// MCP discovery. The gateway remains the sole owner of child configuration.
// A cached child is never considered online or used as execution authority.
type topologyDirectory struct {
	Devices         []engine.NodeView `json:"devices"`
	Routed          []engine.NodeView `json:"routed"`
	Errors          map[string]string `json:"errors"`
	RelayByNode     map[string]string `json:"relay_by_node"`
	ConfiguredRelay string            `json:"configured_relay,omitempty"`
}

func readGatewayDirectory(ctx context.Context, s *engine.Store, n engine.Node) ([]engine.NodeView, error) {
	rem, e := (Server{Store: s}).remoteForNode(engine.Admin, n.Name)
	if e != nil {
		return nil, e
	}
	raw, e := rem.Request(ctx, "GET", "/api/v1/nodes", nil)
	if e != nil {
		return nil, e
	}
	var views []engine.NodeView
	if e = json.Unmarshal(raw, &views); e != nil {
		return nil, e
	}
	out := []engine.NodeView{}
	for _, v := range views {
		if v.IsLocal || !(v.IsNativeSSH() || v.Mode == "callback_terminal") {
			continue
		}
		route := n.Name + "/" + v.Name
		if !engine.ValidDeviceRoute(route) {
			continue
		}
		v.Name = route
		v.Label = n.Label + " / " + v.Label
		// Do not duplicate or disclose the owning gateway's credentials/paths.
		v.URL = ""
		v.SSHTarget = ""
		v.SSHIdentity = ""
		v.SSHConfig = ""
		v.DefaultCwd = ""
		v.Workspaces = nil
		out = append(out, v)
	}
	return out, nil
}
func routedDirectory(ctx context.Context, s *engine.Store, p engine.Principal) ([]engine.NodeView, map[string]string) {
	list, e := s.Nodes()
	out := []engine.NodeView{}
	errs := map[string]string{}
	if e != nil {
		return out, errs
	}
	var wg sync.WaitGroup
	var mu sync.Mutex
	for _, n := range list {
		if !n.IsGateway() {
			continue
		}
		eligible := p.AllowsNode(n.Name)
		for _, id := range p.Grants.AllowedNodes {
			if strings.HasPrefix(id, n.Name+"/") {
				eligible = true
				break
			}
		}
		if !eligible {
			continue
		}
		wg.Add(1)
		go func(n engine.Node) {
			defer wg.Done()
			c, cancel := context.WithTimeout(ctx, 4*time.Second)
			defer cancel()
			views, e := readGatewayDirectory(c, s, n)
			if e == nil {
				// This is an offline display cache, never an authorization or routing source.
				raw, _ := json.Marshal(views)
				_, _ = s.DB.Exec("INSERT INTO topology_cache(gateway,views,created) VALUES(?,?,?) ON CONFLICT(gateway) DO UPDATE SET views=excluded.views,created=excluded.created WHERE topology_cache.created=excluded.created", n.Name, string(raw), n.Created)
			} else {
				var raw string
				if s.DB.QueryRow("SELECT views FROM topology_cache WHERE gateway=? AND created=?", n.Name, n.Created).Scan(&raw) == nil {
					_ = json.Unmarshal([]byte(raw), &views)
				}
				for i := range views {
					views[i].Online = false
					views[i].State = "offline"
					views[i].ConnState = "offline"
					views[i].Message = "上游网关不可达"
				}
			}
			mu.Lock()
			defer mu.Unlock()
			if e != nil && p.Admin {
				errs[n.Name] = "无法读取下属设备，显示最近目录"
			}
			for _, v := range views {
				if p.AllowsNode(v.Name) {
					pin, pe := childGrantPin(s, p, v.Name, n.Identity)
					if pe != nil || (pin != "" && pin != v.Identity) {
						continue
					}
					out = append(out, v)
				}
			}
		}(n)
	}
	wg.Wait()
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, errs
}
func routedViews(ctx context.Context, s *engine.Store, p engine.Principal) []engine.NodeView {
	views, _ := routedDirectory(ctx, s, p)
	return views
}
func (s Server) topology(ctx context.Context, p engine.Principal) (topologyDirectory, error) {
	var v topologyDirectory
	var e error
	var wg sync.WaitGroup
	wg.Add(1)
	go func() { defer wg.Done(); v.Routed, v.Errors = routedDirectory(ctx, s.Store, p) }()
	v.Devices, e = s.Store.FleetViews(ctx, p, s.BaseURL)
	wg.Wait()
	v.RelayByNode = map[string]string{}
	for _, n := range v.Devices {
		if rd, err := s.Store.RelayDevice(n.Name); err == nil && rd.Binding != "" {
			v.RelayByNode[n.Name] = rd.Address
		}
	}
	if p.Admin {
		v.ConfiguredRelay = s.relayAddress()
	}
	return v, e
}
func validRoutedArguments(args map[string]json.RawMessage) bool {
	for k := range args {
		if k != strings.ToLower(k) {
			return false
		}
		switch k {
		case "node", "capability", "operation", "arguments":
			return false
		}
	}
	return true
}

// A child grant does not grant the gateway's own shell. Never accept a
// caller-controlled second target or route a native capability call here.
func dispatchDeviceRoute(ctx context.Context, s *engine.Store, p engine.Principal, route, tool string, raw json.RawMessage) (ToolReply, error) {
	parent, child, ok := splitDeviceRoute(route)
	if !ok || !p.AllowsNode(route) {
		return ToolReply{}, engine.ErrDenied
	}
	n, e := s.Node(parent)
	if e != nil || !n.IsGateway() {
		return ToolReply{}, engine.ErrNotFound
	}
	if !p.Admin || p.Delegated {
		pin, e := childGrantPin(s, p, route, n.Identity)
		if e != nil {
			return ToolReply{}, e
		}
		remote, e := (Server{Store: s}).remoteForNode(engine.Admin, parent)
		if e != nil {
			return ToolReply{}, e
		}
		if pin == "" {
			views, e := readGatewayDirectory(ctx, s, n)
			if e != nil {
				return ToolReply{}, e
			}
			for _, v := range views {
				if v.Name == route {
					pin = v.Identity
					break
				}
			}
		}
		if pin == "" {
			return ToolReply{}, engine.ErrDenied
		}
		rep, e := dispatchDelegated(ctx, s, p, remote, route, child, pin, tool, raw)
		if e == nil {
			rep.Text = "route=" + route + "\n" + rep.Text
		}
		return rep, e
	}
	var args map[string]json.RawMessage
	if len(raw) > 0 && json.Unmarshal(raw, &args) != nil {
		return ToolReply{}, errors.New("无效执行参数")
	}
	if args == nil {
		args = map[string]json.RawMessage{}
	}
	if !validRoutedArguments(args) {
		return ToolReply{}, engine.ErrDenied
	}
	// Idempotency keys at the remote gateway are otherwise shared by its admin.
	if val := args["request_id"]; len(val) > 0 {
		var id string
		if json.Unmarshal(val, &id) != nil {
			return ToolReply{}, errors.New("无效 request_id")
		}
		if id != "" {
			h := sha256.Sum256([]byte(p.Name + "\x00" + route + "\x00" + id))
			args["request_id"], _ = json.Marshal(fmt.Sprintf("route-%x", h))
		}
	}
	payload, e := json.Marshal(args)
	if e != nil {
		return ToolReply{}, e
	}
	remote, e := (Server{Store: s}).remoteForNode(engine.Admin, parent)
	if e != nil {
		return ToolReply{}, e
	}
	data, e := remote.Request(ctx, "POST", "/api/v1/routed-tools/"+url.PathEscape(child)+"/"+tool, bytes.NewReader(payload))
	if e != nil {
		return ToolReply{}, e
	}
	var rep ToolReply
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	if e = dec.Decode(&rep); e != nil {
		return ToolReply{}, e
	}
	rep.Text = "route=" + route + "\n" + rep.Text
	return rep, nil
}
func (s Server) registerDeviceRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/v1/topology", s.auth(func(w http.ResponseWriter, r *http.Request, p engine.Principal) {
		v, e := s.topology(r.Context(), p)
		respond(w, v, e)
	}))

	// The selected gateway is the owner of the invitation, not a UI label.
	for _, pattern := range []string{"GET /api/v1/nodes/{name}/invites", "POST /api/v1/nodes/{name}/invites", "DELETE /api/v1/nodes/{name}/invites/{child}"} {
		mux.HandleFunc(pattern, s.auth(func(w http.ResponseWriter, r *http.Request, p engine.Principal) {
			rem, e := s.childGateway(p, r.PathValue("name"))
			if e != nil {
				fail(w, e)
				return
			}
			path := "/api/v1/device-invites"
			var body *bytes.Reader
			if r.Method == "POST" {
				var v struct{ Name, Label, Role, Hub string }
				if e = decode(w, r, &v); e != nil {
					fail(w, e)
					return
				}
				if v.Role != "terminal" {
					fail(w, engine.ErrDenied)
					return
				}
				// A public carrier configured on the root may also be used by an
				// authorized gateway; admission keys remain local to that gateway.
				raw, _ := json.Marshal(struct{ Name, Label, Role, Hub, RelayAddr string }{v.Name, v.Label, v.Role, v.Hub, s.relayAddress()})
				body = bytes.NewReader(raw)
			}
			if r.Method == "DELETE" {
				path += "/" + url.PathEscape(r.PathValue("child"))
			}
			var raw json.RawMessage
			if body == nil {
				raw, e = rem.Request(r.Context(), r.Method, path, nil)
			} else {
				raw, e = rem.Request(r.Context(), r.Method, path, body)
			}
			if e != nil {
				fail(w, e)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write(raw)
		}))
	}
	mux.HandleFunc("GET /api/v1/routed-nodes", s.auth(func(w http.ResponseWriter, r *http.Request, p engine.Principal) {
		views := routedViews(r.Context(), s.Store, p)
		if views == nil {
			views = []engine.NodeView{}
		}
		write(w, 200, views)
	}))
	mux.HandleFunc("POST /api/v1/routed-tools/{child}/{tool}", s.auth(func(w http.ResponseWriter, r *http.Request, p engine.Principal) {
		if !p.Admin {
			fail(w, engine.ErrDenied)
			return
		}
		child, tool := r.PathValue("child"), r.PathValue("tool")
		n, e := s.Store.Node(child)
		// Both native SSH and registered callback terminals are executable.
		if e != nil || !(n.IsNativeSSH() || n.Mode == "callback_terminal") {
			fail(w, engine.ErrNotFound)
			return
		}
		switch tool {
		case "exec", "session", "io", "jobs":
		default:
			fail(w, engine.ErrDenied)
			return
		}
		var args map[string]json.RawMessage
		if e = decode(w, r, &args); e != nil || args == nil {
			if e == nil {
				e = errors.New("无效参数")
			}
			fail(w, e)
			return
		}
		if !validRoutedArguments(args) {
			fail(w, engine.ErrDenied)
			return
		}
		// A job ID must belong to this child, even though the transport uses the
		// gateway admin identity. No cross-child signals, reads or session reuse.
		if n.IsNativeSSH() && (tool == "io" || tool == "session") {
			var id string
			if val := args["id"]; len(val) > 0 {
				if json.Unmarshal(val, &id) != nil {
					fail(w, engine.ErrDenied)
					return
				}
			}
			if id != "" {
				j, e := s.Store.Job(p, id)
				if e != nil || j.Node != child {
					fail(w, engine.ErrDenied)
					return
				}
			}
		}
		args["node"], _ = json.Marshal(child)
		raw, _ := json.Marshal(args)
		rep, e := LocalWithBase(s.Store, p, s.BaseURL)(r.Context(), tool, raw)
		respond(w, rep, e)
	}))
}
