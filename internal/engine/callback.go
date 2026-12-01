//go:build darwin || linux

package engine

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sync"
	"time"
)

const CallbackBodyLimit = 8 << 20

type DeviceInvite struct {
	AssistancePolicy
	Name     string `json:"name"`
	Label    string `json:"label"`
	Role     string `json:"role"`
	Code     string `json:"code,omitempty"`
	Expires  int64  `json:"expires"`
	Revision string `json:"revision,omitempty"`
}

func (s *Store) CreateDeviceInvite(p Principal, name, label, role string) (DeviceInvite, error) {
	return s.CreateDeviceInvitePolicy(p, name, label, role, AssistancePolicy{})
}
func (s *Store) CreateDeviceInvitePolicy(p Principal, name, label, role string, policy AssistancePolicy) (DeviceInvite, error) {
	if !p.Admin {
		return DeviceInvite{}, ErrDenied
	}
	if !validName.MatchString(name) || name == "local" || name == "local-admin" || name == InternalSSHWorkspace {
		return DeviceInvite{}, errors.New("无效设备标识")
	}
	if role != "terminal" && role != "gateway" {
		return DeviceInvite{}, errors.New("无效设备类型")
	}
	if label == "" {
		label = name
	}
	if len([]rune(label)) > 80 {
		return DeviceInvite{}, errors.New("设备名称过长")
	}
	policy, e := policy.Normalize(role)
	if e != nil {
		return DeviceInvite{}, e
	}
	code, e := Random(24)
	if e != nil {
		return DeviceInvite{}, e
	}
	v := DeviceInvite{AssistancePolicy: policy, Name: name, Label: label, Role: role, Code: code, Revision: digest(code), Expires: time.Now().Add(10 * time.Minute).UnixMilli()}
	res, e := s.DB.Exec(`INSERT INTO device_invites(name,label,role,digest,expires,lifetime,duration_sec) SELECT ?,?,?,?,?,?,? WHERE NOT EXISTS(SELECT 1 FROM nodes WHERE name=?) ON CONFLICT(name) DO UPDATE SET label=excluded.label,role=excluded.role,digest=excluded.digest,expires=excluded.expires,lifetime=excluded.lifetime,duration_sec=excluded.duration_sec`, name, label, role, digest(code), v.Expires, policy.Lifetime, policy.DurationSec, name)
	if e != nil {
		return DeviceInvite{}, e
	}
	if count, e := res.RowsAffected(); e != nil || count != 1 {
		if e != nil {
			return DeviceInvite{}, e
		}
		return DeviceInvite{}, errors.New("设备已存在")
	}
	return v, nil
}
func (s *Store) DeviceInvites(p Principal) ([]DeviceInvite, error) {
	if !p.Admin {
		return nil, ErrDenied
	}
	rows, e := s.DB.Query("SELECT name,label,role,expires,digest,lifetime,duration_sec FROM device_invites WHERE expires>? ORDER BY expires", time.Now().UnixMilli())
	if e != nil {
		return nil, e
	}
	defer rows.Close()
	out := []DeviceInvite{}
	for rows.Next() {
		var v DeviceInvite
		if e = rows.Scan(&v.Name, &v.Label, &v.Role, &v.Expires, &v.Revision, &v.Lifetime, &v.DurationSec); e != nil {
			return nil, e
		}
		out = append(out, v)
	}
	return out, rows.Err()
}
func (s *Store) RevokeDeviceInvite(p Principal, name string) error {
	if !p.Admin {
		return ErrDenied
	}
	_, e := s.DB.Exec("DELETE FROM device_invites WHERE name=?", name)
	return e
}

// CancelPendingInvite is serialized with enrollment. Never remove a device
// whose invitation was already consumed; report that fact to the caller.
func (s *Store) CancelPendingInvite(p Principal, name, code string) (bool, error) {
	if !p.Admin {
		return false, ErrDenied
	}
	tx, e := s.DB.Begin()
	if e != nil {
		return false, e
	}
	defer tx.Rollback()
	if code != "" {
		if len(code) != 48 {
			return false, ErrDenied
		}
		res, e := tx.Exec("DELETE FROM device_invites WHERE name=? AND digest=?", name, digest(code))
		if e != nil {
			return false, e
		}
		n, e := res.RowsAffected()
		if e != nil {
			return false, e
		}
		if n == 0 {
			var pending bool
			if e = tx.QueryRow("SELECT EXISTS(SELECT 1 FROM device_invites WHERE name=?)", name).Scan(&pending); e != nil {
				return false, e
			}
			if pending {
				return false, errors.New("邀请已更新，请勿撤销另一份邀请")
			}
		}
	} else if _, e = tx.Exec("DELETE FROM device_invites WHERE name=?", name); e != nil {
		return false, e
	}
	var registered bool
	if e = tx.QueryRow("SELECT EXISTS(SELECT 1 FROM nodes WHERE name=?)", name).Scan(&registered); e != nil {
		return false, e
	}
	if e = tx.Commit(); e != nil {
		return false, e
	}
	return registered, nil
}
func (s *Store) ClaimDevice(name, code, secret, expectedRole string) (string, error) {
	return s.ClaimDevicePolicy(name, code, secret, expectedRole, AssistancePolicy{})
}
func (s *Store) ClaimDevicePolicy(name, code, secret, expectedRole string, policy AssistancePolicy) (string, error) {
	if !validName.MatchString(name) || len(secret) != 64 || len(code) != 48 || (expectedRole != "terminal" && expectedRole != "gateway") {
		return "", ErrDenied
	}
	policy, e := policy.Normalize(expectedRole)
	if e != nil {
		return "", ErrDenied
	}
	tx, e := s.DB.Begin()
	if e != nil {
		return "", e
	}
	defer tx.Rollback()
	var role, label, lifetime string
	var until, duration int64
	// Retry of the same enrollment after a lost response is idempotent.
	e = tx.QueryRow("SELECT role,lifetime,assist_until,duration_sec FROM callback_peers WHERE name=? AND digest=? AND (assist_until=0 OR (assist_until>? AND last_seen>?))", name, digest(secret), time.Now().UnixMilli(), time.Now().Add(-AssistanceSilence).UnixMilli()).Scan(&role, &lifetime, &until, &duration)
	if e == nil {
		if role != expectedRole || lifetime != policy.Lifetime || duration != policy.DurationSec {
			return "", ErrDenied
		}
		return role, nil
	}
	if !errors.Is(e, sql.ErrNoRows) {
		return "", e
	}
	e = tx.QueryRow("SELECT role,label FROM device_invites WHERE name=? AND digest=? AND expires>? AND NOT EXISTS(SELECT 1 FROM relay_devices WHERE name=?)", name, digest(code), time.Now().UnixMilli(), name).Scan(&role, &label)
	if errors.Is(e, sql.ErrNoRows) {
		return "", ErrDenied
	}
	if e != nil {
		return "", e
	}
	saved, e := scanAssistancePolicy(tx, name, code)
	if e != nil || saved != policy || role != expectedRole {
		return "", ErrDenied
	}
	if _, e = tx.Exec("INSERT INTO nodes(name,label,mode,url,created) VALUES(?,?,?,?,?)", name, label, "callback_"+role, "callback://"+name, time.Now().UnixMilli()); e != nil {
		return "", e
	}
	if _, e = tx.Exec("INSERT INTO callback_peers(name,role,digest,lifetime,assist_until,last_seen,duration_sec) VALUES(?,?,?,?,?,?,?)", name, role, digest(secret), policy.Lifetime, policy.Deadline(time.Now()), time.Now().UnixMilli(), policy.DurationSec); e != nil {
		return "", e
	}
	if _, e = tx.Exec("DELETE FROM device_invites WHERE name=?", name); e != nil {
		return "", e
	}
	if e = tx.Commit(); e != nil {
		return "", e
	}
	return role, nil
}
func (s *Store) CallbackIdentity(name, secret string) (string, error) {
	if !validName.MatchString(name) || len(secret) != 64 {
		return "", ErrDenied
	}
	var d string
	e := s.DB.QueryRow("SELECT ni.id FROM callback_peers c JOIN node_identity ni ON ni.name=c.name WHERE c.name=? AND c.digest=? AND (c.assist_until=0 OR (c.assist_until>? AND c.last_seen>?))", name, digest(secret), time.Now().UnixMilli(), time.Now().Add(-AssistanceSilence).UnixMilli()).Scan(&d)
	if errors.Is(e, sql.ErrNoRows) {
		return "", ErrDenied
	}
	return d, e
}

type CallbackRequest struct {
	ID     string `json:"id"`
	Method string `json:"method"`
	Path   string `json:"path"`
	Body   []byte `json:"body,omitempty"`
}
type CallbackResult struct {
	ID     string `json:"id"`
	Status int    `json:"status"`
	Body   []byte `json:"body,omitempty"`
}
type callbackCall struct {
	request  CallbackRequest
	result   chan CallbackResult
	received bool
}
type callbackPeer struct {
	queue         chan *callbackCall
	revoked       chan struct{}
	pending       map[string]*callbackCall
	refs, pollers int
}
type CallbackBroker struct {
	mu    sync.Mutex
	peers map[string]*callbackPeer
}

func (b *CallbackBroker) acquire(key string) *callbackPeer {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.peers == nil {
		b.peers = make(map[string]*callbackPeer)
	}
	p := b.peers[key]
	if p == nil {
		p = &callbackPeer{queue: make(chan *callbackCall), revoked: make(chan struct{}), pending: make(map[string]*callbackCall)}
		b.peers[key] = p
	}
	p.refs++
	return p
}
func (b *CallbackBroker) release(key string, p *callbackPeer) {
	b.mu.Lock()
	defer b.mu.Unlock()
	p.refs--
	if p.refs == 0 {
		delete(b.peers, key)
	}
}

// Wake blocked polls and callers as soon as a binding is revoked. The DB
// remains authoritative; this signal only shortens shutdown latency.
func (b *CallbackBroker) Revoke(key string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if p := b.peers[key]; p != nil {
		select {
		case <-p.revoked:
		default:
			close(p.revoked)
		}
	}
}
func (b *CallbackBroker) Pull(ctx context.Context, key string) (CallbackRequest, error) {
	p := b.acquire(key)
	defer b.release(key, p)
	b.mu.Lock()
	if p.pollers >= 4 {
		b.mu.Unlock()
		return CallbackRequest{}, ErrCapacity
	}
	p.pollers++
	b.mu.Unlock()
	defer func() { b.mu.Lock(); p.pollers--; b.mu.Unlock() }()
	select {
	case <-p.revoked:
		return CallbackRequest{}, ErrDenied
	case c := <-p.queue:
		return c.request, nil
	case <-ctx.Done():
		return CallbackRequest{}, ctx.Err()
	}
}
func (b *CallbackBroker) Result(key string, r CallbackResult) error {
	p := b.acquire(key)
	defer b.release(key, p)
	b.mu.Lock()
	defer b.mu.Unlock()
	c := p.pending[r.ID]
	if c == nil {
		return ErrNotFound
	}
	if c.received {
		return errors.New("重复结果")
	}
	if r.Status < 200 || r.Status > 599 || len(r.Body) > CallbackBodyLimit {
		return errors.New("无效回连结果")
	}
	select {
	case c.result <- r:
		c.received = true
		return nil
	default:
		return errors.New("重复结果")
	}
}
func (b *CallbackBroker) call(ctx context.Context, key string, r CallbackRequest) (CallbackResult, error) {
	p := b.acquire(key)
	defer b.release(key, p)
	id, e := Random(16)
	if e != nil {
		return CallbackResult{}, e
	}
	r.ID = id
	c := &callbackCall{request: r, result: make(chan CallbackResult, 1)}
	b.mu.Lock()
	if len(p.pending) >= 16 {
		b.mu.Unlock()
		return CallbackResult{}, ErrCapacity
	}
	p.pending[id] = c
	b.mu.Unlock()
	defer func() { b.mu.Lock(); delete(p.pending, id); b.mu.Unlock() }()
	delivery, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	select {
	case <-p.revoked:
		return CallbackResult{}, ErrDenied
	case p.queue <- c:
	case <-delivery.Done():
		return CallbackResult{}, errors.New("设备未连接或请求超时")
	}
	select {
	case res := <-c.result:
		return res, nil
	case <-p.revoked:
		return CallbackResult{}, errors.New("设备授权已撤销；已交付任务结果未知，不自动重放")
	case <-ctx.Done():
		return CallbackResult{}, errors.New("设备结果未知；不自动重放")
	}
}

type callbackTransport struct {
	store          *Store
	name, identity string
}

func (t callbackTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	var key string
	e := t.store.DB.QueryRow("SELECT digest FROM callback_peers WHERE name=? AND EXISTS(SELECT 1 FROM node_identity WHERE name=? AND id=?) AND (assist_until=0 OR (assist_until>? AND last_seen>?))", t.name, t.name, t.identity, time.Now().UnixMilli(), time.Now().Add(-AssistanceSilence).UnixMilli()).Scan(&key)
	if e != nil {
		return nil, errors.New("回连设备未注册")
	}
	var body []byte
	if r.Body != nil {
		defer r.Body.Close()
		body, e = io.ReadAll(io.LimitReader(r.Body, CallbackBodyLimit+1))
		if e != nil {
			return nil, e
		}
		if len(body) > CallbackBodyLimit {
			return nil, errors.New("请求过大")
		}
	}
	res, e := t.store.Callbacks.call(r.Context(), t.identity, CallbackRequest{Method: r.Method, Path: r.URL.RequestURI(), Body: body})
	if e != nil {
		return nil, e
	}
	return &http.Response{StatusCode: res.Status, Status: fmt.Sprintf("%d %s", res.Status, http.StatusText(res.Status)), Body: io.NopCloser(bytes.NewReader(res.Body)), Header: http.Header{"Content-Type": []string{"application/json"}}, Request: r}, nil
}
func (s *Store) NodeHTTPClient(n Node, timeout time.Duration) *http.Client {
	c := &http.Client{Timeout: timeout, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	if n.IsCallback() {
		if _, e := s.RelayDevice(n.Name); e == nil {
			c.Transport = relayTransport{store: s, name: n.Name, identity: n.Identity}
		} else {
			c.Transport = callbackTransport{store: s, name: n.Name, identity: n.Identity}
		}
	}
	return c
}
