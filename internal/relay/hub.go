package relay

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
)

var (
	ErrInvalidRole      = errors.New("invalid relay role (must be controller or endpoint)")
	ErrInvalidSession   = errors.New("invalid rendezvous session id")
	ErrDuplicatePeer    = errors.New("peer role already connected for session")
	ErrRendezvousClosed = errors.New("rendezvous wait cancelled or timed out")
)

type pendingPeer struct {
	role   string
	conn   net.Conn
	paired chan net.Conn
}

type Hub struct {
	mu             sync.Mutex
	waiting        map[string]*pendingPeer
	agents         map[string]map[string]*liveAgent
	revoked        map[string]map[string]int64
	mcpIngresses   map[string][]*liveMCPIngress
	mcpStreams     map[string]*pendingMCPStream
	mcpWarmBudget  chan struct{} // idle/prewarming streams, at most 1/4 of admission capacity
	mcpWarmReady   atomic.Int64
	mcpWarmHits    atomic.Int64
	mcpColdDials   atomic.Int64
	joinSlots      map[string]joinSlotLease
	v2Rev          uint64
	v2Notify       chan struct{}
	activeSessions atomic.Int64
	totalRelayed   atomic.Int64
	connections    chan struct{}

	OnRawBytes func(sessionID, dir string, raw []byte)
}

func NewHub() *Hub { return NewHubWithCapacity(DefaultConnectionLimit) }
func NewHubWithCapacity(limit int) *Hub {
	if limit < 1 {
		limit = DefaultConnectionLimit
	}
	return &Hub{
		connections:   make(chan struct{}, limit),
		waiting:       make(map[string]*pendingPeer),
		agents:        make(map[string]map[string]*liveAgent),
		revoked:       make(map[string]map[string]int64),
		mcpIngresses:  make(map[string][]*liveMCPIngress),
		mcpStreams:    make(map[string]*pendingMCPStream),
		mcpWarmBudget: make(chan struct{}, limit/4),
		joinSlots:     make(map[string]joinSlotLease),
		v2Rev:         1,
		v2Notify:      make(chan struct{}),
	}
}

func (h *Hub) ActiveSessions() int64 { return h.activeSessions.Load() }

func (h *Hub) Pair(ctx context.Context, sessionID, role string, conn net.Conn) error {
	sessionID = strings.TrimSpace(sessionID)
	if sessionID == "" || len(sessionID) > 128 {
		_ = conn.Close()
		return ErrInvalidSession
	}
	if role != "controller" && role != "endpoint" {
		_ = conn.Close()
		return ErrInvalidRole
	}

	h.mu.Lock()
	if peer, ok := h.waiting[sessionID]; ok {
		if peer.role == role {
			h.mu.Unlock()
			_ = conn.Close()
			return ErrDuplicatePeer
		}
		delete(h.waiting, sessionID)
		h.mu.Unlock()

		peer.paired <- conn
		return h.pumpBidirectional(sessionID, conn, peer.conn)
	}

	p := &pendingPeer{
		role:   role,
		conn:   conn,
		paired: make(chan net.Conn, 1),
	}
	h.waiting[sessionID] = p
	h.mu.Unlock()

	select {
	case <-p.paired:
		return nil
	case <-ctx.Done():
		h.mu.Lock()
		if cur, ok := h.waiting[sessionID]; ok && cur == p {
			delete(h.waiting, sessionID)
		}
		h.mu.Unlock()
		_ = conn.Close()
		return ErrRendezvousClosed
	}
}

func (h *Hub) pumpBidirectional(sessionID string, a, b net.Conn) error {
	h.activeSessions.Add(1)
	defer h.activeSessions.Add(-1)
	defer a.Close()
	defer b.Close()

	copyDir := func(dir string, dst, src net.Conn) {
		buf := make([]byte, 32*1024)
		for {
			setBridgeReadDeadline(src)
			n, rErr := src.Read(buf)
			if n > 0 {
				h.totalRelayed.Add(int64(n))
				if h.OnRawBytes != nil {
					cp := make([]byte, n)
					copy(cp, buf[:n])
					h.OnRawBytes(sessionID, dir, cp)
				}
				setBridgeWriteDeadline(dst)
				if _, wErr := dst.Write(buf[:n]); wErr != nil {
					return
				}
			}
			if rErr != nil {
				return
			}
		}
	}

	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		copyDir("a->b", b, a)
		_ = b.Close()
	}()
	go func() {
		defer wg.Done()
		copyDir("b->a", a, b)
		_ = a.Close()
	}()
	wg.Wait()
	return nil
}

func (h *Hub) HTTPHandler(version string) http.Handler {
	return h.HTTPHandlerWithStatic(version, "")
}

func (h *Hub) HTTPHandlerWithStatic(version, dlDir string) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"role":             "magterm-relay",
			"compat":           []string{"magterm-v2", "magpiper-v2"},
			"status":           "ok",
			"version":          version,
			"active_sessions":  h.ActiveSessions(),
			"online_agents":    h.TotalOnlineAgents(),
			"mcp_ingresses":    h.OnlineMCPIngresses(),
			"mcp_warm_ready":   h.mcpWarmReady.Load(),
			"mcp_warm_hits":    h.mcpWarmHits.Load(),
			"mcp_cold_dials":   h.mcpColdDials.Load(),
			"connections":      h.ConnectionCount(),
			"connection_limit": cap(h.connections),
		})
	})
	mux.HandleFunc("/v1/rendezvous", func(w http.ResponseWriter, r *http.Request) {
		sessionID := headerAny(r, "Session")
		role := headerAny(r, "Role")
		if sessionID == "" || (role != "controller" && role != "endpoint") {
			http.Error(w, "invalid relay headers", http.StatusBadRequest)
			return
		}
		hijacker, ok := w.(http.Hijacker)
		if !ok {
			http.Error(w, "hijacking unsupported", http.StatusInternalServerError)
			return
		}
		conn, rw, err := hijacker.Hijack()
		if err != nil {
			return
		}
		proto := "magterm-relay"
		if strings.EqualFold(strings.TrimSpace(r.Header.Get("Upgrade")), "magpiper-relay") {
			proto = "magpiper-relay"
		}
		_, _ = rw.WriteString("HTTP/1.1 101 Switching Protocols\r\nUpgrade: " + proto + "\r\nConnection: Upgrade\r\n\r\n")
		if rw.Flush() != nil {
			_ = conn.Close()
			return
		}
		var wrapped net.Conn = conn
		if rw.Reader.Buffered() > 0 {
			wrapped = &bufferedConn{Conn: conn, r: rw.Reader}
		}
		_ = h.Pair(r.Context(), sessionID, role, wrapped)
	})
	if strings.TrimSpace(dlDir) != "" {
		for _, scriptName := range []string{"join.sh", "join.py", "join.js", "join.mjs", "join.ps1"} {
			sn := scriptName
			mux.HandleFunc("GET /"+sn, func(w http.ResponseWriter, r *http.Request) {
				p := filepath.Join(dlDir, strings.Replace(sn, ".mjs", ".js", 1))
				if _, err := os.Stat(p); err != nil {
					http.NotFound(w, r)
					return
				}
				w.Header().Set("Content-Type", "text/plain; charset=utf-8")
				http.ServeFile(w, r, p)
			})
		}
		mux.Handle("GET /dl/", http.StripPrefix("/dl/", http.FileServer(http.Dir(dlDir))))
	}
	h.mountV2Routes(mux)
	h.mountMCPIngressRoutes(mux)
	h.mountShortJoinRoutes(mux)
	return h.limitUpgrades(mux)
}

var _ = io.EOF
