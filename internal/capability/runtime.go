// Package capability owns the bounded downstream MCP connection pool. It has
// no access to gateway credentials or agent context.
package capability

import (
	"context"
	"errors"
	"os/exec"
	"sync"
	"time"

	"magterm/internal/mcp"
)

type lease struct {
	gate    chan struct{}
	session *mcp.ClientSession
	timer   *time.Timer
	epoch   uint64
}
type Runtime struct {
	mu     sync.Mutex
	leases map[string]*lease
	closed bool
}

const idleTTL = 90 * time.Second

// WithSession serializes operations per authenticated owner. A stable lease
// keeps downstream window snapshot tokens usable across calls.
func (r *Runtime) WithSession(ctx context.Context, key, bin string, fn func(*mcp.ClientSession) error) error {
	return r.WithTransport(ctx, key, func() (mcp.Transport, error) {
		return &mcp.CommandTransport{Command: exec.Command(bin, "mcp"), TerminateDuration: time.Second}, nil
	}, nil, fn)
}

// Shared transport-agnostic lease. Authorize after waiting, before opening
// a process or performing a call; never replay a failed invocation.
func (r *Runtime) WithTransport(ctx context.Context, key string, transport func() (mcp.Transport, error), authorize func() error, fn func(*mcp.ClientSession) error) error {

	r.mu.Lock()
	if r.closed {
		r.mu.Unlock()
		return errors.New("capability runtime closed")
	}
	if r.leases == nil {
		r.leases = map[string]*lease{}
	}
	l := r.leases[key]
	if l == nil {
		if len(r.leases) >= 12 {
			r.mu.Unlock()
			return errors.New("capability session capacity reached")
		}
		l = &lease{gate: make(chan struct{}, 1)}
		r.leases[key] = l
	}
	r.mu.Unlock()
	select {
	case l.gate <- struct{}{}:
	case <-ctx.Done():
		return ctx.Err()
	}
	defer func() { <-l.gate }()
	r.mu.Lock()
	if r.closed || r.leases[key] != l {
		r.mu.Unlock()
		return errors.New("capability session expired; retry discovery")
	}
	if l.timer != nil {
		l.timer.Stop()
	}
	l.epoch++
	r.mu.Unlock()
	defer func() {
		r.mu.Lock()
		defer r.mu.Unlock()
		if r.leases[key] != l {
			return
		}
		epoch := l.epoch
		l.timer = time.AfterFunc(idleTTL, func() { r.expire(key, l, epoch) })
	}()
	if authorize != nil {
		if e := authorize(); e != nil {
			if l.session != nil {
				_ = l.session.Close()
				l.session = nil
			}
			return e
		}
	}
	if l.session == nil {
		client := mcp.NewClient(&mcp.Implementation{Name: "magterm-capability", Version: "1"}, nil)
		// Do not inherit a per-RPC cancellation context for the leased process.
		tr, e := transport()
		if e != nil {
			return e
		}
		connectCtx, cancel := context.WithTimeout(ctx, 18*time.Second)
		c, e := client.Connect(connectCtx, tr, &mcp.ClientSessionOptions{ProtocolVersion: "2025-06-18"})
		cancel()
		if e != nil {
			return e
		}
		l.session = c
	}
	if authorize != nil {
		if e := authorize(); e != nil {
			_ = l.session.Close()
			l.session = nil
			return e
		}
	}
	if e := fn(l.session); e != nil {
		_ = l.session.Close()
		l.session = nil
		return e
	}
	return nil
}
func (r *Runtime) expire(key string, l *lease, epoch uint64) {
	l.gate <- struct{}{}
	defer func() { <-l.gate }()
	r.mu.Lock()
	if r.leases[key] != l || l.epoch != epoch {
		r.mu.Unlock()
		return
	}
	delete(r.leases, key)
	r.mu.Unlock()
	if l.session != nil {
		_ = l.session.Close()
		l.session = nil
	}
}
func (r *Runtime) Close() {
	r.mu.Lock()
	r.closed = true
	ls := r.leases
	r.leases = nil
	for _, l := range ls {
		if l.timer != nil {
			l.timer.Stop()
		}
	}
	r.mu.Unlock()
	for _, l := range ls {
		l.gate <- struct{}{}
		if l.session != nil {
			_ = l.session.Close()
			l.session = nil
		}
		<-l.gate
	}
}
