// Package capability owns the bounded downstream MCP connection pool. It has
// no access to gateway credentials or agent context.
package capability

import (
	"context"
	"errors"
	"sort"
	"sync"
	"time"

	"magterm/internal/mcp"
)

// Identity is scoped to an authenticated actor, resource, node and runtime
// revision. Generation is internal (e.g. SSH config or executable identity).
// It is intentionally not exposed to management or downstream clients.
type Identity struct {
	Actor, Resource, Node, Transport, Revision, Generation string
}
type View struct {
	Actor         string `json:"actor"`
	Resource      string `json:"resource"`
	Node          string `json:"node"`
	Transport     string `json:"transport"`
	Revision      string `json:"revision"`
	State         string `json:"state"`
	Queued        int    `json:"queued"`
	ServerName    string `json:"server_name,omitempty"`
	ServerVersion string `json:"server_version,omitempty"`
	Protocol      string `json:"protocol,omitempty"`
	LastUsed      int64  `json:"last_used,omitempty"`
	LastOutcome   string `json:"last_outcome,omitempty"`
}
type lease struct {
	gate    chan struct{}
	session *mcp.ClientSession // protected by gate
	timer   *time.Timer
	epoch   uint64
	view    View // protected by Runtime.mu
	cancel  context.CancelFunc
}
type Runtime struct {
	mu      sync.Mutex
	leases  map[Identity]*lease
	closed  bool
	cleanup sync.WaitGroup
}

const idleTTL = 90 * time.Second
const maxLeases = 12

// WithTransport serializes operations per owner/resource/revision. The
// callback must use the supplied context so invalidation cancels in-flight RPC.
func (r *Runtime) WithTransport(ctx context.Context, key Identity, transport func() (mcp.Transport, error), authorize func() error, fn func(context.Context, *mcp.ClientSession) error) (err error) {
	r.mu.Lock()
	if r.closed {
		r.mu.Unlock()
		return errors.New("capability runtime closed")
	}
	if r.leases == nil {
		r.leases = map[Identity]*lease{}
	}
	l := r.leases[key]
	if l == nil {
		if len(r.leases) >= maxLeases {
			r.mu.Unlock()
			return errors.New("capability session capacity reached")
		}
		l = &lease{gate: make(chan struct{}, 1), view: View{Actor: key.Actor, Resource: key.Resource, Node: key.Node, Transport: key.Transport, Revision: key.Revision, State: "queued"}}
		r.leases[key] = l
	}
	l.view.Queued++
	r.mu.Unlock()
	select {
	case l.gate <- struct{}{}:
	case <-ctx.Done():
		r.mu.Lock()
		l.view.Queued--
		// A never-started lease has no timer; remove it when its last waiter leaves.
		if r.leases[key] == l && l.view.Queued == 0 && l.view.State == "queued" {
			delete(r.leases, key)
		}
		r.mu.Unlock()
		return ctx.Err()
	}
	defer func() { <-l.gate }()
	r.mu.Lock()
	l.view.Queued--
	if r.closed || r.leases[key] != l {
		r.mu.Unlock()
		return errors.New("capability session invalidated; retry discovery")
	}
	if l.timer != nil {
		l.timer.Stop()
	}
	l.epoch++
	callCtx, cancel := context.WithCancel(ctx)
	l.cancel = cancel
	l.view.State = "connecting"
	if l.session != nil {
		l.view.State = "active"
	}
	r.mu.Unlock()
	defer func() {
		cancel()
		r.mu.Lock()
		defer r.mu.Unlock()
		l.cancel = nil
		if r.leases[key] != l {
			return
		}
		l.view.LastUsed = time.Now().UnixMilli()
		l.view.LastOutcome = "ok"
		if err != nil {
			l.view.LastOutcome = "error"
		}
		l.view.State = "idle"
		if l.session == nil {
			l.view.State = "disconnected"
			l.view.ServerName = ""
			l.view.ServerVersion = ""
			l.view.Protocol = ""
		}
		epoch := l.epoch
		l.timer = time.AfterFunc(idleTTL, func() { r.expire(key, l, epoch) })
	}()
	closeSession := func() {
		if l.session != nil {
			_ = l.session.Close()
			l.session = nil
		}
	}
	if authorize != nil {
		if err = authorize(); err != nil {
			closeSession()
			return err
		}
	}
	if l.session == nil {
		client := mcp.NewClient(&mcp.Implementation{Name: "magterm-capability", Version: "1"}, nil)
		tr, e := transport()
		if e != nil {
			return e
		}
		connectCtx, stop := context.WithTimeout(callCtx, 18*time.Second)
		c, e := client.Connect(connectCtx, tr, &mcp.ClientSessionOptions{ProtocolVersion: "2025-06-18"})
		stop()
		if e != nil {
			return e
		}
		l.session = c
		r.mu.Lock()
		if info := c.InitializeResult(); info != nil {
			l.view.Protocol = info.ProtocolVersion
			if info.ServerInfo != nil {
				l.view.ServerName = bounded(info.ServerInfo.Name)
				l.view.ServerVersion = bounded(info.ServerInfo.Version)
			}
		}
		l.view.State = "active"
		r.mu.Unlock()
	}
	if authorize != nil {
		if err = authorize(); err != nil {
			closeSession()
			return err
		}
	}
	if err = callCtx.Err(); err != nil {
		closeSession()
		return err
	}
	if err = fn(callCtx, l.session); err != nil {
		closeSession()
		return err
	}
	if err = callCtx.Err(); err != nil {
		closeSession()
		return err
	}
	if authorize != nil {
		if err = authorize(); err != nil {
			closeSession()
			return err
		}
	}
	return nil
}
func bounded(s string) string {
	r := []rune(s)
	if len(r) > 128 {
		return string(r[:128])
	}
	return s
}
func (r *Runtime) Snapshot() []View {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]View, 0, len(r.leases))
	for _, l := range r.leases {
		out = append(out, l.view)
	}
	sort.Slice(out, func(i, j int) bool {
		a, b := out[i], out[j]
		if a.Resource != b.Resource {
			return a.Resource < b.Resource
		}
		if a.Node != b.Node {
			return a.Node < b.Node
		}
		if a.Actor != b.Actor {
			return a.Actor < b.Actor
		}
		return a.Revision < b.Revision
	})
	return out
}
func (r *Runtime) expire(key Identity, l *lease, epoch uint64) {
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

// Invalidate immediately removes matching leases from admission, cancels
// active requests and closes the old connection once its gate is released.
// Empty fields select all actors or resources; no RPC is replayed.
func (r *Runtime) Invalidate(actor, resource string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for key, l := range r.leases {
		if actor != "" && actor != key.Actor || resource != "" && resource != key.Resource {
			continue
		}
		r.detach(key, l)
	}
}
func (r *Runtime) detach(key Identity, l *lease) {
	delete(r.leases, key)
	if l.timer != nil {
		l.timer.Stop()
	}
	if l.cancel != nil {
		l.cancel()
	}
	r.cleanup.Add(1)
	go func() {
		defer r.cleanup.Done()
		l.gate <- struct{}{}
		defer func() { <-l.gate }()
		if l.session != nil {
			_ = l.session.Close()
			l.session = nil
		}
	}()
}
func (r *Runtime) Close() {
	r.mu.Lock()
	r.closed = true
	for key, l := range r.leases {
		r.detach(key, l)
	}
	r.mu.Unlock()
	r.cleanup.Wait()
}
