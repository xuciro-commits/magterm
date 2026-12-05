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
	mu            sync.Mutex
	leases        map[Identity]*lease
	closed        bool
	cleanup       sync.WaitGroup
	catalog       map[Identity]catalogEntry
	catalogTicket uint64
	catalogProbes int
}

type catalogEntry struct {
	index                *CatalogIndex
	complete             bool
	expires, lastAttempt time.Time
	bytes                int
	ticket               uint64
}

const catalogBudget = 16 << 20
const catalogEntryLimit = 128
const catalogProbeLimit = 4

func (r *Runtime) Catalog(key Identity) (*CatalogIndex, bool, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	e, ok := r.catalog[key]
	if !ok || e.index == nil {
		return nil, false, false
	}
	if !time.Now().Before(e.expires) {
		e.index = nil
		e.bytes = 0
		r.catalog[key] = e
		return nil, false, false
	}
	return e.index, e.complete, true
}
func (r *Runtime) CatalogLastAttempt(key Identity) time.Time {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.catalog[key].lastAttempt
}
func (r *Runtime) evictCatalogLocked(protect Identity) bool {
	var victim Identity
	var oldest time.Time
	found := false
	for k, e := range r.catalog {
		if k == protect || e.ticket != 0 {
			continue
		}
		if !found || e.lastAttempt.Before(oldest) {
			victim = k
			oldest = e.lastAttempt
			found = true
		}
	}
	if found {
		delete(r.catalog, victim)
	}
	return found
}
func (r *Runtime) storeCatalogLocked(key Identity, index *CatalogIndex, complete bool, attempt time.Time) {
	if r.closed || index == nil || index.Bytes() > catalogBudget {
		return
	}
	if r.catalog == nil {
		r.catalog = make(map[Identity]catalogEntry)
	}
	now := time.Now()
	total := 0
	for k, e := range r.catalog {
		if k == key {
			continue
		}
		if e.index != nil && !now.Before(e.expires) {
			e.index = nil
			e.bytes = 0
			r.catalog[k] = e
		}
		total += e.bytes
	}
	for {
		_, exists := r.catalog[key]
		if (exists || len(r.catalog) < catalogEntryLimit) && total+index.Bytes() <= catalogBudget {
			break
		}
		if !r.evictCatalogLocked(key) {
			return
		}
		total = 0
		for k, e := range r.catalog {
			if k != key {
				total += e.bytes
			}
		}
	}
	ttl := time.Minute
	if !complete {
		ttl = 5 * time.Second
	}
	r.catalog[key] = catalogEntry{index: index, complete: complete, expires: now.Add(ttl), lastAttempt: attempt, bytes: index.Bytes()}
}
func (r *Runtime) RememberCatalog(key Identity, items []CatalogItem, complete bool) {
	index := NewCatalogIndex(items)
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.catalog[key].ticket != 0 {
		return
	}
	r.storeCatalogLocked(key, index, complete, time.Now())
}

// ReserveCatalogProbe bounds cold fan-out across concurrent discovery calls,
// suppresses duplicate probes, and remembers the last attempt even after TTL
// expiry. The returned completion must be invoked exactly once (nil items
// discard); a revoked/replaced entry cannot be resurrected by old work.
func (r *Runtime) ReserveCatalogProbe(key Identity) (func([]CatalogItem, bool), bool) {
	r.mu.Lock()
	if r.closed || r.catalogProbes >= catalogProbeLimit {
		r.mu.Unlock()
		return nil, false
	}
	e := r.catalog[key]
	if e.ticket != 0 || (e.index != nil && time.Now().Before(e.expires)) {
		r.mu.Unlock()
		return nil, false
	}
	if r.catalog == nil {
		r.catalog = make(map[Identity]catalogEntry)
	}
	if _, exists := r.catalog[key]; !exists && len(r.catalog) >= catalogEntryLimit {
		if !r.evictCatalogLocked(key) {
			r.mu.Unlock()
			return nil, false
		}
	}
	r.catalogTicket++
	ticket := r.catalogTicket
	attempt := time.Now()
	r.catalog[key] = catalogEntry{ticket: ticket, lastAttempt: attempt}
	r.catalogProbes++
	r.mu.Unlock()
	var once sync.Once
	return func(items []CatalogItem, complete bool) {
		once.Do(func() {
			var index *CatalogIndex
			if items != nil {
				index = NewCatalogIndex(items)
			}
			r.mu.Lock()
			defer r.mu.Unlock()
			r.catalogProbes--
			if r.closed || r.catalog[key].ticket != ticket {
				return
			}
			r.catalog[key] = catalogEntry{lastAttempt: attempt}
			r.storeCatalogLocked(key, index, complete, attempt)
		})
	}, true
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
