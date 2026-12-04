package engine

import (
	"context"
	"reflect"
	"slices"
	"sync"
	"time"

	"magterm/internal/relay"
)

// Observations are disposable, read-only UI facts. No authorization or
// execution routing decision may consume them as authoritative state.
type observation[K, T any] struct {
	identity K
	done     chan struct{}
	cancel   context.CancelFunc
	waiters  int
	value    T
	err      error
	until    time.Time
}
type observationCache[K, T any] struct {
	mu      sync.Mutex
	entries map[string]*observation[K, T]
	closed  bool
}

func (c *observationCache[K, T]) invalidate(name string, closeCache bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if closeCache {
		c.closed = true
	}
	for k, v := range c.entries {
		if name == "" || k == name {
			v.cancel()
			delete(c.entries, k)
		}
	}
}
func (c *observationCache[K, T]) get(ctx context.Context, name string, identity K, force bool, load func(context.Context) (T, time.Duration, error)) (T, error) {
	return c.getWithTimeout(ctx, name, identity, force, 5500*time.Millisecond, load)
}
func (c *observationCache[K, T]) getWithTimeout(ctx context.Context, name string, identity K, force bool, timeout time.Duration, load func(context.Context) (T, time.Duration, error)) (T, error) {
	var zero T
	if err := ctx.Err(); err != nil {
		return zero, err
	}
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return zero, context.Canceled
	}
	f := c.entries[name]
	if f != nil && !reflect.DeepEqual(f.identity, identity) {
		f.cancel()
		delete(c.entries, name)
		f = nil
	}
	if f != nil && !f.until.IsZero() {
		if !force && time.Now().Before(f.until) {
			v, e := f.value, f.err
			c.mu.Unlock()
			return v, e
		}
		delete(c.entries, name)
		f = nil
	}
	if f == nil {
		if c.entries == nil {
			c.entries = map[string]*observation[K, T]{}
		}
		// Expired facts disappear without a permanent maintenance goroutine.
		for k, v := range c.entries {
			if !v.until.IsZero() && time.Now().After(v.until) {
				delete(c.entries, k)
			}
		}
		work, cancel := context.WithTimeout(context.Background(), timeout)
		f = &observation[K, T]{identity: identity, done: make(chan struct{}), cancel: cancel}
		c.entries[name] = f
		go func(f *observation[K, T]) {
			value, ttl, err := load(work)
			c.mu.Lock()
			f.value, f.err = value, err
			if work.Err() != nil {
				f.err = work.Err()
				ttl = 0
			}
			if c.entries[name] == f {
				if ttl > 0 {
					f.until = time.Now().Add(ttl)
				} else {
					delete(c.entries, name)
				}
			}
			close(f.done)
			c.mu.Unlock()
			cancel()
		}(f)
	}
	f.waiters++
	c.mu.Unlock()
	defer func() {
		c.mu.Lock()
		defer c.mu.Unlock()
		f.waiters--
		if f.waiters == 0 && f.until.IsZero() && c.entries[name] == f {
			delete(c.entries, name)
			f.cancel()
		}
	}()
	select {
	case <-ctx.Done():
		return zero, ctx.Err()
	case <-f.done:
		return f.value, f.err
	}
}

func cloneNodeView(v NodeView) NodeView {
	v.Tags = slices.Clone(v.Tags)
	v.Workspaces = slices.Clone(v.Workspaces)
	if v.Runtime != nil {
		r := *v.Runtime
		v.Runtime = &r
	}
	return v
}
func (s *Store) invalidateNodeObservations(name string) {
	s.telemetryObservations.invalidate(name, false)
	s.nodeObservations.invalidate(name, false)
	s.childObservations.invalidate(name, false)
}

// A real authenticated remote response is stronger evidence than a cached
// negative probe. Discard only the negative observation; do not fabricate
// online telemetry or change authorization/routing from display facts.
func (s *Store) NoteRemoteNodeResponse(name string) {
	c := &s.nodeObservations
	c.mu.Lock()
	defer c.mu.Unlock()
	if f := c.entries[name]; f != nil && (f.until.IsZero() || !f.value.Online) {
		f.cancel()
		delete(c.entries, name)
	}
}

func (s *Store) observedNode(ctx context.Context, n Node, force bool) NodeView {
	unknown := func() NodeView {
		return NodeView{Node: n, State: "unknown", ConnState: ConnStateOffline, Message: "探测已取消或设备已变更", Stale: true}
	}
	current, err := s.Node(n.Name)
	if err != nil || !reflect.DeepEqual(current, n) {
		return unknown()
	}
	v, e := s.nodeObservations.get(ctx, n.Name, n, force, func(work context.Context) (NodeView, time.Duration, error) {
		select {
		case s.observationSlots <- struct{}{}:
			defer func() { <-s.observationSlots }()
		case <-work.Done():
			return NodeView{}, 0, work.Err()
		}
		v := s.probeOneNode(work, n)
		v.ObservedAt = time.Now().UnixMilli()
		ttl := 4 * time.Second
		if !v.Online {
			ttl = 2 * time.Second
		}
		return v, ttl, nil
	})
	current, err = s.Node(n.Name)
	if ctx.Err() != nil || e != nil || err != nil || !reflect.DeepEqual(current, n) {
		return unknown()
	}
	v.SudoEnabled = s.NodeSudoEnabled(n.Name)
	return cloneNodeView(v)
}

// Only topology display uses this cache. Preview validation and routing
// continue to fetch the live child identity through their existing paths.
func (s *Store) ObserveGatewayChildren(ctx context.Context, n Node, load func(context.Context) ([]NodeView, error)) ([]NodeView, error) {
	current, e := s.Node(n.Name)
	if e != nil || !reflect.DeepEqual(current, n) {
		return nil, ErrDenied
	}
	views, e := s.childObservations.get(ctx, n.Name, n, false, func(work context.Context) ([]NodeView, time.Duration, error) {
		select {
		case s.observationSlots <- struct{}{}:
			defer func() { <-s.observationSlots }()
		case <-work.Done():
			return nil, 0, work.Err()
		}
		v, e := load(work)
		if e != nil {
			return nil, time.Second, e
		}
		return v, time.Second, nil
	})
	if e != nil {
		return nil, e
	}
	current, e = s.Node(n.Name)
	if e != nil || !reflect.DeepEqual(current, n) {
		return nil, ErrDenied
	}
	out := make([]NodeView, len(views))
	for i, v := range views {
		out[i] = cloneNodeView(v)
	}
	return out, nil
}

func (s *Store) ObserveRelayHealth(ctx context.Context, address string) relay.HealthView {
	v, e := s.relayHealthObservations.get(ctx, address, address, false, func(work context.Context) (relay.HealthView, time.Duration, error) {
		select {
		case s.observationSlots <- struct{}{}:
			defer func() { <-s.observationSlots }()
		case <-work.Done():
			return relay.HealthView{}, 0, work.Err()
		}
		v := relay.ProbeHealth(work, address)
		return v, 4 * time.Second, nil
	})
	if e != nil {
		return relay.HealthView{Address: address, State: "unknown", Message: "中继状态待探测"}
	}
	return v
}
