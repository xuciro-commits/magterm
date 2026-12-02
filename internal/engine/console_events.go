package engine

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"maps"
	"path/filepath"
	"sync"
	"time"
)

// ConsoleEvents shares immutable admin UI projections, never execution output
// or authorization state. A dedicated read-only SQLite connection observes
// commits from both the daemon and its independent worker processes.
type ConsoleEvents struct {
	mu     sync.Mutex
	run    *consoleRun
	closed bool
}
type consoleRun struct {
	cancel  context.CancelFunc
	refs    int
	changed chan struct{}
	state   map[string]json.RawMessage
	seq     uint64
}
type ConsoleSubscription struct {
	events *ConsoleEvents
	run    *consoleRun
	once   sync.Once
}

// load returns changed/checked sections; null marks a failed read, not an
// empty result. refreshDB is false for time/file-backed reconciliation.
type ConsoleLoad func(ctx context.Context, refreshDB bool, previous map[string]json.RawMessage) map[string]json.RawMessage

func (s *Store) SubscribeConsole(load ConsoleLoad) *ConsoleSubscription {
	p := &s.ConsoleEvents
	p.mu.Lock()
	defer p.mu.Unlock()
	sub := &ConsoleSubscription{events: p}
	if p.closed {
		return sub
	}
	if p.run == nil {
		ctx, cancel := context.WithCancel(context.Background())
		r := &consoleRun{cancel: cancel, changed: make(chan struct{}), state: map[string]json.RawMessage{}}
		p.run = r
		go s.observeConsole(ctx, r, load)
	}
	p.run.refs++
	sub.run = p.run
	return sub
}
func (s *ConsoleSubscription) Snapshot() (uint64, map[string]json.RawMessage, <-chan struct{}) {
	p := s.events
	p.mu.Lock()
	defer p.mu.Unlock()
	if s.run == nil {
		return 0, nil, nil
	}
	return s.run.seq, maps.Clone(s.run.state), s.run.changed
}
func (s *ConsoleSubscription) Close() {
	s.once.Do(func() {
		p := s.events
		p.mu.Lock()
		defer p.mu.Unlock()
		if s.run == nil {
			return
		}
		s.run.refs--
		if s.run.refs == 0 && p.run == s.run {
			s.run.cancel()
			p.run = nil
		}
	})
}
func (p *ConsoleEvents) close() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.closed = true
	if p.run != nil {
		p.run.cancel()
		p.run = nil
	}
}
func (s *Store) observeConsole(ctx context.Context, r *consoleRun, load ConsoleLoad) {
	db, e := sql.Open("sqlite", filepath.Join(s.Dir, "magterm.db")+"?mode=ro&_pragma=busy_timeout(250)")
	if e != nil {
		return
	}
	defer db.Close()
	conn, e := db.Conn(ctx)
	if e != nil {
		return
	}
	defer conn.Close()
	ticker := time.NewTicker(500 * time.Millisecond)
	defer ticker.Stop()
	var version int64 = -1
	var lastReconcile time.Time
	for ctx.Err() == nil {
		var current int64
		e = conn.QueryRowContext(ctx, "PRAGMA data_version").Scan(&current)
		full := e != nil || current != version
		reconcile := time.Since(lastReconcile) >= 4*time.Second
		if full || reconcile {
			p := &s.ConsoleEvents
			p.mu.Lock()
			previous := maps.Clone(r.state)
			p.mu.Unlock()
			next := load(ctx, full, previous)
			p.mu.Lock()
			if p.run != r || ctx.Err() != nil {
				p.mu.Unlock()
				return
			}
			changed := false
			for k, v := range next {
				if !bytes.Equal(r.state[k], v) {
					r.state[k] = v
					changed = true
				}
			}
			if changed {
				r.seq++
				close(r.changed)
				r.changed = make(chan struct{})
			}
			p.mu.Unlock()
			// Failed sections must be retried, rather than marking an incomplete
			// projection as the successful observation of this commit.
			complete := full && len(next) != 0 && e == nil
			for _, v := range next {
				if string(v) == "null" {
					complete = false
				}
			}
			if complete {
				version = current
			}
			if reconcile {
				lastReconcile = time.Now()
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}
