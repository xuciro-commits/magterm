package engine

import (
	"context"
	"crypto/sha256"
	"errors"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"magterm/internal/relay"
)

const relayPoolLifetime = 10 * time.Minute
const relayPoolDevices = 64

type relayConnectionKey struct {
	identity, gateway, node, pin string
	credentials                  [32]byte
	nearby                       bool
}
type relayConnectionEntry struct {
	key          relayConnectionKey
	created      time.Time
	relayRefresh time.Duration
	rpc, stream  *http.Transport
}

func (e *relayConnectionEntry) closeIdle() {
	e.rpc.CloseIdleConnections()
	e.stream.CloseIdleConnections()
}

type relayConnections struct {
	mu      sync.Mutex
	entries map[string]*relayConnectionEntry
	closed  bool
}

func (p *relayConnections) invalidate(name string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	for n, e := range p.entries {
		if name == "" || name == n {
			e.closeIdle()
			delete(p.entries, n)
		}
	}
}
func (p *relayConnections) close() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.closed = true
	for n, e := range p.entries {
		e.closeIdle()
		delete(p.entries, n)
	}
}

func (s *Store) relayConnectionKey(n Node) (relayConnectionKey, error) {
	current, e := s.Node(n.Name)
	if e != nil {
		return relayConnectionKey{}, e
	}
	if !current.IsRelay() || current.Identity != n.Identity || current.URL != n.URL || current.SSHConfig != n.SSHConfig || current.SSHIdentity != n.SSHIdentity {
		return relayConnectionKey{}, ErrDenied
	}
	h := sha256.New()
	for _, f := range []string{"fabric.key", "fabric_tls.json"} {
		b, e := os.ReadFile(filepath.Join(s.Dir, f))
		if e != nil && !errors.Is(e, os.ErrNotExist) {
			return relayConnectionKey{}, e
		}
		h.Write([]byte(f))
		h.Write([]byte{0})
		h.Write(b)
		h.Write([]byte{0})
	}
	var generation [32]byte
	copy(generation[:], h.Sum(nil))
	return relayConnectionKey{n.Identity, n.URL, n.SSHConfig, n.SSHIdentity, generation, s.NearbyEnabled()}, nil
}

func (s *Store) DialPinnedRelay(ctx context.Context, n Node) (net.Conn, error) {
	key, e := s.relayConnectionKey(n)
	if e != nil {
		return nil, e
	}
	return s.dialRelay(ctx, n, key)
}
func (s *Store) dialRelay(ctx context.Context, n Node, k relayConnectionKey) (net.Conn, error) {
	ctrlKey, e := s.FabricKey()
	if e != nil {
		return nil, e
	}
	var id relay.Identity
	if strings.HasPrefix(n.SSHIdentity, "fp_") {
		id, e = s.ControllerTLS()
		if e != nil {
			return nil, e
		}
	}
	current, e := s.relayConnectionKey(n)
	if e != nil {
		return nil, e
	}
	if current != k {
		return nil, errors.New("relay connection identity or policy changed")
	}
	c, e := s.Paths.DialWithNearby(ctx, n.URL, ctrlKey, id, n.SSHConfig, n.SSHIdentity, k.nearby)
	if e != nil {
		return nil, e
	}
	current, e = s.relayConnectionKey(n)
	if e != nil || current != k {
		c.Close()
		if e != nil {
			return nil, e
		}
		return nil, ErrDenied
	}
	return c, nil
}
func (s *Store) relayTransport(n Node, long bool) (*http.Transport, error) {
	p := &s.relayConnections
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed {
		return nil, net.ErrClosed
	}
	k, e := s.relayConnectionKey(n)
	if e != nil {
		return nil, e
	}

	now := time.Now()
	entry := p.entries[n.Name]
	expired := entry != nil && now.Sub(entry.created) >= relayPoolLifetime
	if entry != nil && now.Sub(entry.created) >= entry.relayRefresh && s.Paths.Path(n.URL, n.SSHConfig, n.SSHIdentity).Transport == "relay" {
		expired = true
	}
	if entry == nil || entry.key != k || expired {
		relayRefresh := 2500 * time.Millisecond
		if entry != nil && entry.key == k {
			relayRefresh = 6 * time.Second
		}
		if entry != nil {
			entry.closeIdle()
			delete(p.entries, n.Name)
		}
		if p.entries == nil {
			p.entries = map[string]*relayConnectionEntry{}
		}
		for name, v := range p.entries {
			if now.Sub(v.created) >= relayPoolLifetime {
				v.closeIdle()
				delete(p.entries, name)
			}
		}
		if len(p.entries) >= relayPoolDevices {
			var oldest string
			var at time.Time
			for name, v := range p.entries {
				if oldest == "" || v.created.Before(at) {
					oldest = name
					at = v.created
				}
			}
			p.entries[oldest].closeIdle()
			delete(p.entries, oldest)
		}
		makeTransport := func(limit int) *http.Transport {
			return &http.Transport{
				MaxIdleConns: 4, MaxIdleConnsPerHost: 4, MaxConnsPerHost: limit, IdleConnTimeout: 60 * time.Second,
				DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) { return s.dialRelay(ctx, n, k) },
			}
		}
		entry = &relayConnectionEntry{key: k, created: now, relayRefresh: relayRefresh, rpc: makeTransport(8), stream: makeTransport(24)}
		p.entries[n.Name] = entry
	}
	if long {
		return entry.stream, nil
	}
	return entry.rpc, nil
}

type pinnedRelayTransport struct {
	store *Store
	node  Node
}

func (t pinnedRelayTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	path := r.URL.Path
	long := strings.HasSuffix(path, "/exec") || strings.HasSuffix(path, "/session") || strings.HasSuffix(path, "/io") || strings.HasSuffix(path, "/events") || strings.HasSuffix(path, "/logs")
	tr, e := t.store.relayTransport(t.node, long)
	if e != nil {
		return nil, e
	}
	return tr.RoundTrip(r)
}
