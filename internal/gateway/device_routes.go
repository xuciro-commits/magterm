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
	Devices         []engine.NodeView   `json:"devices"`
	Routed          []engine.NodeView   `json:"routed"`
	Errors          map[string]string   `json:"errors"`
	RelayByNode     map[string]string   `json:"relay_by_node"`
	ConfiguredRelay string              `json:"configured_relay,omitempty"`
	RelayStatus     *engine.RelayStatus `json:"relay_status,omitempty"`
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

// Network I/O is performed only by refresh workers or explicit connection
// actions. A topology read is a local, permission-filtered projection.
func saveGatewayDirectory(s *engine.Store, n engine.Node, views []engine.NodeView, observed int64) {
	raw, e := json.Marshal(views)
	if e != nil {
		return
	}
	_, _ = s.DB.Exec(`INSERT INTO topology_cache(gateway,views,created,observed_at)
 SELECT ?,?,?,? WHERE EXISTS(SELECT 1 FROM node_identity WHERE name=? AND id=?)
 ON CONFLICT(gateway) DO UPDATE SET views=excluded.views,created=excluded.created,observed_at=excluded.observed_at WHERE abs(topology_cache.observed_at)<=abs(excluded.observed_at)`, n.Name, string(raw), n.Created, observed, n.Name, n.Identity)
}
func refreshGatewayDirectory(ctx context.Context, s *engine.Store, n engine.Node) {
	at := time.Now().UnixMilli()
	c, cancel := context.WithTimeout(ctx, 4*time.Second)
	defer cancel()
	views, e := readGatewayDirectory(c, s, n)
	if e == nil {
		saveGatewayDirectory(s, n, views, at)
		return
	}
	// Retain last-known directory but immediately invalidate its online state.
	_, _ = s.DB.Exec("UPDATE topology_cache SET observed_at=? WHERE gateway=? AND abs(observed_at)<=? AND EXISTS(SELECT 1 FROM node_identity WHERE name=? AND id=?)", -at, n.Name, at, n.Name, n.Identity)
}
func RefreshTopology(ctx context.Context, s *engine.Store, base string) {
	list, e := s.Nodes()
	if e != nil {
		return
	}
	slots := make(chan struct{}, 8)
	var wg sync.WaitGroup
	// Probe independently; topology reads remain local and do not dial.
	srv := Server{Store: s}
	if addr := srv.relayAddress(); addr != "" {
		wg.Add(1)
		go func() { defer wg.Done(); _, _ = srv.observeRelay(ctx, addr) }()
	}
	for _, n := range list {
		if ctx.Err() != nil {
			break
		}
		select {
		case slots <- struct{}{}:
		case <-ctx.Done():
			wg.Wait()
			return
		}
		wg.Add(1)
		go func(n engine.Node) {
			defer wg.Done()
			defer func() { <-slots }()
			at := time.Now().UnixMilli()
			c, stop := context.WithTimeout(ctx, 3500*time.Millisecond)
			v := s.ProbeOneNode(c, n)
			stop()
			if n.IsGateway() {
				if v.Online {
					refreshGatewayDirectory(ctx, s, n)
				} else {
					_, _ = s.DB.Exec("UPDATE topology_cache SET observed_at=? WHERE gateway=? AND abs(observed_at)<=? AND EXISTS(SELECT 1 FROM node_identity WHERE name=? AND id=?)", -at, n.Name, at, n.Name, n.Identity)
				}
			}
		}(n)
	}
	wg.Wait()
}
func RunTopologyRefresh(ctx context.Context, s *engine.Store, base string) {
	tick := time.NewTicker(3 * time.Second)
	defer tick.Stop()
	for {
		RefreshTopology(ctx, s, base)
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}
func routedDirectory(_ context.Context, s *engine.Store, p engine.Principal) ([]engine.NodeView, map[string]string) {
	list, e := s.Nodes()
	out := []engine.NodeView{}
	errs := map[string]string{}
	if e != nil {
		return out, errs
	}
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
		var raw string
		var at int64
		var views []engine.NodeView
		if s.DB.QueryRow("SELECT views,observed_at FROM topology_cache WHERE gateway=? AND created=?", n.Name, n.Created).Scan(&raw, &at) == nil {
			_ = json.Unmarshal([]byte(raw), &views)
		}
		stale := at <= 0 || time.Since(time.UnixMilli(at)) > engine.FleetStatusTTL
		if stale && p.Admin {
			errs[n.Name] = "下属设备状态待刷新，显示最近目录"
		}
		for _, v := range views {
			if !p.AllowsNode(v.Name) {
				continue
			}
			pin, pe := childGrantPin(s, p, v.Name, n.Identity)
			if pe != nil || (pin != "" && pin != v.Identity) {
				continue
			}
			if stale {
				v.Online = false
				v.State = "offline"
				v.ConnState = "offline"
				v.Message = "上游状态待刷新"
			}
			out = append(out, v)
		}
	}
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
	v.Routed, v.Errors = routedDirectory(ctx, s.Store, p)
	v.Devices, e = s.Store.CachedFleetViews(p, s.BaseURL)
	v.RelayByNode = map[string]string{}
	for _, n := range v.Devices {
		if rd, err := s.Store.RelayDevice(n.Name); err == nil && rd.Binding != "" {
			v.RelayByNode[n.Name] = rd.Address
		}
	}
	if p.Admin {
		v.ConfiguredRelay = s.relayAddress()
		if v.ConfiguredRelay != "" {
			status := s.Store.RelayStatus.View(v.ConfiguredRelay)
			v.RelayStatus = &status
		}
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
func routeCarrierHops(s *engine.Store, n engine.Node) []string {
	if rd, e := s.RelayDevice(n.Name); e == nil && rd.Binding != "" {
		return []string{"中继"}
	}
	if n.Mode == "ssh_tunnel" {
		return []string{"SSH 隧道"}
	}
	return nil
}
func dispatchDeviceRoute(ctx context.Context, s *engine.Store, p engine.Principal, route, tool string, raw json.RawMessage, traceID uint64) (ToolReply, error) {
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
		if traceID != 0 {
			s.Routes.Route(traceID, append(routeCarrierHops(s, n), parent)...)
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
	if traceID != 0 {
		s.Routes.Route(traceID, append(routeCarrierHops(s, n), parent)...)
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
				var v struct{ Name, Label, Role, Hub, Transport, RelayAddr string }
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
				addr, e := s.invitationCarrier(v.Transport, v.RelayAddr)
				if e != nil {
					fail(w, e)
					return
				}
				raw, _ := json.Marshal(struct {
					Name, Label, Role, Hub, RelayAddr string
					Transport                         string `json:"Transport,omitempty"`
				}{v.Name, v.Label, v.Role, v.Hub, addr, v.Transport})
				body = bytes.NewReader(raw)
			}
			if r.Method == "DELETE" {
				path += "/" + url.PathEscape(r.PathValue("child"))
				if r.ContentLength != 0 {
					var v struct{ Code string }
					if e = decode(w, r, &v); e != nil {
						fail(w, e)
						return
					}
					raw, _ := json.Marshal(v)
					body = bytes.NewReader(raw)
				}
			}
			var raw json.RawMessage
			if body == nil {
				raw, e = rem.Request(r.Context(), r.Method, path, nil)
			} else {
				raw, e = rem.Request(r.Context(), r.Method, path, body)
			}
			if e != nil {
				if strings.Contains(e.Error(), "unknown field") && (strings.Contains(e.Error(), "Transport") || strings.Contains(e.Error(), "Code")) {
					e = errors.New("所选执行网关版本较旧，请先更新该网关再使用新的邀请流程")
				}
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
