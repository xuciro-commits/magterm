package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"magterm/internal/relay"
	"net/http"
	"net/http/httptrace"
	"net/url"
	"sort"
	"strings"
	"sync"
	"time"

	"magterm/internal/engine"
)

func splitDeviceRoute(id string) (string, string, bool) {
	parent, child, ok := strings.Cut(strings.TrimSpace(id), "/")
	return parent, child, ok && engine.ValidDeviceRoute(id)
}

type TopologySnapshot struct {
	Devices         []engine.NodeView    `json:"devices"`
	Routed          []engine.NodeView    `json:"routed"`
	Errors          map[string]string    `json:"errors"`
	RelayByNode     map[string]string    `json:"relay_by_node"`
	ConfiguredRelay string               `json:"configured_relay,omitempty"`
	RelayStatus     *RelayHealthView     `json:"relay_status,omitempty"`
	EmbeddedRelay   *EmbeddedRelayStatus `json:"embedded_relay,omitempty"`
}

func (s Server) fetchGatewayChildren(ctx context.Context, gw engine.Node) ([]engine.NodeView, error) {
	rem, err := pinnedRemote(s.Store, gw, 3500*time.Millisecond)
	if err != nil {
		return nil, err
	}
	cctx, cancel := context.WithTimeout(ctx, 3500*time.Millisecond)
	defer cancel()
	raw, err := rem.Request(cctx, http.MethodGet, "/api/v1/nodes", nil)
	if err != nil {
		return nil, err
	}
	var views []engine.NodeView
	if err = json.Unmarshal(raw, &views); err != nil {
		return nil, err
	}
	out := make([]engine.NodeView, 0, len(views))
	for _, v := range views {
		if v.IsLocal || v.IsGateway() {
			continue
		}
		route := gw.Name + "/" + v.Name
		if !engine.ValidDeviceRoute(route) {
			continue
		}
		v.Name = route
		v.Label = gw.Label + " / " + v.Label
		v.URL = ""
		v.SSHTarget = ""
		v.SSHIdentity = ""
		v.SSHConfig = ""
		out = append(out, v)
	}
	return out, nil
}

func (s Server) routedGatewayViews(ctx context.Context, p engine.Principal, probedRoots []engine.NodeView) ([]engine.NodeView, map[string]string) {
	errs := map[string]string{}
	list, err := s.Store.Nodes()
	if err != nil {
		return []engine.NodeView{}, errs
	}
	onlineMap := map[string]bool{}
	for _, v := range probedRoots {
		onlineMap[v.Name] = v.Online
	}

	var gateways []engine.Node
	for _, n := range list {
		if !n.IsGateway() {
			continue
		}
		eligible := p.AllowsNode(n.Name) || p.AllowsNode(n.Name+"/*")
		if !eligible {
			for _, id := range p.Grants.AllowedNodes {
				if strings.HasPrefix(id, n.Name+"/") {
					eligible = true
					break
				}
			}
		}
		if eligible {
			gateways = append(gateways, n)
		}
	}
	if len(gateways) == 0 {
		return []engine.NodeView{}, errs
	}

	var mu sync.Mutex
	var wg sync.WaitGroup
	var out []engine.NodeView
	for _, gw := range gateways {
		if len(probedRoots) > 0 && !onlineMap[gw.Name] {
			continue
		}
		wg.Add(1)
		go func(g engine.Node) {
			defer wg.Done()
			children, cErr := s.Store.ObserveGatewayChildren(ctx, g, func(work context.Context) ([]engine.NodeView, error) { return s.fetchGatewayChildren(work, g) })
			mu.Lock()
			defer mu.Unlock()
			if cErr != nil {
				if p.Admin {
					errs[g.Name] = cErr.Error()
				}
				return
			}
			for _, c := range children {
				if p.AllowsNode(c.Name) {
					out = append(out, c)
				}
			}
		}(gw)
	}
	wg.Wait()
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	if out == nil {
		out = []engine.NodeView{}
	}
	return out, errs
}

func (s Server) buildTopology(ctx context.Context, p engine.Principal, base string) (TopologySnapshot, error) {
	devices, err := s.Store.FleetViews(ctx, p, base)
	if err != nil {
		return TopologySnapshot{}, err
	}
	var snap TopologySnapshot
	snap.Devices = devices
	snap.RelayByNode = map[string]string{}
	for _, d := range devices {
		if d.IsRelay() && d.URL != "" {
			snap.RelayByNode[d.Name] = d.URL
		}
	}

	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		snap.Routed, snap.Errors = s.routedGatewayViews(ctx, p, devices)
	}()

	if p.Admin {
		if s.EmbeddedRelay != nil {
			st := s.EmbeddedRelay.Status()
			snap.EmbeddedRelay = &st
		}
		snap.ConfiguredRelay = s.Store.RelayAddress()
		if snap.ConfiguredRelay != "" {
			wg.Add(1)
			go func(addr string) {
				defer wg.Done()
				pctx, cancel := context.WithTimeout(ctx, 3500*time.Millisecond)
				defer cancel()
				h := s.Store.ObserveRelayHealth(pctx, addr)
				snap.RelayStatus = &h
			}(snap.ConfiguredRelay)
		}
	}
	wg.Wait()
	return snap, nil
}

func validRoutedArgs(args map[string]json.RawMessage) bool {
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

func dispatchDeviceRoute(ctx context.Context, s *engine.Store, p engine.Principal, route, tool string, raw json.RawMessage, traceID uint64) (_ ToolReply, retErr error) {
	effect := engine.EffectNone
	defer func() { retErr = engine.WithEffect(retErr, effect) }()
	parent, child, ok := splitDeviceRoute(route)
	if !ok || !p.AllowsNode(route) {
		return ToolReply{}, engine.ErrDenied
	}
	switch tool {
	case "exec", "session", "io", "jobs":
	default:
		return ToolReply{}, engine.ErrDenied
	}
	n, err := s.Node(parent)
	if err != nil || !n.IsGateway() {
		return ToolReply{}, engine.ErrNotFound
	}
	var args map[string]json.RawMessage
	if len(raw) > 0 {
		if json.Unmarshal(raw, &args) != nil {
			return ToolReply{}, errors.New("无效执行参数")
		}
	}
	if args == nil {
		args = map[string]json.RawMessage{}
	}
	if !validRoutedArgs(args) {
		return ToolReply{}, engine.ErrDenied
	}
	payload, err := json.Marshal(args)
	if err != nil {
		return ToolReply{}, err
	}
	rem, err := executionRemote(s, p, n)
	if err != nil {
		return ToolReply{}, err
	}
	ctx = traceRemoteRoute(ctx, s, traceID, parent)
	rep, err := rem.dispatchRoute(ctx, child, tool, payload)
	if err != nil {
		return ToolReply{}, err
	}
	effect = engine.EffectUnknown
	s.NoteRemoteNodeResponse(parent)
	if tool == "jobs" && !rep.IsError {
		var v JobsArgs
		_ = json.Unmarshal(raw, &v)
		rep.Text = formatRemoteJobs(strings.ReplaceAll(rep.Text, " node="+child, " node="+route), nil, v, route)
		return rep, nil
	}
	rep.Text = attachNodeHeader(strings.Replace(rep.Text, " node="+child, " node="+route, 1), route)
	return rep, nil
}

type deviceSetupRequest struct {
	engine.NodeCreate
	Role      string `json:"role,omitempty"` // "terminal" | "gateway"
	Password  string `json:"password,omitempty"`
	RelayAddr string `json:"relay,omitempty"`
}

func (s Server) setupDirectDevice(ctx context.Context, p engine.Principal, req deviceSetupRequest) (engine.NodeView, error) {
	if !p.Admin {
		return engine.NodeView{}, engine.ErrDenied
	}
	role := strings.TrimSpace(req.Role)
	if role == "gateway" && (req.Mode == "ssh" || req.Mode == "reliable_ssh" || req.Mode == "gateway_setup") {
		// Active SSH deployment of an Execution Gateway: mint a gateway bundle and run install_cmd over SSH!
		carrier := strings.TrimSpace(req.RelayAddr)
		if carrier == "" {
			carrier = s.Store.RelayAddress()
		}
		if carrier == "" && s.EmbeddedRelay != nil {
			st := s.EmbeddedRelay.Status()
			if !st.Enabled {
				var err error
				st, err = s.EmbeddedRelay.Configure(true, st.Port, st.PublicHost)
				if err != nil {
					return engine.NodeView{}, fmt.Errorf("未配置外部中继且自动开启本机回连失败: %w", err)
				}
			}
			carrier = st.URL
		}
		if carrier == "" {
			return engine.NodeView{}, errors.New("部署执行网关需要可用的公网中继或开启本机内置回连")
		}
		minted, err := s.MintRelayJoinWithRole(p, req.Name, req.Label, "gateway", carrier, req.DefaultCwd)
		if err != nil {
			return engine.NodeView{}, err
		}
		nodeName, _ := minted["name"].(string)
		installCmd, _ := minted["install_cmd"].(string)
		if _, err := sshRunScriptWithStore(ctx, s.Store, req.NodeCreate, req.Password, installCmd); err != nil {
			_ = s.Store.DeleteNode(p, nodeName)
			return engine.NodeView{}, err
		}
		n, err := s.Store.Node(nodeName)
		if err != nil {
			return engine.NodeView{}, err
		}
		for i := 0; i < 15; i++ {
			pctx, cancel := context.WithTimeout(ctx, 2*time.Second)
			v := s.Store.ProbeOneNode(pctx, n)
			cancel()
			if v.Online {
				return v, nil
			}
			time.Sleep(300 * time.Millisecond)
		}
		pctx, cancel := context.WithTimeout(ctx, 2500*time.Millisecond)
		defer cancel()
		return s.Store.ProbeOneNode(pctx, n), nil
	}

	if role == "gateway" && !slicesContains(req.Tags, "role:gateway") {
		req.Tags = append(req.Tags, "role:gateway")
	}
	if req.Password != "" && (req.Mode == "ssh" || req.Mode == "reliable_ssh") {
		if err := enrollSSHKey(ctx, s.Store, &req.NodeCreate, req.Password); err != nil {
			return engine.NodeView{}, err
		}
	}
	n, err := s.Store.AddNode(p, req.NodeCreate)
	if err != nil {
		return engine.NodeView{}, err
	}
	pctx, cancel := context.WithTimeout(ctx, 3500*time.Millisecond)
	defer cancel()
	return s.Store.ProbeOneNode(pctx, n), nil
}

func slicesContains(list []string, target string) bool {
	for _, x := range list {
		if x == target {
			return true
		}
	}
	return false
}

func (s Server) childGateway(p engine.Principal, name string) (Remote, error) {
	if !p.Admin {
		return Remote{}, engine.ErrDenied
	}
	n, err := s.Store.Node(name)
	if err != nil {
		return Remote{}, err
	}
	if !n.IsGateway() {
		return Remote{}, errors.New("此设备是终端，不是执行网关")
	}
	return pinnedRemote(s.Store, n, 35*time.Second)
}

func (s Server) registerTopologyRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/v1/topology", s.auth(func(w http.ResponseWriter, r *http.Request, p engine.Principal) {
		base := s.BaseURL
		if base == "" {
			base = "http://" + r.Host
		}
		snap, err := s.buildTopology(r.Context(), p, base)
		respond(w, snap, err)
	}))

	mux.HandleFunc("GET /api/v1/embedded-relay", s.auth(func(w http.ResponseWriter, r *http.Request, p engine.Principal) {
		if !p.Admin {
			fail(w, engine.ErrDenied)
			return
		}
		if s.EmbeddedRelay == nil {
			write(w, 200, EmbeddedRelayStatus{})
			return
		}
		write(w, 200, s.EmbeddedRelay.Status())
	}))

	mux.HandleFunc("PUT /api/v1/embedded-relay", s.auth(func(w http.ResponseWriter, r *http.Request, p engine.Principal) {
		if !p.Admin {
			fail(w, engine.ErrDenied)
			return
		}
		if s.EmbeddedRelay == nil {
			fail(w, errors.New("当前运行模式未初始化内置回连器"))
			return
		}
		var req struct {
			Enabled    *bool  `json:"enabled"`
			Port       int    `json:"port,omitempty"`
			PublicHost string `json:"public_host,omitempty"`
			SetDefault bool   `json:"set_default,omitempty"`
		}
		if err := decode(w, r, &req); err != nil {
			fail(w, err)
			return
		}
		cur := s.EmbeddedRelay.Status()
		en := cur.Enabled
		if req.Enabled != nil {
			en = *req.Enabled
		}
		port := req.Port
		if port == 0 {
			port = cur.Port
		}
		host := req.PublicHost
		if host == "" && req.Enabled != nil && !*req.Enabled {
			host = cur.PublicHost
		}
		st, err := s.EmbeddedRelay.Configure(en, port, host)
		if err != nil {
			fail(w, err)
			return
		}
		if st.Enabled && st.URL != "" && (req.SetDefault || s.Store.RelayAddress() == "") {
			_ = s.Store.SetRelayAddress(st.URL)
			if s.MCPIngress != nil {
				s.MCPIngress.Reconcile()
			}
		}
		write(w, 200, st)
	}))

	mux.HandleFunc("POST /api/v1/device-setup", s.auth(func(w http.ResponseWriter, r *http.Request, p engine.Principal) {
		var req deviceSetupRequest
		if err := decode(w, r, &req); err != nil {
			fail(w, err)
			return
		}
		v, err := s.setupDirectDevice(r.Context(), p, req)
		respond(w, v, err)
	}))

	// Manage child devices owned by an Execution Gateway (SSH & Relay-connected children)
	for _, pat := range []string{
		"GET /api/v1/nodes/{name}/nodes",
		"POST /api/v1/nodes/{name}/nodes",
		"PATCH /api/v1/nodes/{name}/nodes/{child}",
		"DELETE /api/v1/nodes/{name}/nodes/{child}",
	} {
		mux.HandleFunc(pat, s.auth(func(w http.ResponseWriter, r *http.Request, p engine.Principal) {
			rem, err := s.childGateway(p, r.PathValue("name"))
			if err != nil {
				fail(w, err)
				return
			}
			child := r.PathValue("child")
			if child == "local" {
				fail(w, engine.ErrDenied)
				return
			}
			remotePath := "/api/v1/nodes"
			var body io.Reader
			if r.Method == http.MethodPost {
				rawBody, _ := io.ReadAll(http.MaxBytesReader(w, r.Body, 1<<20))
				var probe struct {
					Password string `json:"password"`
				}
				_ = json.Unmarshal(rawBody, &probe)
				if probe.Password != "" {
					remotePath = "/api/v1/device-setup"
				}
				body = bytes.NewReader(rawBody)
			} else if child != "" {
				remotePath += "/" + url.PathEscape(child)
				if r.Method == http.MethodPatch {
					rawBody, _ := io.ReadAll(http.MaxBytesReader(w, r.Body, 1<<20))
					body = bytes.NewReader(rawBody)
				}
			}
			raw, err := rem.Request(r.Context(), r.Method, remotePath, body)
			if err != nil {
				fail(w, err)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(200)
			_, _ = w.Write(raw)
		}))
	}

	// Mint a no-SSH invitation owned directly by a remote Execution Gateway for one of its child terminals!
	mux.HandleFunc("POST /api/v1/nodes/{name}/relay/join", s.auth(func(w http.ResponseWriter, r *http.Request, p engine.Principal) {
		rem, err := s.childGateway(p, r.PathValue("name"))
		if err != nil {
			fail(w, err)
			return
		}
		var req struct {
			Name       string `json:"name"`
			Label      string `json:"label,omitempty"`
			Relay      string `json:"relay,omitempty"`
			DefaultCwd string `json:"default_cwd,omitempty"`
		}
		if err := decode(w, r, &req); err != nil {
			fail(w, err)
			return
		}
		if strings.TrimSpace(req.Relay) == "" {
			req.Relay = s.Store.RelayAddress()
			if req.Relay == "" && s.EmbeddedRelay != nil && s.EmbeddedRelay.Status().Enabled {
				req.Relay = s.EmbeddedRelay.Status().URL
			}
		}
		payload, _ := json.Marshal(req)
		raw, err := rem.Request(r.Context(), http.MethodPost, "/api/v1/relay/join", bytes.NewReader(payload))
		if err != nil {
			fail(w, err)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(200)
		_, _ = w.Write(raw)
	}))

	mux.HandleFunc("POST /api/v1/nodes/{name}/relay/join/refresh", s.auth(func(w http.ResponseWriter, r *http.Request, p engine.Principal) {
		rem, err := s.childGateway(p, r.PathValue("name"))
		if err != nil {
			fail(w, err)
			return
		}
		var req struct {
			Name string `json:"name"`
		}
		if err := decode(w, r, &req); err != nil {
			fail(w, err)
			return
		}
		payload, _ := json.Marshal(req)
		raw, err := rem.Request(r.Context(), http.MethodPost, "/api/v1/relay/join/refresh", bytes.NewReader(payload))
		if err != nil {
			fail(w, err)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(200)
		_, _ = w.Write(raw)
	}))

	// Execute one-hop routed tools on a child node owned by this Gateway
	handler := s.auth(func(w http.ResponseWriter, r *http.Request, p engine.Principal) {
		if !p.Admin {
			fail(w, engine.WithEffect(engine.ErrDenied, engine.EffectNone))
			return
		}
		child, tool := r.PathValue("child"), r.PathValue("tool")
		if strings.HasPrefix(r.URL.Path, "/api/v1/delegated-routed-tools/") {
			delegated, e := delegatedPrincipal(p, r.Header.Get(delegatedActorHeader), r.Header.Get(delegatedPTYHeader), child)
			if e != nil {
				fail(w, engine.WithEffect(e, engine.EffectNone))
				return
			}
			p = delegated
		}
		n, err := s.Store.Node(child)
		if err != nil || n.IsGateway() {
			fail(w, engine.WithEffect(engine.ErrNotFound, engine.EffectNone))
			return
		}
		switch tool {
		case "exec", "session", "io", "jobs":
		default:
			fail(w, engine.WithEffect(engine.ErrDenied, engine.EffectNone))
			return
		}
		var args map[string]json.RawMessage
		if err = decode(w, r, &args); err != nil || args == nil {
			if err == nil {
				err = errors.New("无效参数")
			}
			fail(w, engine.WithEffect(err, engine.EffectNone))
			return
		}
		if !validRoutedArgs(args) {
			fail(w, engine.WithEffect(engine.ErrDenied, engine.EffectNone))
			return
		}
		if n.IsNativeSSH() && (tool == "io" || tool == "session") {
			var id string
			if val := args["id"]; len(val) > 0 {
				if json.Unmarshal(val, &id) != nil {
					fail(w, engine.WithEffect(engine.ErrDenied, engine.EffectNone))
					return
				}
			}
			if id != "" {
				j, jErr := s.Store.Job(p, id)
				if jErr != nil || j.Node != child {
					fail(w, engine.WithEffect(engine.ErrDenied, engine.EffectNone))
					return
				}
			}
		}
		args["node"], _ = json.Marshal(child)
		raw, _ := json.Marshal(args)
		rep, err := LocalWithBase(s.Store, p, s.BaseURL)(r.Context(), tool, raw)
		respond(w, rep, err)
	})
	mux.HandleFunc("POST /api/v1/routed-tools/{child}/{tool}", handler)
	mux.HandleFunc("POST /api/v1/delegated-routed-tools/{child}/{tool}", handler)
}

// traceRemoteRoute annotates the actual selected transport without altering
// task ownership or dispatch behavior.
func traceRemoteRoute(ctx context.Context, s *engine.Store, id uint64, parent string) context.Context {
	if id == 0 {
		return ctx
	}
	var route []string
	if parent != "" {
		route = []string{parent}
	}
	s.Routes.Route(id, route...)
	return httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{GotConn: func(i httptrace.GotConnInfo) {
		if c, ok := i.Conn.(interface{ PathInfo() relay.PathInfo }); ok && c.PathInfo().Transport == "relay" {
			s.Routes.Route(id, append([]string{"中继"}, route...)...)
		}
	}})
}
