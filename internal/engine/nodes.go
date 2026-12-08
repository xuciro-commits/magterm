package engine

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptrace"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"magterm/internal/authinit"
	"magterm/internal/relay"
)

const DefaultScopedMCPPort = 18781

type RuntimeSummary struct {
	NativeTools   *authinit.NativeTools `json:"native_tools,omitempty"`
	Authorization *authinit.Status      `json:"authorization,omitempty"`
	Hostname      string                `json:"hostname"`
	OS            string                `json:"os"`
	Arch          string                `json:"arch"`
	CPUs          int                   `json:"cpus"`
	Shell         string                `json:"shell"`
	Version       string                `json:"version"`
	ActiveJobs    int                   `json:"active_jobs"`
	ActiveSession int                   `json:"active_sessions"`
	MaxActive     int                   `json:"max_active"`
}

func (s *Store) RuntimeInfo() RuntimeSummary {
	host, _ := os.Hostname()
	var authorization *authinit.Status
	if s != nil {
		authorization = authinit.Snapshot(s.Dir)
	}
	var activeJobs, activeSessions int
	if s != nil && s.DB != nil {
		_ = s.DB.QueryRow("SELECT count(*) FROM jobs WHERE node='local' AND state IN ('starting','running')").Scan(&activeJobs)
		_ = s.DB.QueryRow("SELECT count(*) FROM jobs WHERE node='local' AND persistent=1 AND state IN ('starting','running')").Scan(&activeSessions)
	}
	return RuntimeSummary{
		NativeTools:   authinit.ObserveNativeTools(true),
		Authorization: authorization,
		Hostname:      host,
		OS:            runtime.GOOS,
		Arch:          runtime.GOARCH,
		CPUs:          runtime.NumCPU(),
		Shell:         UserShell(),
		Version:       Version,
		ActiveJobs:    activeJobs,
		ActiveSession: activeSessions,
		MaxActive:     MaxActive,
	}
}

type Node struct {
	Name        string   `json:"name"`
	Label       string   `json:"label"`
	Mode        string   `json:"mode"`
	URL         string   `json:"url"`
	SSHTarget   string   `json:"ssh_target,omitempty"`
	SSHPort     int      `json:"ssh_port,omitempty"`
	SSHIdentity string   `json:"ssh_identity,omitempty"`
	SSHConfig   string   `json:"ssh_config,omitempty"`
	DefaultCwd  string   `json:"default_cwd,omitempty"`
	RemotePort  int      `json:"remote_port,omitempty"`
	Tags        []string `json:"tags"`
	Created     int64    `json:"created"`
	Identity    string   `json:"identity"`
}

func validRouteSeg(s string) bool {
	return validName.MatchString(s) && s != "local" && s != "local-admin" && s != InternalSSHWorkspace
}

func ValidDeviceRoute(route string) bool {
	parent, child, ok := strings.Cut(strings.TrimSpace(route), "/")
	return ok && !strings.Contains(child, "/") && validRouteSeg(parent) && validRouteSeg(child)
}

func (n Node) IsNativeSSH() bool { return n.Mode == "ssh" || n.Mode == "reliable_ssh" }
func (n Node) IsRelay() bool     { return n.Mode == "relay" }
func (n Node) IsGateway() bool {
	return n.Mode == "direct" || n.Mode == "tailscale" || slices.Contains(n.Tags, "role:gateway")
}
func (n Node) JumpNode() string {
	for _, t := range n.Tags {
		if after, ok := strings.CutPrefix(strings.TrimSpace(t), "via:"); ok && validRouteSeg(after) && after != n.Name {
			return after
		}
	}
	return ""
}

func (n Node) RemoteWorkspaces(probedHome string) []Workspace {
	root := strings.TrimSpace(n.DefaultCwd)
	if root == "" {
		root = "~"
	}
	if probedHome != "" && probedHome != "~" {
		if root == "~" {
			root = probedHome
		} else if strings.HasPrefix(root, "~/") {
			root = filepath.Join(probedHome, root[2:])
		}
	}
	return []Workspace{{Name: "remote", Root: root}}
}

type NodeCreate struct {
	Name        string   `json:"name"`
	Label       string   `json:"label"`
	Mode        string   `json:"mode"`
	URL         string   `json:"url,omitempty"`
	SSHTarget   string   `json:"ssh_target,omitempty"`
	SSHPort     int      `json:"ssh_port,omitempty"`
	SSHIdentity string   `json:"ssh_identity,omitempty"`
	SSHConfig   string   `json:"ssh_config,omitempty"`
	JumpHost    string   `json:"jump_host,omitempty"`
	DefaultCwd  string   `json:"default_cwd,omitempty"`
	RemotePort  int      `json:"remote_port,omitempty"`
	Token       string   `json:"token,omitempty"`
	Tags        []string `json:"tags,omitempty"`
}

type NodeView struct {
	Node
	JumpHost    string          `json:"jump_host,omitempty"`
	ObservedAt  int64           `json:"observed_at,omitempty"`
	Stale       bool            `json:"stale,omitempty"`
	IsLocal     bool            `json:"is_local"`
	Online      bool            `json:"online"`
	LatencyMs   int64           `json:"latency_ms"`
	State       string          `json:"state"`
	ConnState   string          `json:"conn_state,omitempty"`
	Message     string          `json:"message,omitempty"`
	Runtime     *RuntimeSummary `json:"runtime,omitempty"`
	Workspaces  []Workspace     `json:"workspaces,omitempty"`
	SudoEnabled bool            `json:"sudo_enabled"`
	Path        relay.PathInfo  `json:"path,omitempty"`
}

func (s *Store) nodeTokenPath(name string) string {
	return filepath.Join(s.Dir, "nodes", name, "node.token")
}

func (s *Store) readNodeToken(name string) (string, error) {
	b, err := os.ReadFile(s.nodeTokenPath(name))
	if err != nil {
		return "", errors.New("节点访问令牌缺失")
	}
	return strings.TrimSpace(string(b)), nil
}

func normalizeNodeInput(v NodeCreate, requireToken bool) (Node, string, error) {
	name := strings.TrimSpace(v.Name)
	if !validName.MatchString(name) || name == "local" || name == "local-admin" || name == InternalSSHWorkspace {
		return Node{}, "", errors.New("节点标识名须为英文字母、数字、连字符或下划线，且不能为 local")
	}
	label := strings.TrimSpace(v.Label)
	if label == "" {
		label = name
	}
	if utf8.RuneCountInString(label) > 80 {
		return Node{}, "", errors.New("节点显示名称过长")
	}
	mode := strings.TrimSpace(v.Mode)
	sshTarget := strings.TrimSpace(v.SSHTarget)
	if mode == "" {
		if sshTarget != "" {
			mode = "reliable_ssh"
		} else {
			mode = "direct"
		}
	}
	if !slices.Contains([]string{"ssh", "reliable_ssh", "relay", "direct"}, mode) {
		return Node{}, "", errors.New("连接模式须为 ssh、reliable_ssh、relay 或 direct")
	}
	rawURL := strings.TrimRight(strings.TrimSpace(v.URL), "/")
	sshPort := v.SSHPort
	if sshPort < 0 || sshPort > 65535 {
		return Node{}, "", errors.New("SSH 端口无效")
	}
	defaultCwd := strings.TrimSpace(v.DefaultCwd)
	if defaultCwd == "" {
		defaultCwd = "~"
	}
	sshIdentity := strings.TrimSpace(v.SSHIdentity)
	sshConfig := strings.TrimSpace(v.SSHConfig)

	if mode == "ssh" || mode == "reliable_ssh" {
		if sshTarget == "" || strings.HasPrefix(sshTarget, "-") || strings.ContainsAny(sshTarget, " \t\r\n") {
			return Node{}, "", errors.New("请填写有效的 SSH 目标（如 macserver 或 user@host）")
		}
		if sshPort > 0 && sshPort != 22 {
			rawURL = fmt.Sprintf("%s://%s:%d", mode, sshTarget, sshPort)
		} else {
			rawURL = fmt.Sprintf("%s://%s", mode, sshTarget)
		}
		requireToken = false
	} else if mode == "relay" {
		norm, e := relay.ValidateAddress(rawURL)
		if rawURL == "" && strings.HasPrefix(sshIdentity, "fp_") && slices.Contains(v.Tags, "nearby:paired") {
			norm = ""
			e = nil
		}
		if e != nil || sshConfig == "" || sshIdentity == "" {
			return Node{}, "", errors.New("跨网中继节点缺少有效中继地址或端点公钥绑定")
		}
		rawURL = norm
		requireToken = false
	} else {
		u, e := url.Parse(rawURL)
		if e != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			return Node{}, "", errors.New("请填写有效的节点 HTTP/HTTPS 地址")
		}
	}

	tok := strings.TrimSpace(v.Token)
	if requireToken && len(tok) < 8 {
		return Node{}, "", errors.New("请提供远端节点的访问令牌")
	}
	jump := strings.TrimSpace(v.JumpHost)
	tags := make([]string, 0, len(v.Tags)+1)
	for _, t := range v.Tags {
		t = strings.TrimSpace(t)
		if after, ok := strings.CutPrefix(t, "via:"); ok {
			if jump == "" {
				jump = strings.TrimSpace(after)
			}
			continue
		}
		if t != "" && !slices.Contains(tags, t) && len(tags) < 11 {
			tags = append(tags, t)
		}
	}
	if jump != "" {
		if (mode != "ssh" && mode != "reliable_ssh") || !validRouteSeg(jump) || jump == name {
			return Node{}, "", errors.New("跳板机须为有效的已接入 SSH 节点，且不能指向自身")
		}
		tags = append(tags, "via:"+jump)
	}
	return Node{
		Name:        name,
		Label:       label,
		Mode:        mode,
		URL:         rawURL,
		SSHTarget:   sshTarget,
		SSHPort:     sshPort,
		SSHIdentity: sshIdentity,
		SSHConfig:   sshConfig,
		DefaultCwd:  defaultCwd,
		RemotePort:  v.RemotePort,
		Tags:        tags,
		Created:     time.Now().UnixMilli(),
	}, tok, nil
}

func (s *Store) AddNode(p Principal, v NodeCreate) (Node, error) {
	return s.addNode(p, v, false)
}

func (s *Store) AddNearbyNode(p Principal, v NodeCreate) (Node, error) {
	if v.Mode != "relay" {
		return Node{}, ErrDenied
	}
	return s.addNode(p, v, true)
}
func (s *Store) addNode(p Principal, v NodeCreate, createOnly bool) (Node, error) {
	if !p.Admin {
		return Node{}, ErrDenied
	}
	n, tok, err := normalizeNodeInput(v, true)
	if err != nil {
		return Node{}, err
	}
	rawTags, _ := json.Marshal(n.Tags)
	dir := filepath.Dir(s.nodeTokenPath(n.Name))
	if err := os.MkdirAll(dir, 0700); err != nil {
		return Node{}, err
	}
	if tok != "" {
		if err := privateFile(s.nodeTokenPath(n.Name), []byte(tok+"\n")); err != nil {
			return Node{}, err
		}
	}
	tx, err := s.DB.Begin()
	if err != nil {
		return Node{}, err
	}
	defer tx.Rollback()
	query := `INSERT INTO nodes(name,label,mode,url,ssh_target,ssh_port,ssh_identity,ssh_config,default_cwd,remote_port,tags,created) VALUES(?,?,?,?,?,?,?,?,?,?,?,?)`
	if !createOnly {
		query += ` ON CONFLICT(name) DO UPDATE SET label=excluded.label,mode=excluded.mode,url=excluded.url,ssh_target=excluded.ssh_target,ssh_port=excluded.ssh_port,ssh_identity=excluded.ssh_identity,ssh_config=excluded.ssh_config,default_cwd=excluded.default_cwd,remote_port=excluded.remote_port,tags=excluded.tags`
	}
	if _, err = tx.Exec(
		query,
		n.Name, n.Label, n.Mode, n.URL, n.SSHTarget, n.SSHPort, n.SSHIdentity, n.SSHConfig, n.DefaultCwd, n.RemotePort, string(rawTags), n.Created,
	); err != nil {
		return Node{}, errors.New("节点无法保存")
	}
	if _, err = tx.Exec("INSERT INTO audit(at,actor,action,target) VALUES(?,?,?,?)", n.Created, p.Name, "node.create", n.Name); err != nil {
		return Node{}, err
	}
	if err = tx.Commit(); err != nil {
		return Node{}, err
	}
	s.invalidateNodeObservations(n.Name)
	s.relayConnections.invalidate(n.Name)
	return s.Node(n.Name)
}

func (s *Store) UpdateNode(p Principal, name string, v NodeCreate) (Node, error) {
	if !p.Admin {
		return Node{}, ErrDenied
	}
	existing, err := s.Node(name)
	if err != nil {
		return Node{}, err
	}
	if existing.IsRelay() {
		label := strings.TrimSpace(v.Label)
		if label == "" {
			label = name
		}
		cwd := strings.TrimSpace(v.DefaultCwd)
		if cwd == "" {
			cwd = existing.DefaultCwd
		}
		if _, err = s.DB.Exec("UPDATE nodes SET label=?,default_cwd=? WHERE name=?", label, cwd, name); err != nil {
			return Node{}, err
		}
		s.invalidateNodeObservations(name)
		return s.Node(name)
	}
	v.Name = name
	n, tok, err := normalizeNodeInput(v, false)
	if err != nil {
		return Node{}, err
	}
	n.Created = existing.Created
	rawTags, _ := json.Marshal(n.Tags)
	if _, err := s.DB.Exec(
		"UPDATE nodes SET label=?,mode=?,url=?,ssh_target=?,ssh_port=?,ssh_identity=?,ssh_config=?,default_cwd=?,remote_port=?,tags=? WHERE name=?",
		n.Label, n.Mode, n.URL, n.SSHTarget, n.SSHPort, n.SSHIdentity, n.SSHConfig, n.DefaultCwd, n.RemotePort, string(rawTags), name,
	); err != nil {
		return Node{}, err
	}
	if tok != "" {
		_ = privateFile(s.nodeTokenPath(name), []byte(tok+"\n"))
	}
	s.invalidateNodeObservations(name)
	s.relayConnections.invalidate(name)
	if s.Mux != nil {
		s.Mux.Stop(name, &existing)
	}
	_ = s.Audit(p.Name, "node.edit", name)
	return s.Node(name)
}

func (s *Store) DeleteNode(p Principal, name string) error {
	if !p.Admin {
		return ErrDenied
	}
	existing, err := s.Node(name)
	if err != nil {
		return err
	}
	if existing.IsRelay() && slices.Contains(existing.Tags, "nearby:paired") {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		hc := s.NodeHTTPClient(existing, 5*time.Second)
		req, _ := http.NewRequestWithContext(ctx, http.MethodPost, "http://magterm-relay.local/api/v1/nearby/revoke", nil)
		req.Header.Set("Authorization", "Bearer e2ee")
		resp, e := hc.Do(req)
		if resp != nil {
			resp.Body.Close()
		}
		if e != nil || resp == nil || resp.StatusCode != 200 {
			if existing.URL == "" {
				return errors.New("设备离线或未确认撤销，请在目标设备解除绑定后重试")
			}
			key, ke := s.FabricKey()
			if ke != nil {
				return ke
			}
			rc, stop := context.WithTimeout(context.Background(), 5*time.Second)
			defer stop()
			if e = relay.RevokeGatewayAgent(rc, existing.URL, key, existing.SSHConfig); e != nil {
				return fmt.Errorf("未确认远端撤销: %w", e)
			}
		}
	}

	if existing.IsRelay() && existing.URL != "" && !slices.Contains(existing.Tags, "nearby:paired") {
		key, kErr := s.FabricKey()
		if kErr != nil {
			return kErr
		}
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		e := relay.RevokeGatewayAgent(ctx, existing.URL, key, existing.SSHConfig)
		cancel()
		if e != nil {
			return fmt.Errorf("中继未确认撤销，保留设备记录: %w", e)
		}
	}
	res, err := s.DB.Exec("DELETE FROM nodes WHERE name=?", name)
	if err != nil {
		return err
	}
	if affected, _ := res.RowsAffected(); affected == 0 {
		return ErrNotFound
	}
	s.invalidateNodeObservations(name)
	s.relayConnections.invalidate(name)
	if s.Mux != nil {
		s.Mux.Stop(name, &existing)
	}

	_ = os.RemoveAll(filepath.Dir(s.nodeTokenPath(name)))
	_ = s.Audit(p.Name, "node.delete", name)
	return nil
}

const nodeSelectCols = "name,label,mode,url,ssh_target,ssh_port,ssh_identity,ssh_config,default_cwd,remote_port,tags,created,(SELECT id FROM node_identity WHERE name=nodes.name)"

func scanNode(row interface{ Scan(...any) error }) (Node, error) {
	var n Node
	var rawTags string
	err := row.Scan(
		&n.Name, &n.Label, &n.Mode, &n.URL, &n.SSHTarget, &n.SSHPort,
		&n.SSHIdentity, &n.SSHConfig, &n.DefaultCwd, &n.RemotePort, &rawTags, &n.Created, &n.Identity,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return n, ErrNotFound
	}
	if err != nil {
		return n, err
	}
	if n.DefaultCwd == "" {
		n.DefaultCwd = "~"
	}
	_ = json.Unmarshal([]byte(rawTags), &n.Tags)
	if n.Tags == nil {
		n.Tags = []string{}
	}
	return n, nil
}

func (s *Store) Node(name string) (Node, error) {
	return scanNode(s.DB.QueryRow("SELECT "+nodeSelectCols+" FROM nodes WHERE name=?", name))
}

func (s *Store) Nodes() ([]Node, error) {
	rows, err := s.DB.Query("SELECT " + nodeSelectCols + " FROM nodes ORDER BY created ASC")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Node{}
	for rows.Next() {
		n, e := scanNode(rows)
		if e != nil {
			return nil, e
		}
		out = append(out, n)
	}
	return out, rows.Err()
}

func (s *Store) ResolveNodeEndpoint(name string) (string, string, error) {
	n, err := s.Node(name)
	if err != nil {
		return "", "", err
	}
	return s.ResolvePinnedNodeEndpoint(n)
}

func (s *Store) ResolvePinnedNodeEndpoint(n Node) (string, string, error) {
	current, err := s.Node(n.Name)
	if err != nil {
		return "", "", err
	}
	if current.Identity != n.Identity {
		return "", "", ErrDenied
	}
	if n.IsNativeSSH() {
		return "", "", errors.New("原生 SSH 节点由本机引擎直接执行")
	}
	if n.IsRelay() {
		return "http://magterm-relay.local", "e2ee", nil
	}
	tok, err := s.readNodeToken(n.Name)
	if err != nil {
		return "", "", err
	}
	current, err = s.Node(n.Name)
	if err != nil || current.Identity != n.Identity {
		return "", "", ErrDenied
	}
	return strings.TrimRight(n.URL, "/"), tok, nil
}

func (s *Store) NodeHTTPClient(n Node, timeout time.Duration) *http.Client {
	c := &http.Client{Timeout: timeout, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	if n.IsRelay() {
		c.Transport = pinnedRelayTransport{store: s, node: n}
	}
	return c
}

// ObserveNode uses the existing bounded on-demand observation cache.
func (s *Store) ObserveNode(ctx context.Context, n Node) NodeView {
	return s.observedNode(ctx, n, false)
}

func (s *Store) ProbeOneNode(ctx context.Context, n Node) NodeView {
	return s.observedNode(ctx, n, true)
}

func (s *Store) probeOneNode(ctx context.Context, n Node) NodeView {
	sudoEn := s.NodeSudoEnabled(n.Name)
	view := NodeView{Node: n, JumpHost: n.JumpNode(), State: "offline", ConnState: ConnStateOffline, SudoEnabled: sudoEn}
	if n.IsNativeSSH() {
		rtt, rt, rHome, connState, err := s.Mux.EnsureReady(ctx, n)
		view.ConnState = connState
		view.Workspaces = n.RemoteWorkspaces(rHome)
		if err != nil {
			view.Message = err.Error()
			return view
		}
		rtCopy := *rt
		_ = s.DB.QueryRow("SELECT count(*) FROM jobs WHERE node=? AND state IN ('starting','running')", n.Name).Scan(&rtCopy.ActiveJobs)
		_ = s.DB.QueryRow("SELECT count(*) FROM jobs WHERE node=? AND persistent=1 AND state IN ('starting','running')", n.Name).Scan(&rtCopy.ActiveSession)
		view.Online = true
		view.State = "online"
		view.LatencyMs = rtt
		view.Runtime = &rtCopy
		modeTag := "SSH"
		if n.Mode == "reliable_ssh" {
			modeTag = "Reliable SSH"
		}
		if view.JumpHost != "" {
			view.Message = fmt.Sprintf("%s · 经 %s · %dms", modeTag, view.JumpHost, rtt)
		} else {
			view.Message = fmt.Sprintf("%s · %dms", modeTag, rtt)
		}
		return view
	}

	t0 := time.Now()
	base, tok, err := s.ResolvePinnedNodeEndpoint(n)
	if err != nil {
		view.Message = err.Error()
		return view
	}
	client := s.NodeHTTPClient(n, 5000*time.Millisecond)
	var pathMu sync.Mutex
	var runtimePath relay.PathInfo
	doGet := func(path string, target any) (int, error) {
		req, e := http.NewRequestWithContext(ctx, http.MethodGet, base+path, nil)
		if e != nil {
			return 0, e
		}
		req.Header.Set("Authorization", "Bearer "+tok)
		if path == "/api/v1/runtime" {
			req = req.WithContext(httptrace.WithClientTrace(req.Context(), &httptrace.ClientTrace{GotConn: func(i httptrace.GotConnInfo) {
				if c, ok := i.Conn.(interface{ PathInfo() relay.PathInfo }); ok {
					pathMu.Lock()
					runtimePath = c.PathInfo()
					pathMu.Unlock()
				}
			}}))
		}
		resp, e := client.Do(req)
		if e != nil {
			return 0, e
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		if resp.StatusCode != 200 {
			return resp.StatusCode, fmt.Errorf("HTTP %d", resp.StatusCode)
		}
		return 200, json.Unmarshal(b, target)
	}
	var rt RuntimeSummary
	code, err := doGet("/api/v1/runtime", &rt)
	if err != nil && code == 0 && n.IsRelay() && ctx.Err() == nil {
		s.relayConnections.invalidate(n.Name)
		t0 = time.Now()
		client = s.NodeHTTPClient(n, 5000*time.Millisecond)
		code, err = doGet("/api/v1/runtime", &rt)
	}
	view.LatencyMs = time.Since(t0).Milliseconds()
	if n.IsRelay() {
		pathMu.Lock()
		view.Path = runtimePath
		pathMu.Unlock()
		if view.Path.Transport == "" && err != nil {
			view.Path = s.Paths.Path(n.URL, n.SSHConfig, n.SSHIdentity)
		}
	}
	if err != nil {
		if code == 401 || code == 403 {
			view.State = "auth_error"
			view.Message = "节点认证被拒绝"
		} else {
			view.State = "offline"
			view.Message = "离线"
		}
		return view
	}
	var ws []Workspace
	_, _ = doGet("/api/v1/workspaces", &ws)
	if len(ws) == 0 {
		ws = n.RemoteWorkspaces("")
	}
	view.Online = true
	view.State = "online"
	view.ConnState = ConnStateReady
	view.Runtime = &rt
	view.Workspaces = ws
	prefix := "在线"
	if n.IsRelay() {
		prefix = "E2EE 中继"
		if view.Path.Transport == "direct" {
			prefix = "E2EE 直连"
		}
	}
	view.Message = fmt.Sprintf("%s · %dms", prefix, view.LatencyMs)
	return view
}

func (s *Store) localFleetView(p Principal, localBaseURL string) []NodeView {
	out := []NodeView{}
	if p.AllowsNode("local") {
		rt := s.RuntimeInfo()
		localWs, _ := s.Workspaces(p)
		out = append(out, NodeView{
			Node: Node{
				Name:  "local",
				Label: "本机 (" + rt.Hostname + ")",
				Mode:  "local",
				URL:   localBaseURL,
				Tags:  []string{rt.OS, rt.Arch},
			},
			IsLocal:     true,
			Online:      true,
			LatencyMs:   0,
			State:       "online",
			ConnState:   ConnStateReady,
			Message:     "本机直连 · 0ms",
			Runtime:     &rt,
			Workspaces:  localWs,
			SudoEnabled: s.NodeSudoEnabled("local"),
		})
	}
	return out
}

func (s *Store) FleetViews(ctx context.Context, p Principal, localBaseURL string) ([]NodeView, error) {
	out := s.localFleetView(p, localBaseURL)
	list, err := s.Nodes()
	if err != nil || len(list) == 0 {
		return out, err
	}
	filtered := make([]Node, 0, len(list))
	for _, n := range list {
		if p.AllowsNode(n.Name) {
			filtered = append(filtered, n)
		}
	}
	if len(filtered) == 0 {
		return out, nil
	}
	remoteViews := make([]NodeView, len(filtered))
	var wg sync.WaitGroup

	for i, item := range filtered {
		wg.Add(1)
		go func(idx int, node Node) {
			defer wg.Done()
			remoteViews[idx] = s.observedNode(ctx, node, false)
		}(i, item)
	}
	wg.Wait()
	out = append(out, remoteViews...)
	return out, nil
}
