package tunnel

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"magterm/internal/engine"
)

type Status struct {
	RuntimeRevision string             `json:"runtime_revision,omitempty"`
	State           string             `json:"state"`
	Healthy         bool               `json:"healthy"`
	Ready           bool               `json:"ready"`
	Message         string             `json:"message,omitempty"`
	Evidence        ConnectionEvidence `json:"evidence"`
}
type View struct {
	engine.Tunnel
	Status
}
type Driver interface {
	Available() bool
	Start(engine.Tunnel) error
	Stop(engine.Tunnel) error
	Status(engine.Tunnel) Status
}
type Manager struct {
	Store        *engine.Store
	Driver       Driver
	mu           sync.Mutex
	generationMu sync.Mutex
	generations  map[string]generationSample
}

func New(s *engine.Store, base string) *Manager {
	return &Manager{Store: s, Driver: newNative(s.Dir, base)}
}
func (m *Manager) Available() bool { return m.Driver.Available() }
func (m *Manager) view(t engine.Tunnel) View {
	st := m.Driver.Status(t)
	if t.Enabled && !t.Revoked {
		st = m.withObservation(t.Name, st)
	}

	if !t.Enabled || t.Revoked {
		if st.State == "stopped" {
			if t.Revoked {
				st.State = "revoked"
			}
		} else {
			st = Status{State: "error", Message: "隧道停止尚未确认，请重试停止或撤销"}
		}
	} else if st.State == "stopped" {
		st = Status{State: "error", Message: "隧道服务未启动；可点击启动重试"}
	}
	return View{Tunnel: t, Status: st}
}
func (m *Manager) List(p engine.Principal) ([]View, error) {
	ts, e := m.Store.Tunnels(p)
	if e != nil {
		return nil, e
	}
	out := make([]View, 0, len(ts))
	for _, t := range ts {
		out = append(out, m.view(t))
	}
	return out, nil
}
func (m *Manager) Create(p engine.Principal, v engine.TunnelCreate) (View, error) {
	if !p.Admin {
		return View{}, engine.ErrDenied
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if !m.Available() {
		return View{}, errors.New("未安装或不支持 OpenAI tunnel-client，请先安装官方客户端")
	}
	t, e := m.Store.CreateTunnel(p, v)
	if e != nil {
		return View{}, e
	}
	if e = m.Driver.Start(t); e != nil {
		return View{Tunnel: t, Status: Status{State: "error", Message: e.Error()}}, nil
	}
	return m.view(t), nil
}
func (m *Manager) Set(p engine.Principal, name string, enabled bool) (View, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if enabled && !m.Available() {
		return View{}, errors.New("OpenAI tunnel-client 不可用")
	}
	if e := m.Store.EnableTunnel(p, name, enabled); e != nil {
		return View{}, e
	}
	t, e := m.Store.Tunnel(p, name)
	if e != nil {
		return View{}, e
	}
	m.Store.MCP.Reset(name)
	if enabled {
		e = m.Driver.Start(t)
	} else {
		e = m.Driver.Stop(t)
	}
	if e != nil {
		return View{Tunnel: t, Status: Status{State: "error", Message: e.Error()}}, nil
	}
	return m.view(t), nil
}
func (m *Manager) Rotate(p engine.Principal, name, key string) (View, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	t, e := m.Store.Tunnel(p, name)
	if e != nil {
		return View{}, e
	}
	if t.Revoked {
		return View{}, engine.ErrDenied
	}
	if !m.Available() {
		return View{}, errors.New("OpenAI tunnel-client 不可用")
	}
	m.Store.MCP.Reset(name)
	if e = m.Store.RotateTunnelKey(p, name, key); e != nil {
		return View{}, e
	}
	if e = m.Driver.Stop(t); e != nil {
		return View{Tunnel: t, Status: Status{State: "error", Message: e.Error()}}, nil
	}
	if e = m.Store.EnableTunnel(p, name, true); e != nil {
		return View{}, e
	}
	t.Enabled = true
	if e = m.Driver.Start(t); e != nil {
		return View{Tunnel: t, Status: Status{State: "error", Message: e.Error()}}, nil
	}
	return m.view(t), nil
}
func (m *Manager) Revoke(p engine.Principal, name string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.revokeLocked(p, name)
}
func (m *Manager) revokeLocked(p engine.Principal, name string) error {
	t, e := m.Store.Tunnel(p, name)
	if errors.Is(e, engine.ErrNotFound) {
		return m.Store.Revoke(p, name)
	}
	if e != nil {
		return e
	}
	m.Store.MCP.Reset(name)
	if e = m.Store.Revoke(p, name); e != nil {
		return e
	}
	if e = m.Store.EnableTunnel(p, name, false); e != nil {
		return e
	}
	if e = m.Driver.Stop(t); e != nil {
		return e
	}
	for _, f := range []string{"runtime.key", "mcp.token"} {
		if e = os.Remove(filepath.Join(m.Store.TunnelDir(name), f)); e != nil && !errors.Is(e, os.ErrNotExist) {
			return e
		}
	}
	return nil
}
func (m *Manager) Delete(p engine.Principal, name string) error {
	if !p.Admin {
		return engine.ErrDenied
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if e := m.revokeLocked(p, name); e != nil {
		return e
	}
	return m.Store.ArchiveClient(p, name)
}
func (m *Manager) Edit(p engine.Principal, name, label, workspace string) error {
	return m.EditWithGrants(p, name, label, workspace, nil)
}
func (m *Manager) EditWithGrants(p engine.Principal, name, label, workspace string, grants *engine.ClientGrants) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.Store.EditClientWithGrants(p, name, label, workspace, grants)
}
func (m *Manager) Reconcile() {
	m.mu.Lock()
	defer m.mu.Unlock()
	ts, e := m.Store.Tunnels(engine.Admin)
	if e != nil {
		return
	}
	for _, t := range ts {
		var err error
		if t.Enabled && !t.Revoked {
			err = m.Driver.Start(t)
		} else {
			err = m.Driver.Stop(t)
		}
		if err != nil {
			log.Printf("magterm: tunnel %q reconcile: %v", t.Name, err)
		}
	}
}

type native struct{ root, base, bin, exe string }

func newNative(root, base string) *native {
	n := &native{root: root, base: base}
	n.exe, _ = os.Executable()
	for _, p := range []string{"/opt/homebrew/bin/tunnel-client", "/usr/local/bin/tunnel-client", "/usr/bin/tunnel-client"} {
		if st, e := os.Stat(p); e == nil && st.Mode().IsRegular() && st.Mode()&0111 != 0 {
			n.bin = p
			break
		}
	}
	return n
}
func (n *native) dir(t engine.Tunnel) string {
	return filepath.Join(n.root, "integrations", "chatgpt", t.Name)
}
func (n *native) label(t engine.Tunnel) string {
	h := sha256.Sum256([]byte(n.root + "\x00" + t.Name))
	return "dev.magterm.chatgpt." + hex.EncodeToString(h[:12])
}
func (n *native) profile(t engine.Tunnel) string    { return filepath.Join(n.dir(t), "profile.yaml") }
func (n *native) healthFile(t engine.Tunnel) string { return filepath.Join(n.dir(t), "health.url") }
func quoted(s string) string                        { b, _ := json.Marshal(s); return string(b) }
func shellQuote(s string) string                    { return "'" + strings.ReplaceAll(s, "'", "'\"'\"'") + "'" }
func (n *native) profileBytes(t engine.Tunnel) []byte {
	dir := n.dir(t)
	return []byte(fmt.Sprintf("config_version: 1\ncontrol_plane:\n  base_url: \"https://api.openai.com\"\n  tunnel_id: %s\n  api_key: %s\nhealth:\n  listen_addr: \"127.0.0.1:0\"\n  url_file: %s\nadmin_ui:\n  open_browser: false\nlog:\n  level: warn\n  format: json\nmcp:\n  commands:\n    - channel: main\n      command: %s\n", quoted(t.TunnelID), quoted("file:"+filepath.Join(dir, "runtime.key")), quoted(n.healthFile(t)), quoted(shellQuote(n.exe)+" mcp")))
}
func privateWrite(p string, b []byte) error {
	f, e := os.OpenFile(p, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0600)
	if e != nil {
		return e
	}
	defer f.Close()
	if e = f.Chmod(0600); e != nil {
		return e
	}
	_, e = f.Write(b)
	return e
}
func (n *native) health(t engine.Tunnel, pid int) Status {
	if n.bin == "" {
		return Status{State: "error", Message: "官方隧道客户端未安装"}
	}
	raw, e := os.ReadFile(n.healthFile(t))
	if e != nil {
		return Status{State: "starting", Message: "等待隧道健康端口"}
	}
	u, e := url.Parse(strings.TrimSpace(string(raw)))
	if e != nil || u.Scheme != "http" || u.User != nil || u.Path != "" || u.RawQuery != "" || u.Fragment != "" || net.ParseIP(u.Hostname()) == nil || !net.ParseIP(u.Hostname()).IsLoopback() || u.Port() == "" {
		return Status{State: "error", Message: "隧道健康地址无效"}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, n.bin, "health", "--json", "--require-control-plane-poll", "--url", u.String(), "--pid", strconv.Itoa(pid))
	cmd.Env = cleanEnv()
	b, runErr := cmd.Output()
	var h struct {
		Health struct {
			OK bool `json:"ok"`
		} `json:"healthz"`
		Ready struct {
			OK bool `json:"ok"`
		} `json:"readyz"`
		Poll struct {
			OK bool `json:"ok"`
		} `json:"control_plane_poll"`
	}
	if json.Unmarshal(b, &h) != nil {
		return Status{State: "starting", Message: "等待官方健康检查"}
	}
	if runErr == nil && h.Health.OK && h.Ready.OK && h.Poll.OK {
		return discoveryStatus(u.String())
	}
	return Status{State: "connecting", Healthy: h.Health.OK, Message: "等待 OpenAI 控制面成功轮询；请检查网络、隧道 ID 和运行时权限"}
}
func cleanEnv() []string {
	h, _ := os.UserHomeDir()
	return []string{"HOME=" + h, "PATH=/opt/homebrew/bin:/usr/local/bin:/usr/bin:/bin:/usr/sbin:/sbin", "LANG=en_US.UTF-8"}
}

func discoveryStatus(base string) Status {
	status := Status{State: "awaiting", Healthy: true, Ready: true, Message: "隧道在线；尚未确认 MCP 工具发现。", Evidence: ConnectionEvidence{ObservedAt: time.Now().UnixMilli()}}
	client := &http.Client{Timeout: time.Second, Transport: &http.Transport{Proxy: nil}, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	defer client.CloseIdleConnections()
	resp, e := client.Get(base + "/health?details=true")
	if e != nil {
		return status
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return status
	}
	var h struct {
		Runtime struct {
			StartedAt time.Time `json:"started_at"`
		} `json:"runtime"`
		Components struct {
			ResponseDelivery struct {
				Details struct {
					Completed        int       `json:"completed"`
					Accepted         int       `json:"accepted"`
					TerminalFailures int       `json:"terminal_failures"`
					LastCompleted    time.Time `json:"last_completed"`
				} `json:"details"`
			} `json:"response-delivery"`

			MCP struct {
				Details struct {
					ChildState      string `json:"child_state"`
					ChildGeneration string `json:"child_generation"`
					Initialize      struct {
						OK bool `json:"ok"`
					} `json:"initialize"`
					Tools struct {
						OK bool `json:"ok"`
					} `json:"tools_list"`
				} `json:"details"`
			} `json:"mcp"`
			Dispatcher struct {
				Details struct {
					Failures  int `json:"failures"`
					Completed int `json:"completed"`
					Active    int `json:"active"`
				} `json:"details"`
			} `json:"dispatcher"`
			Harpoon struct {
				Details struct {
					TargetCount int `json:"target_count"`
				} `json:"details"`
			} `json:"harpoon"`
		} `json:"components"`
	}
	if json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&h) != nil {
		return status
	}
	evi := &status.Evidence
	evi.ChildState = h.Components.MCP.Details.ChildState
	evi.ChildGeneration = h.Components.MCP.Details.ChildGeneration
	if !h.Runtime.StartedAt.IsZero() {
		evi.GenerationStartedAt = h.Runtime.StartedAt.UnixMilli()
	}
	evi.InitializeObserved = h.Components.MCP.Details.Initialize.OK
	evi.ToolsObserved = h.Components.MCP.Details.Tools.OK
	evi.Dispatched = h.Components.Dispatcher.Details.Completed
	evi.DispatchFailures = h.Components.Dispatcher.Details.Failures
	evi.Delivered = h.Components.ResponseDelivery.Details.Completed
	evi.DeliveryFailures = h.Components.ResponseDelivery.Details.TerminalFailures
	if !h.Components.ResponseDelivery.Details.LastCompleted.IsZero() {
		evi.LastDeliveredAt = h.Components.ResponseDelivery.Details.LastCompleted.UnixMilli()
	}
	return deriveStatus(status, engine.MCPObservation{})
}

// Evidence sources intentionally have separate semantics. Official aggregate
// delivery counters are not per-tool acknowledgements.
type ConnectionEvidence struct {
	ChildGeneration     string `json:"child_generation,omitempty"`
	EvidenceSince       int64  `json:"evidence_since,omitempty"`
	DiscoverObserved    bool   `json:"discover_observed"`
	ObservedAt          int64  `json:"observed_at,omitempty"`
	GenerationStartedAt int64  `json:"generation_started_at,omitempty"`
	ChildState          string `json:"child_state,omitempty"`
	InitializeObserved  bool   `json:"initialize_observed"`
	ToolsObserved       bool   `json:"tools_observed"`
	LastCallAt          int64  `json:"last_call_at,omitempty"`
	LastGatewayCallAt   int64  `json:"last_gateway_call_at,omitempty"`
	LastDeliveredAt     int64  `json:"last_delivered_at,omitempty"`
	Dispatched          int    `json:"dispatched"`
	DispatchFailures    int    `json:"dispatch_failures"`
	Delivered           int    `json:"delivered"`
	DeliveryFailures    int    `json:"delivery_failures"`
}

func deriveStatus(st Status, o engine.MCPObservation) Status {
	if !st.Healthy || !st.Ready {
		return st
	}
	e := &st.Evidence
	current := func(t int64) bool {
		return t > 0 && (max(e.GenerationStartedAt, e.EvidenceSince) == 0 || t >= max(e.GenerationStartedAt, e.EvidenceSince))
	}
	e.InitializeObserved = e.InitializeObserved || current(o.InitializedAt)
	e.DiscoverObserved = current(o.DiscoveredAt)
	e.ToolsObserved = e.ToolsObserved || current(o.ToolsListedAt)
	if current(o.LastCallAt) {
		e.LastCallAt = o.LastCallAt
	}
	if current(o.LastGatewayCallAt) {
		e.LastGatewayCallAt = o.LastGatewayCallAt
	}
	switch {
	case e.ChildState != "" && e.ChildState != "running":
		st.State = "awaiting"
		st.Message = "控制面在线，等待 MCP 子进程就绪"
	case e.LastCallAt > 0:
		st.State = "ready"
		st.Message = "已确认 MCP 调用返回；远端交付统计单独观测"
	case e.ToolsObserved:
		st.State = "ready"
		st.Message = "隧道在线，已确认 MCP 工具发现"
	case e.LastGatewayCallAt > 0 && e.Delivered > 0:
		st.State = "ready"
		st.Message = "已验证鉴权网关调用及隧道响应交付；工具发现尚未观测"
	case e.DispatchFailures > 0 && e.Delivered == 0:
		st.State = "discovery_failed"
		st.Message = "隧道在线，存在分发失败且尚无成功交付；请检查连接"
	default:
		st.State = "awaiting"
		st.Message = "隧道在线，等待工具发现或实际调用证据"
	}
	return st
}

type generationSample struct {
	id                string
	observedAt, since int64
}

func (m *Manager) withObservation(name string, st Status) Status {
	e := &st.Evidence
	if e.ChildGeneration != "" && e.ObservedAt > 0 {
		m.generationMu.Lock()
		if m.generations == nil {
			m.generations = map[string]generationSample{}
		}
		g := m.generations[name]
		if e.ObservedAt >= g.observedAt {
			if g.id != "" && g.id != e.ChildGeneration {
				g.since = e.ObservedAt
			}
			g.id = e.ChildGeneration
			g.observedAt = e.ObservedAt
			m.generations[name] = g
		}
		e.EvidenceSince = g.since
		m.generationMu.Unlock()
	}
	return deriveStatus(st, m.Store.MCP.Get(name))
}
