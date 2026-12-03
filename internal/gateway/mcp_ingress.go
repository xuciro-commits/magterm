package gateway

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"sync"

	"magterm/internal/engine"
	"magterm/internal/relay"
)

type AgentBridgeView struct {
	Kind    string `json:"kind"` // "relay" | "embedded" | "local"
	Label   string `json:"label"`
	BaseURL string `json:"base_url"`
	Online  bool   `json:"online"`
	Message string `json:"message,omitempty"`
}

type MCPIngressStatus struct {
	IngressID     string            `json:"ingress_id"`
	ActiveClients int               `json:"active_clients"`
	Bridges       []AgentBridgeView `json:"bridges"`
	Tokens        map[string]string `json:"tokens,omitempty"`
}

// MCPIngressManager bridges Northbound Agents -> Gateway over the exact same
// stateless Relay used for Southbound Gateway -> Equipment, keeping zero extra state.
type MCPIngressManager struct {
	store      *engine.Store
	handler    http.Handler
	scopedPort int
	embedded   *EmbeddedRelay
	slotNotify chan struct{}

	mu         sync.Mutex
	rootCtx    context.Context
	activeAddr string
	cancelRun  context.CancelFunc
	online     bool
	ingressID  string
	lastErr    string
}

func NewMCPIngressManager(store *engine.Store, baseURL string, scopedPort int, embedded *EmbeddedRelay) *MCPIngressManager {
	if scopedPort <= 0 {
		scopedPort = engine.DefaultScopedMCPPort
	}
	var id string
	if fk, err := store.FabricKey(); err == nil {
		id = relay.MCPIngressID(fk.PubHex)
	}
	m := &MCPIngressManager{
		store:      store,
		scopedPort: scopedPort,
		embedded:   embedded,
		slotNotify: make(chan struct{}, 1),
		ingressID:  id,
	}
	m.handler = NewScopedMCPHandlerWithHook(store, baseURL, m.Reconcile)
	if embedded != nil {
		embedded.BindScopedMCP(m.handler)
	}
	RegisterShortJoinHook(store.Dir, func() {
		m.notifySlots()
		m.Reconcile()
	})
	return m
}

func (m *MCPIngressManager) notifySlots() {
	if m == nil || m.slotNotify == nil {
		return
	}
	select {
	case m.slotNotify <- struct{}{}:
	default:
	}
}

func (m *MCPIngressManager) Start(ctx context.Context) {
	m.mu.Lock()
	m.rootCtx = ctx
	m.mu.Unlock()
	m.Reconcile()
}

func (m *MCPIngressManager) Close() {
	m.mu.Lock()
	if m.cancelRun != nil {
		m.cancelRun()
		m.cancelRun = nil
	}
	m.activeAddr = ""
	m.online = false
	m.mu.Unlock()
}

func (m *MCPIngressManager) countRemoteClients() (int, map[string]string) {
	clients, err := m.store.Clients(engine.Admin)
	if err != nil {
		return 0, nil
	}
	n := 0
	toks := map[string]string{}
	for _, c := range clients {
		if !c.Revoked && c.Grants.AllowRemoteIngress {
			n++
			if t, e := engine.ReadRemoteIngressToken(m.store.Dir, c.Name); e == nil && t != "" {
				toks[c.Name] = t
			}
		}
	}
	return n, toks
}

func (m *MCPIngressManager) Reconcile() {
	if m == nil {
		return
	}
	count, _ := m.countRemoteClients()
	mobileOn := ShouldKeepMobileIngressTunnel(m.store.Dir)
	shortJoinOn := HasActiveShortJoinClaim(m.store.Dir)
	shortJoinRelay := ActiveShortJoinRelay(m.store.Dir)
	relayAddr := strings.TrimSpace(m.store.RelayAddress())
	wantAddr := ""
	if (count > 0 || mobileOn || shortJoinOn) && relayAddr != "" {
		wantAddr = relayAddr
	} else if shortJoinRelay != "" && (m.embedded == nil || m.embedded.Status().URL != shortJoinRelay) {
		wantAddr = shortJoinRelay
	}

	m.mu.Lock()
	defer m.mu.Unlock()
	if m.rootCtx == nil {
		return
	}
	if wantAddr == m.activeAddr {
		return
	}
	if m.cancelRun != nil {
		m.cancelRun()
		m.cancelRun = nil
	}
	m.activeAddr = wantAddr
	m.online = false
	m.lastErr = ""
	if wantAddr == "" {
		return
	}
	fk, err := m.store.FabricKey()
	if err != nil {
		m.lastErr = err.Error()
		return
	}
	m.ingressID = relay.MCPIngressID(fk.PubHex)
	runCtx, cancel := context.WithCancel(m.rootCtx)
	m.cancelRun = cancel
	addr := wantAddr
	slotSrc := func() []relay.JoinSlotAnnouncement {
		return ActiveShortJoinSlots(m.store.Dir)
	}
	go func() {
		_ = relay.RunMCPIngressClientWithSlots(runCtx, addr, fk, m.handler, slotSrc, m.slotNotify, func(online bool, id string, e error) {
			m.mu.Lock()
			if m.activeAddr == addr {
				m.online = online
				if id != "" {
					m.ingressID = id
				}
				if e != nil {
					m.lastErr = e.Error()
				} else {
					m.lastErr = ""
				}
			}
			m.mu.Unlock()
		})
	}()
}

func (m *MCPIngressManager) Status() MCPIngressStatus {
	count, toks := m.countRemoteClients()
	relayAddr := strings.TrimSpace(m.store.RelayAddress())

	m.mu.Lock()
	id := m.ingressID
	online := m.online
	lastErr := m.lastErr
	m.mu.Unlock()
	if id == "" {
		if fk, err := m.store.FabricKey(); err == nil {
			id = relay.MCPIngressID(fk.PubHex)
		}
	}

	var bridges []AgentBridgeView
	if relayAddr != "" && id != "" {
		pubBase := relay.PublicMCPBase(relayAddr)
		msg := "等待启用远程 MCP 智能体后自动挂载"
		if count > 0 || online {
			if online {
				msg = "公网中继反向通道已就绪"
			} else if lastErr != "" {
				msg = lastErr
			} else {
				msg = "正在连接公网中继…"
			}
		}
		bridges = append(bridges, AgentBridgeView{
			Kind:    "relay",
			Label:   "公网中继 MCP 桥",
			BaseURL: pubBase + "/mcp/" + id,
			Online:  online,
			Message: msg,
		})
	}
	if m.embedded != nil {
		est := m.embedded.Status()
		if est.Enabled && est.URL != "" {
			bridges = append(bridges, AgentBridgeView{
				Kind:    "embedded",
				Label:   "本机内置 HTTPS 桥",
				BaseURL: relay.PublicMCPBase(est.URL) + "/mcp",
				Online:  true,
				Message: fmt.Sprintf("监听 :%d · 公网或内网 HTTPS 直连", est.Port),
			})
		}
	}
	bridges = append(bridges, AgentBridgeView{
		Kind:    "local",
		Label:   "本机 / 内网直连受限口",
		BaseURL: fmt.Sprintf("http://127.0.0.1:%d/mcp", m.scopedPort),
		Online:  true,
		Message: "同机、局域网或 Tailscale 直连",
	})

	return MCPIngressStatus{
		IngressID:     id,
		ActiveClients: count,
		Bridges:       bridges,
		Tokens:        toks,
	}
}

func (s Server) registerMCPIngressRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/v1/mcp-ingress", s.auth(func(w http.ResponseWriter, r *http.Request, p engine.Principal) {
		if !p.Admin {
			fail(w, engine.ErrDenied)
			return
		}
		if s.MCPIngress == nil {
			mgr := NewMCPIngressManager(s.Store, s.BaseURL, s.ScopedMCPPort, s.EmbeddedRelay)
			write(w, 200, mgr.Status())
			return
		}
		write(w, 200, s.MCPIngress.Status())
	}))
	mux.HandleFunc("POST /api/v1/clients/{name}/rotate-token", s.auth(func(w http.ResponseWriter, r *http.Request, p engine.Principal) {
		if !p.Admin {
			fail(w, engine.ErrDenied)
			return
		}
		tok, err := s.Store.RotateClientToken(p, r.PathValue("name"))
		if err == nil && s.MCPIngress != nil {
			s.MCPIngress.Reconcile()
		}
		respond(w, map[string]string{"token": tok}, err)
	}))
}
