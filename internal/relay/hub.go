package relay

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"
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

// Hub is the ultra-minimal, stateless, in-memory rendezvous relay.
// It holds zero SQLite state, zero user keys, zero UI, and zero execution authority.
// It solely pairs a controller and an endpoint by opaque session ID and forwards
// opaque E2EE ciphertext streams with per-session goroutine isolation (K4 / K10).
type Hub struct {
	mu             sync.Mutex
	waiting        map[string]*pendingPeer
	agents         map[string]map[string]*liveAgent
	activeSessions atomic.Int64
	totalRelayed   atomic.Int64
	connections    chan struct{}

	// OnRawBytes is an optional test/audit hook called with raw relayed bytes.
	// In production this is nil; security tests use it to prove K4 zero-plaintext.
	OnRawBytes func(sessionID, dir string, raw []byte)
}

func NewHub() *Hub { return NewHubWithCapacity(DefaultConnectionLimit) }
func NewHubWithCapacity(limit int) *Hub {
	if limit < 1 {
		limit = DefaultConnectionLimit
	}
	return &Hub{
		connections: make(chan struct{}, limit),
		waiting:     make(map[string]*pendingPeer),
		agents:      make(map[string]map[string]*liveAgent),
	}
}

func (h *Hub) ActiveSessions() int64 { return h.activeSessions.Load() }

// Pair matches a controller and an endpoint on sessionID and relays opaque
// bytes bidirectionally until either side closes or ctx is cancelled.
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

		// Hand our conn to the waiting peer's goroutine and pump in this one.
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
		// The arriving peer's goroutine owns pumpBidirectional.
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

// HTTPHandler exposes /healthz and /v1/rendezvous (HTTP Hijack byte stream).
// Session ID and role are passed via headers (never URL query parameters).
func (h *Hub) HTTPHandler(version string) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"role":             "magterm-relay",
			"status":           "ok",
			"version":          version,
			"active_sessions":  h.ActiveSessions(),
			"online_agents":    h.TotalOnlineAgents(),
			"connections":      h.ConnectionCount(),
			"connection_limit": cap(h.connections),
		})
	})
	mux.HandleFunc("/v1/rendezvous", func(w http.ResponseWriter, r *http.Request) {
		sessionID := strings.TrimSpace(r.Header.Get("X-Magterm-Session"))
		role := strings.TrimSpace(r.Header.Get("X-Magterm-Role"))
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
		_, _ = rw.WriteString("HTTP/1.1 101 Switching Protocols\r\nUpgrade: magterm-relay\r\nConnection: Upgrade\r\n\r\n")
		if rw.Flush() != nil {
			_ = conn.Close()
			return
		}
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		_ = h.Pair(ctx, sessionID, role, conn)
	})
	h.mountV2Routes(mux)
	return h.limitUpgrades(mux)
}

// Compile-time check that io.EOF is referenced cleanly if extended.
var _ = io.EOF
