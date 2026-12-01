//go:build darwin || linux

package engine

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

type RuntimeSummary struct {
	Hostname      string `json:"hostname"`
	OS            string `json:"os"`
	Arch          string `json:"arch"`
	CPUs          int    `json:"cpus"`
	Shell         string `json:"shell"`
	Version       string `json:"version"`
	ServiceRole   string `json:"service_role,omitempty"`
	ActiveJobs    int    `json:"active_jobs"`
	ActiveSession int    `json:"active_sessions"`
	MaxActive     int    `json:"max_active"`
}

func serviceRole() string {
	switch os.Getenv("MAGTERM_SERVICE_ROLE") {
	case "server":
		return "server"
	case "desktop":
		return "desktop"
	default:
		return ""
	}
}

func (s *Store) RuntimeInfo() RuntimeSummary {
	host, _ := os.Hostname()
	var activeJobs, activeSessions int
	if s != nil && s.DB != nil {
		_ = s.DB.QueryRow("SELECT count(*) FROM jobs WHERE node='local' AND state IN ('starting','running')").Scan(&activeJobs)
		_ = s.DB.QueryRow("SELECT count(*) FROM jobs WHERE node='local' AND persistent=1 AND state IN ('starting','running')").Scan(&activeSessions)
	}
	return RuntimeSummary{
		Hostname:      host,
		OS:            runtime.GOOS,
		Arch:          runtime.GOARCH,
		CPUs:          runtime.NumCPU(),
		Shell:         UserShell(),
		Version:       Version,
		ServiceRole:   serviceRole(),
		ActiveJobs:    activeJobs,
		ActiveSession: activeSessions,
		MaxActive:     MaxActive,
	}
}

type Node struct {
	Name        string   `json:"name"`
	Label       string   `json:"label"`
	Mode        string   `json:"mode"` // "ssh" | "reliable_ssh" | "tailscale" | "direct" | "ssh_tunnel"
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
	Lifetime    string   `json:"lifetime,omitempty"`
	AssistUntil int64    `json:"assist_until,omitempty"`
}

func (n Node) IsCallback() bool { return n.Mode == "callback_terminal" || n.Mode == "callback_gateway" }
func (n Node) IsGateway() bool {
	return !n.IsNativeSSH() && n.Mode != "callback_terminal" && n.Mode != "local"
}

func (n Node) IsNativeSSH() bool {
	return n.Mode == "ssh" || n.Mode == "reliable_ssh"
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
	return []Workspace{{
		Name:     "remote",
		Root:     root,
		Shell:    true,
		Programs: []string{},
	}}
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
	DefaultCwd  string   `json:"default_cwd,omitempty"`
	RemotePort  int      `json:"remote_port,omitempty"`
	Token       string   `json:"token,omitempty"`
	Tags        []string `json:"tags,omitempty"`
}

type NodeView struct {
	Node
	IsLocal     bool            `json:"is_local"`
	Online      bool            `json:"online"`
	LatencyMs   int64           `json:"latency_ms"`
	State       string          `json:"state"`
	ConnState   string          `json:"conn_state,omitempty"`
	Message     string          `json:"message,omitempty"`
	Runtime     *RuntimeSummary `json:"runtime,omitempty"`
	Workspaces  []Workspace     `json:"workspaces,omitempty"`
	SudoEnabled bool            `json:"sudo_enabled"`
}

type TailnetPeer struct {
	HostName     string   `json:"hostname"`
	DNSName      string   `json:"dns_name"`
	OS           string   `json:"os"`
	TailscaleIPs []string `json:"tailscale_ips"`
	Online       bool     `json:"online"`
}

type TailscaleInfo struct {
	Installed       bool          `json:"installed"`
	BinaryPath      string        `json:"binary_path,omitempty"`
	BackendState    string        `json:"backend_state"`
	SelfHostName    string        `json:"self_hostname,omitempty"`
	SelfDNSName     string        `json:"self_dns_name,omitempty"`
	SelfIPs         []string      `json:"self_ips,omitempty"`
	ScopedMCPURL    string        `json:"scoped_mcp_url"`
	ScopedMCPPort   int           `json:"scoped_mcp_port"`
	FunnelCommand   string        `json:"funnel_command"`
	ServeCommand    string        `json:"serve_command"`
	ApertureSnippet string        `json:"aperture_snippet"`
	Peers           []TailnetPeer `json:"peers"`
}

const DefaultScopedMCPPort = 18781

var (
	tailscaleCGNAT = netip.MustParsePrefix("100.64.0.0/10")
	tailscaleULA   = netip.MustParsePrefix("fd7a:115c:a1e0::/48")
)

func IsTailscaleIP(ip net.IP) bool {
	if ip == nil {
		return false
	}
	addr, ok := netip.AddrFromSlice(ip)
	if !ok {
		return false
	}
	addr = addr.Unmap()
	return tailscaleCGNAT.Contains(addr) || tailscaleULA.Contains(addr)
}

type sshTunnel struct {
	localPort int
	cmd       *exec.Cmd
}

type SSHPool struct {
	mu      sync.Mutex
	tunnels map[string]*sshTunnel
	reverse map[string]*reverseTunnel
}

func NewSSHPool() *SSHPool {
	return &SSHPool{tunnels: map[string]*sshTunnel{}}
}

func (p *SSHPool) CloseAll() {
	if p == nil {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	for k, t := range p.reverse {
		if t.cmd.Process != nil {
			_ = t.cmd.Process.Kill()
		}
		delete(p.reverse, k)
	}
	for k, t := range p.tunnels {
		if t.cmd != nil && t.cmd.Process != nil {
			_ = t.cmd.Process.Kill()
		}
		delete(p.tunnels, k)
	}
}

func (p *SSHPool) Stop(name string) {
	if p == nil {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if t := p.reverse[name]; t != nil {
		if t.cmd.Process != nil {
			_ = t.cmd.Process.Kill()
		}
		delete(p.reverse, name)
	}
	if t, ok := p.tunnels[name]; ok {
		if t.cmd != nil && t.cmd.Process != nil {
			_ = t.cmd.Process.Kill()
		}
		delete(p.tunnels, name)
	}
}

func (p *SSHPool) Ensure(n Node) (string, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if cur, ok := p.tunnels[n.Name]; ok && cur.cmd != nil && cur.cmd.ProcessState == nil {
		conn, err := net.DialTimeout("tcp", fmt.Sprintf("127.0.0.1:%d", cur.localPort), 250*time.Millisecond)
		if err == nil {
			_ = conn.Close()
			return fmt.Sprintf("http://127.0.0.1:%d", cur.localPort), nil
		}
		if cur.cmd.Process != nil {
			_ = cur.cmd.Process.Kill()
		}
		delete(p.tunnels, n.Name)
	}
	sshBin, err := executable("ssh")
	if err != nil {
		return "", errors.New("未找到本机 ssh 客户端")
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return "", err
	}
	localPort := ln.Addr().(*net.TCPAddr).Port
	_ = ln.Close()

	sshPort := n.SSHPort
	if sshPort <= 0 {
		sshPort = 22
	}
	remotePort := n.RemotePort
	if remotePort <= 0 {
		remotePort = 18780
	}
	spec := fmt.Sprintf("127.0.0.1:%d:127.0.0.1:%d", localPort, remotePort)
	cmd := exec.Command(
		sshBin,
		"-N",
		"-o", "BatchMode=yes",
		"-o", "ExitOnForwardFailure=yes",
		"-o", "ConnectTimeout=4",
		"-o", "ServerAliveInterval=15",
		"-p", strconv.Itoa(sshPort),
		"-L", spec,
		n.SSHTarget,
	)
	cmd.Env = cleanEnv()
	if err := cmd.Start(); err != nil {
		return "", fmt.Errorf("启动 SSH 隧道失败：%w", err)
	}
	go func() { _ = cmd.Wait() }()
	for range 20 {
		conn, e := net.DialTimeout("tcp", fmt.Sprintf("127.0.0.1:%d", localPort), 150*time.Millisecond)
		if e == nil {
			_ = conn.Close()
			p.tunnels[n.Name] = &sshTunnel{localPort: localPort, cmd: cmd}
			return fmt.Sprintf("http://127.0.0.1:%d", localPort), nil
		}
		time.Sleep(120 * time.Millisecond)
	}
	if cmd.Process != nil {
		_ = cmd.Process.Kill()
	}
	return "", errors.New("SSH 隧道握手超时，请检查免密公钥与远端 Magterm 服务状态")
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
			mode = "tailscale"
		}
	}
	if !slices.Contains([]string{"ssh", "reliable_ssh", "tailscale", "direct", "ssh_tunnel"}, mode) {
		return Node{}, "", errors.New("连接模式须为 ssh、reliable_ssh、tailscale、direct 或 ssh_tunnel")
	}
	rawURL := strings.TrimRight(strings.TrimSpace(v.URL), "/")
	sshPort := v.SSHPort
	if sshPort < 0 || sshPort > 65535 {
		return Node{}, "", errors.New("SSH 端口无效")
	}
	remotePort := v.RemotePort
	if remotePort <= 0 {
		remotePort = 18780
	}
	defaultCwd := strings.TrimSpace(v.DefaultCwd)
	if defaultCwd == "" {
		defaultCwd = "~"
	}
	sshIdentity := strings.TrimSpace(v.SSHIdentity)
	sshConfig := strings.TrimSpace(v.SSHConfig)

	isNativeSSH := mode == "ssh" || mode == "reliable_ssh"
	if isNativeSSH {
		if sshTarget == "" || strings.HasPrefix(sshTarget, "-") || strings.ContainsAny(sshTarget, " \t\r\n") {
			return Node{}, "", errors.New("请填写有效的 SSH 目标（如 macserver 或 xuciro@100.111.230.94）")
		}
		if sshPort > 0 && sshPort != 22 {
			rawURL = fmt.Sprintf("%s://%s:%d", mode, sshTarget, sshPort)
		} else {
			rawURL = fmt.Sprintf("%s://%s", mode, sshTarget)
		}
		requireToken = false
	} else if mode == "ssh_tunnel" {
		if sshTarget == "" || strings.HasPrefix(sshTarget, "-") || strings.ContainsAny(sshTarget, " \t\r\n") {
			return Node{}, "", errors.New("请填写有效的 SSH 目标")
		}
		p := sshPort
		if p <= 0 {
			p = 22
		}
		if rawURL == "" {
			rawURL = fmt.Sprintf("ssh-tunnel://%s:%d->127.0.0.1:%d", sshTarget, p, remotePort)
		}
	} else {
		u, e := url.Parse(rawURL)
		if e != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			return Node{}, "", errors.New("请填写有效的节点 HTTP/HTTPS 地址（如 http://100.64.0.8:18780）")
		}
	}

	tok := strings.TrimSpace(v.Token)
	if requireToken && len(tok) < 8 {
		return Node{}, "", errors.New("请提供远端 Magterm 网关节点的访问令牌")
	}
	tags := make([]string, 0, len(v.Tags))
	for _, t := range v.Tags {
		t = strings.TrimSpace(t)
		if t != "" && !slices.Contains(tags, t) && len(tags) < 12 {
			tags = append(tags, t)
		}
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
		RemotePort:  remotePort,
		Tags:        tags,
		Created:     time.Now().UnixMilli(),
	}, tok, nil
}

func (s *Store) AddNode(p Principal, v NodeCreate) (Node, error) {
	if !p.Admin {
		return Node{}, ErrDenied
	}
	n, tok, err := normalizeNodeInput(v, true)
	if err != nil {
		return Node{}, err
	}
	rawTags, _ := json.Marshal(n.Tags)
	dir := filepath.Dir(s.nodeTokenPath(n.Name))
	if err := os.MkdirAll(filepath.Dir(dir), 0700); err != nil {
		return Node{}, err
	}
	if err := os.Mkdir(dir, 0700); err != nil {
		return Node{}, errors.New("节点名称已存在或无法创建节点目录")
	}
	committed := false
	defer func() {
		if !committed {
			_ = os.RemoveAll(dir)
		}
	}()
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
	if _, err = tx.Exec(
		"INSERT INTO nodes(name,label,mode,url,ssh_target,ssh_port,ssh_identity,ssh_config,default_cwd,remote_port,tags,created) VALUES(?,?,?,?,?,?,?,?,?,?,?,?)",
		n.Name, n.Label, n.Mode, n.URL, n.SSHTarget, n.SSHPort, n.SSHIdentity, n.SSHConfig, n.DefaultCwd, n.RemotePort, string(rawTags), n.Created,
	); err != nil {
		return Node{}, errors.New("节点已存在或无法保存")
	}
	if _, err = tx.Exec("INSERT INTO audit(at,actor,action,target) VALUES(?,?,?,?)", n.Created, p.Name, "node.create", n.Name); err != nil {
		return Node{}, err
	}
	if err = tx.Commit(); err != nil {
		return Node{}, err
	}
	committed = true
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
	if existing.IsCallback() {
		if v.Mode != existing.Mode {
			return Node{}, errors.New("回连设备不可修改连接类型")
		}
		label := strings.TrimSpace(v.Label)
		if label == "" {
			label = name
		}
		if utf8.RuneCountInString(label) > 80 {
			return Node{}, errors.New("名称过长")
		}
		if _, err = s.DB.Exec("UPDATE nodes SET label=? WHERE name=?", label, name); err != nil {
			return Node{}, err
		}
		existing.Label = label
		return existing, nil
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
		pTok := s.nodeTokenPath(name)
		_ = os.MkdirAll(filepath.Dir(pTok), 0700)
		_ = os.WriteFile(pTok, []byte(tok+"\n"), 0600)
	}
	if s.SSH != nil {
		s.SSH.Stop(name)
	}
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
	existing, _ := s.Node(name)
	var relayStop RelayDevice
	var callbackBinding string
	if existing.AssistUntil > 0 {
		_ = s.DB.QueryRow("SELECT digest FROM callback_peers WHERE name=?", name).Scan(&callbackBinding)
		relayStop, _ = s.RelayDevice(name)
	}
	res, err := s.DB.Exec("DELETE FROM nodes WHERE name=? AND EXISTS(SELECT 1 FROM node_identity WHERE name=? AND id=?)", name, name, existing.Identity)
	if err != nil {
		return err
	}
	affected, _ := res.RowsAffected()
	if affected == 0 {
		return ErrNotFound
	}
	if callbackBinding != "" {
		s.Callbacks.Revoke(callbackBinding)
	}
	if s.SSH != nil {
		s.SSH.Stop(name)
	}
	if s.Mux != nil {
		s.Mux.Stop(name, &existing)
	}
	s.FleetStatus.Forget(name)
	s.RemoveReverseSSHLink(name)
	s.RemoveGeneratedSSHIdentity(existing.SSHIdentity)
	_ = os.RemoveAll(filepath.Dir(s.nodeTokenPath(name)))
	_ = s.Audit(p.Name, "node.delete", name)
	if relayStop.Binding != "" {
		s.NotifyAssistanceStop(relayStop)
	}
	return nil
}

const nodeSelectCols = "name,label,mode,url,ssh_target,ssh_port,ssh_identity,ssh_config,default_cwd,remote_port,tags,created,(SELECT id FROM node_identity WHERE name=nodes.name),COALESCE((SELECT lifetime FROM callback_peers WHERE name=nodes.name),''),COALESCE((SELECT assist_until FROM callback_peers WHERE name=nodes.name),0)"

func scanNode(row interface{ Scan(...any) error }) (Node, error) {
	var n Node
	var rawTags string
	err := row.Scan(
		&n.Name, &n.Label, &n.Mode, &n.URL, &n.SSHTarget, &n.SSHPort,
		&n.SSHIdentity, &n.SSHConfig, &n.DefaultCwd, &n.RemotePort, &rawTags, &n.Created, &n.Identity, &n.Lifetime, &n.AssistUntil,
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
	if n.IsCallback() {
		return "http://callback.invalid", "", nil
	}
	if n.IsNativeSSH() {
		return "", "", errors.New("原生 SSH 节点由本机引擎直接执行，无需 HTTP 网关转发")
	}
	tok, err := s.readNodeToken(name)
	if err != nil {
		return "", "", err
	}
	if n.Mode == "ssh_tunnel" {
		if s.SSH == nil {
			return "", "", errors.New("SSH 隧道池未初始化")
		}
		base, e := s.SSH.Ensure(n)
		return base, tok, e
	}
	return strings.TrimRight(n.URL, "/"), tok, nil
}

func (s *Store) ProbeOneNode(ctx context.Context, n Node) (result NodeView) {
	defer func() { s.FleetStatus.Remember(result) }()
	if n.IsNativeSSH() {
		sudoEn := s.NodeSudoEnabled(n.Name)
		view := NodeView{Node: n, State: "offline", ConnState: ConnStateOffline, SudoEnabled: sudoEn}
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
		modeTag := "Native SSH"
		if n.Mode == "reliable_ssh" {
			modeTag = "Reliable SSH"
		}
		view.Message = fmt.Sprintf("%s · 复用 %dms", modeTag, rtt)
		return view
	}

	sudoEn := s.NodeSudoEnabled(n.Name)
	view := NodeView{Node: n, State: "offline", ConnState: ConnStateOffline, SudoEnabled: sudoEn}
	t0 := time.Now()
	base, tok, err := s.ResolveNodeEndpoint(n.Name)
	if err != nil {
		view.Message = err.Error()
		return view
	}
	client := s.NodeHTTPClient(n, 1800*time.Millisecond)
	doGet := func(path string, target any) (int, error) {
		req, e := http.NewRequestWithContext(ctx, http.MethodGet, base+path, nil)
		if e != nil {
			return 0, e
		}
		req.Header.Set("Authorization", "Bearer "+tok)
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
	view.LatencyMs = time.Since(t0).Milliseconds()
	if err != nil {
		if code == 401 || code == 403 {
			view.State = "auth_error"
			view.Message = "节点认证被拒绝，请检查访问令牌"
		} else {
			view.State = "offline"
			view.Message = "节点不可达：" + err.Error()
		}
		return view
	}
	var ws []Workspace
	_, _ = doGet("/api/v1/workspaces", &ws)
	view.Online = true
	view.State = "online"
	view.ConnState = ConnStateReady
	view.Runtime = &rt
	view.Workspaces = ws
	view.Message = fmt.Sprintf("在线 · %dms", view.LatencyMs)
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
	slots := make(chan struct{}, 8)
	for i, item := range filtered {
		wg.Add(1)
		go func(idx int, node Node) {
			defer wg.Done()
			select {
			case slots <- struct{}{}:
				defer func() { <-slots }()
			case <-ctx.Done():
				remoteViews[idx] = NodeView{Node: node, State: "unknown", Message: "探测已取消"}
				return
			}
			cctx, cancel := context.WithTimeout(ctx, 3500*time.Millisecond)
			defer cancel()
			remoteViews[idx] = s.ProbeOneNode(cctx, node)
		}(i, item)
	}
	wg.Wait()
	out = append(out, remoteViews...)
	return out, nil
}

func findTailscaleBinary() string {
	candidates := []string{
		"/Applications/Tailscale.app/Contents/MacOS/Tailscale",
		"/opt/homebrew/bin/tailscale",
		"/usr/local/bin/tailscale",
		"/usr/bin/tailscale",
	}
	for _, c := range candidates {
		if st, err := os.Stat(c); err == nil && !st.IsDir() && st.Mode()&0111 != 0 {
			return c
		}
	}
	if p, err := executable("tailscale"); err == nil {
		return p
	}
	return ""
}

func InspectTailscale(scopedPort int) TailscaleInfo {
	if scopedPort <= 0 {
		scopedPort = DefaultScopedMCPPort
	}
	scopedLocal := fmt.Sprintf("http://127.0.0.1:%d/mcp", scopedPort)
	info := TailscaleInfo{
		BackendState:  "NotInstalled",
		ScopedMCPPort: scopedPort,
		ScopedMCPURL:  scopedLocal,
		FunnelCommand: fmt.Sprintf("tailscale funnel --bg http://127.0.0.1:%d", scopedPort),
		ServeCommand:  fmt.Sprintf("tailscale serve --bg http://127.0.0.1:%d", scopedPort),
		Peers:         []TailnetPeer{},
	}
	bin := findTailscaleBinary()
	if bin == "" {
		info.ApertureSnippet = fmt.Sprintf("# Tailscale Aperture MCP 聚合示例（仅接受开启了“远程网络入口权限”的 mt_ 令牌）\nmcp_servers:\n  - name: magterm-mac\n    url: %s\n    auth_header: \"Bearer <mt_客户端令牌>\"", scopedLocal)
		return info
	}
	info.Installed = true
	info.BinaryPath = bin

	ctx, cancel := context.WithTimeout(context.Background(), 1500*time.Millisecond)
	defer cancel()
	cmd := exec.CommandContext(ctx, bin, "status", "--json")
	cmd.Env = cleanEnv()
	raw, err := cmd.Output()
	if err != nil {
		info.BackendState = "Stopped"
	} else {
		var st struct {
			BackendState string `json:"BackendState"`
			Self         struct {
				HostName     string   `json:"HostName"`
				DNSName      string   `json:"DNSName"`
				TailscaleIPs []string `json:"TailscaleIPs"`
			} `json:"Self"`
			Peer map[string]struct {
				HostName     string   `json:"HostName"`
				DNSName      string   `json:"DNSName"`
				OS           string   `json:"OS"`
				TailscaleIPs []string `json:"TailscaleIPs"`
				Online       bool     `json:"Online"`
			} `json:"Peer"`
		}
		if json.Unmarshal(raw, &st) == nil {
			info.BackendState = st.BackendState
			info.SelfHostName = st.Self.HostName
			info.SelfDNSName = strings.TrimSuffix(st.Self.DNSName, ".")
			info.SelfIPs = st.Self.TailscaleIPs
			for _, peer := range st.Peer {
				info.Peers = append(info.Peers, TailnetPeer{
					HostName:     peer.HostName,
					DNSName:      strings.TrimSuffix(peer.DNSName, "."),
					OS:           peer.OS,
					TailscaleIPs: peer.TailscaleIPs,
					Online:       peer.Online,
				})
			}
			slices.SortFunc(info.Peers, func(a, b TailnetPeer) int {
				if a.Online != b.Online {
					if a.Online {
						return -1
					}
					return 1
				}
				return strings.Compare(a.HostName, b.HostName)
			})
		}
	}
	mcpTarget := scopedLocal
	if info.SelfDNSName != "" {
		mcpTarget = "https://" + info.SelfDNSName + "/mcp"
	}
	host := info.SelfHostName
	if host == "" {
		host = "node"
	}
	info.ApertureSnippet = fmt.Sprintf("# Tailscale Aperture 专用受限 MCP 入口（与管理端口物理隔离）\nmcp_servers:\n  - name: magterm-%s\n    url: %s\n    auth_header: \"Bearer <已开启远程入口权限的 mt_ 令牌>\"", host, mcpTarget)
	return info
}
