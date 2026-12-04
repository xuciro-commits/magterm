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
	session *mcp.ClientSession
	timer   *time.Timer
	epoch   uint64
	view    View
	cancel  context.CancelFunc
}
type Runtime struct {
	mu      sync.Mutex
	leases  map[Identity]*lease
	closed  bool
	cleanup sync.WaitGroup
	catalog map[Identity]catalogEntry
}

type ToolSummary struct {
	Name, Description string
	Schema            []byte
}
type catalogEntry struct {
	tools    []ToolSummary
	complete bool
	expires  time.Time
	bytes    int
}

func (r *Runtime) Catalog(key Identity) ([]ToolSummary, bool, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	entry, ok := r.catalog[key]
	if !ok || time.Now().After(entry.expires) {
		delete(r.catalog, key)
		return nil, false, false
	}
	return entry.tools, entry.complete, true
}
func (r *Runtime) RememberCatalog(key Identity, tools []ToolSummary, complete bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed {
		return
	}
	if r.catalog == nil {
		r.catalog = make(map[Identity]catalogEntry)
	}
	size := 0
	for _, t := range tools {
		size += len(t.Name) + len(t.Description) + len(t.Schema) + 64
	}
	const budget = 8 << 20
	if size > budget {
		return
	}
	delete(r.catalog, key)
	total := 0
	for k, v := range r.catalog {
		if time.Now().After(v.expires) {
			delete(r.catalog, k)
			continue
		}
		total += v.bytes
	}
	for len(r.catalog) >= 128 || total+size > budget {
		var oldest Identity
		var deadline time.Time
		for k, v := range r.catalog {
			if deadline.IsZero() || v.expires.Before(deadline) {
				oldest = k
				deadline = v.expires
			}
		}
		total -= r.catalog[oldest].bytes
		delete(r.catalog, oldest)
	}

	ttl := time.Minute
	if !complete {
		ttl = 5 * time.Second
	}
	r.catalog[key] = catalogEntry{tools: tools, complete: complete, expires: time.Now().Add(ttl), bytes: size}
}

const idleTTL = 90 * time.Second
const maxLeases = 12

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
			var oldest Identity
			var idle *lease
			for k, v := range r.leases {
				if v.cancel != nil || v.view.Queued != 0 || len(v.gate) != 0 {
					continue
				}
				if v.view.State != "idle" && v.view.State != "disconnected" {
					continue
				}
				if idle == nil || v.view.LastUsed < idle.view.LastUsed {
					oldest = k
					idle = v
				}
			}
			if idle == nil {
				r.mu.Unlock()
				return errors.New("capability session capacity reached")
			}
			r.detach(oldest, idle)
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

func (r *Runtime) Invalidate(actor, resource string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for key := range r.catalog {
		if (actor == "" || actor == key.Actor) && (resource == "" || resource == key.Resource) {
			delete(r.catalog, key)
		}
	}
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
	r.catalog = nil
	for key, l := range r.leases {
		r.detach(key, l)
	}
	r.mu.Unlock()
	r.cleanup.Wait()
}
