package engine

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"sort"
	"sync"
	"time"

	"magterm/internal/relay"
)

// RelayEvents owns one long poll per configured URL per Store, only while
// at least one console subscribes. Its events invalidate observations;
// relay metadata itself never confers authorization or proves connectivity.
type RelayEvents struct {
	mu       sync.Mutex
	watchers map[string]*relayWatch
	seq      uint64
	changed  chan struct{}
	closed   bool
}
type relayWatch struct {
	refs   int
	cancel context.CancelFunc
}
type RelaySubscription struct {
	store  *Store
	urls   map[string]bool
	closed bool
}

func (s *Store) SubscribeRelays() *RelaySubscription {
	return &RelaySubscription{store: s, urls: map[string]bool{}}
}
func (s *RelaySubscription) Update(urls []string) {
	p := &s.store.RelayEvents
	p.mu.Lock()
	defer p.mu.Unlock()
	if s.closed || p.closed {
		return
	}
	next := map[string]bool{}
	for _, u := range urls {
		if u != "" {
			next[u] = true
		}
	}
	for u := range s.urls {
		if !next[u] {
			p.release(u)
		}
	}
	if p.watchers == nil {
		p.watchers = map[string]*relayWatch{}
	}
	for u := range next {
		if s.urls[u] {
			continue
		}
		w := p.watchers[u]
		if w == nil {
			ctx, cancel := context.WithCancel(context.Background())
			w = &relayWatch{cancel: cancel}
			p.watchers[u] = w
			go s.store.watchRelay(ctx, u, w)
		}
		w.refs++
	}
	s.urls = next
}
func (p *RelayEvents) release(u string) {
	if w := p.watchers[u]; w != nil {
		w.refs--
		if w.refs == 0 {
			w.cancel()
			delete(p.watchers, u)
		}
	}
}
func (s *RelaySubscription) Close() {
	p := &s.store.RelayEvents
	p.mu.Lock()
	defer p.mu.Unlock()
	if s.closed {
		return
	}
	s.closed = true
	for u := range s.urls {
		p.release(u)
	}
	s.urls = nil
}
func (p *RelayEvents) Snapshot() (uint64, <-chan struct{}) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.changed == nil {
		p.changed = make(chan struct{})
	}
	if p.seq == 0 {
		p.seq = 1
	}
	return p.seq, p.changed
}
func (p *RelayEvents) close() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.closed = true
	for u, w := range p.watchers {
		w.cancel()
		delete(p.watchers, u)
	}
}
func (s *Store) watchRelay(ctx context.Context, url string, w *relayWatch) {
	var lastRev uint64
	var known, online bool
	var lastAgents [32]byte
	for ctx.Err() == nil {
		started := time.Now()
		key, e := s.FabricKey()
		var rev uint64
		var agents []relay.AgentView
		if e == nil {
			agents, rev, _, e = relay.WatchGatewayAgents(ctx, url, key, lastRev, 25000)
		}
		if ctx.Err() != nil {
			return
		}
		up := e == nil
		var fingerprint [32]byte
		if up && rev == 0 {
			sort.Slice(agents, func(i, j int) bool { return agents[i].NodeID < agents[j].NodeID })
			raw, _ := json.Marshal(agents)
			fingerprint = sha256.Sum256(raw)
		}
		changed := !known || online != up || (rev != 0 && rev != lastRev) || (up && rev == 0 && lastAgents != fingerprint)
		if changed {
			p := &s.RelayEvents
			p.mu.Lock()
			if p.watchers[url] == w && !p.closed {
				s.invalidateNodeObservations("")
				s.relayHealthObservations.invalidate(url, false)
				p.seq = max(p.seq, 1) + 1
				if p.changed != nil {
					close(p.changed)
				}
				p.changed = make(chan struct{})
			}
			p.mu.Unlock()
		}
		known, online = true, up
		lastRev = rev
		lastAgents = fingerprint
		if e != nil || rev == 0 || (!changed && time.Since(started) < 100*time.Millisecond) {
			timer := time.NewTimer(2 * time.Second)
			select {
			case <-ctx.Done():
				timer.Stop()
				return
			case <-timer.C:
			}
		}
	}
}
