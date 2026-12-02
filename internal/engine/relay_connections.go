//go:build darwin || linux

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

// Keep authenticated HTTP connections in the Store, not in the callers.
// The two lanes isolate ordinary RPC from long IO. Raw upgrades (preview)
// always take their own stream and never enter this pool.
const relayPoolLifetime = 15 * time.Second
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
	// Reuse must not bypass controller credential changes. Hash the small
	// persisted key files, never store/log their contents in pool metadata.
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

// DialPinnedRelay is also used by upgraded streams that cannot be pooled.
// It checks the exact selected identity, not a replacement under its name.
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
	// The first-ever key creation can change the generation. In that case
	// return a pre-dispatch error for an obsolete pool entry, rather than
	// accidentally authenticating a different controller on an old pool.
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
	// Serialize acquisition with explicit invalidation and recheck identity.
	k, e := s.relayConnectionKey(n)
	if e != nil {
		return nil, e
	}

	now := time.Now()
	entry := p.entries[n.Name]
	// An initial relay fallback may happen before the endpoint advertises
	// direct candidates. Recheck soon instead of pinning the inferior path.
	expired := entry != nil && now.Sub(entry.created) >= relayPoolLifetime
	if entry != nil && now.Sub(entry.created) >= entry.relayRefresh && s.Paths.Path(n.URL, n.SSHConfig, n.SSHIdentity).Transport == "relay" {
		expired = true
	}
	if entry == nil || entry.key != k || expired {
		relayRefresh := time.Second
		if entry != nil && entry.key == k {
			relayRefresh = 5 * time.Second
		}
		if entry != nil {
			entry.closeIdle()
			delete(p.entries, n.Name)
		}
		if p.entries == nil {
			p.entries = map[string]*relayConnectionEntry{}
		}
		// Expired entries do not accumulate across removed or rarely used devices.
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
				MaxIdleConns: 2, MaxIdleConnsPerHost: 2, MaxConnsPerHost: limit, IdleConnTimeout: 8 * time.Second,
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
	// Enrollment already creates the persisted credentials. Avoid parsing them
	// on each reused request; the dial path loads and checks them when needed.
	path := r.URL.Path
	long := strings.HasSuffix(path, "/exec") || strings.HasSuffix(path, "/session") || strings.HasSuffix(path, "/io") || strings.HasSuffix(path, "/events") || strings.HasSuffix(path, "/logs")
	tr, e := t.store.relayTransport(t.node, long)
	if e != nil {
		return nil, e
	}
	return tr.RoundTrip(r)
}
