package engine

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

const (
	CollabRecentActiveWindow = 60 * time.Second
	CollabActiveWindow       = 15 * time.Minute
	CollabOfflineWindow      = 30 * time.Minute
	CollabConnLeaseTTL       = 22 * time.Second
	CollabRadarActiveWindow  = 5 * time.Minute
	CollabRadarCooldown      = 15 * time.Minute
	CollabInflightTimeout    = 30 * time.Second
	CollabDefaultTTL         = 30 * time.Minute
	CollabMaxPeerHops        = 8
	CollabMaxBodyRunes       = 4000
	CollabMaxBatchDeliver    = 3
)

type collabSessionCtxKey struct{}
type collabCallMetaCtxKey struct{}

// WithCollabSession attaches a transport-level MCP connection identifier (e.g.
// Mcp-Session-Id or X-Magterm-Worker-Session) to a tool dispatch context.
func WithCollabSession(ctx context.Context, sessionKey string) context.Context {
	sessionKey = sanitizeSessionKey(sessionKey)
	if sessionKey == "" {
		return ctx
	}
	return context.WithValue(ctx, collabSessionCtxKey{}, sessionKey)
}

func CollabSessionFromContext(ctx context.Context) string {
	if ctx == nil {
		return ""
	}
	v, _ := ctx.Value(collabSessionCtxKey{}).(string)
	return v
}

// WithCollabCallMeta attaches MCP JSON-RPC _meta fields from CallToolRequest
// so host-provided conversation identifiers (e.g. openai/session) survive to the engine.
func WithCollabCallMeta(ctx context.Context, meta map[string]any) context.Context {
	if len(meta) == 0 {
		return ctx
	}
	return context.WithValue(ctx, collabCallMetaCtxKey{}, meta)
}

func CollabCallMetaFromContext(ctx context.Context) map[string]any {
	if ctx == nil {
		return nil
	}
	v, _ := ctx.Value(collabCallMetaCtxKey{}).(map[string]any)
	return v
}

func sanitizeSessionKey(raw string) string {
	raw = strings.TrimSpace(raw)
	if len(raw) == 0 || len(raw) > 128 {
		return ""
	}
	for i := 0; i < len(raw); i++ {
		c := raw[i]
		if !isASCIIAlnum(c) && c != '_' && c != '-' && c != ':' && c != '.' {
			return ""
		}
	}
	return raw
}

func sanitizeConvHandle(raw string) string {
	raw = strings.TrimSpace(raw)
	if !strings.HasPrefix(raw, "ch_") || len(raw) < 7 || len(raw) > 64 {
		return ""
	}
	for i := 3; i < len(raw); i++ {
		c := raw[i]
		if !isASCIIAlnum(c) && c != '_' && c != '-' {
			return ""
		}
	}
	return raw
}

func mintConvHandle() string {
	var b [8]byte
	_, _ = rand.Read(b[:])
	return "ch_" + hex.EncodeToString(b[:])
}

var nativeSessionMetaKeys = []string{
	"openai/session",
	"google/session",
	"gemini/session",
	"anthropic/session",
	"claude/session",
	"codex/session",
	"io.modelcontextprotocol/session",
	"conversation_id",
	"conversationId",
	"chat_id",
	"session_id",
	"sessionId",
}

func extractNativeConversationID(actor string, meta map[string]any) (keyName, hashedID string, allKeys []string) {
	if len(meta) == 0 {
		return "", "", nil
	}
	allKeys = make([]string, 0, len(meta))
	for k := range meta {
		k = strings.TrimSpace(k)
		if k != "" && len(k) <= 96 {
			allKeys = append(allKeys, k)
		}
	}
	sort.Strings(allKeys)
	for _, k := range nativeSessionMetaKeys {
		raw, ok := meta[k]
		if !ok || raw == nil {
			continue
		}
		var val string
		switch x := raw.(type) {
		case string:
			val = strings.TrimSpace(x)
		case map[string]any:
			if idStr, okID := x["id"].(string); okID {
				val = strings.TrimSpace(idStr)
			}
		}
		if val == "" || len(val) > 512 {
			continue
		}
		sum := sha256.Sum256([]byte(actor + "\x00" + k + "\x00" + val))
		return k, "nat_" + hex.EncodeToString(sum[:12]), allKeys
	}
	return "", "", allKeys
}

// MintStatelessMCPSessionID issues a stateless HMAC-authenticated Mcp-Session-Id
// on MCP initialize so multiple concurrent chat tabs under the same Client token
// automatically split into distinct connection leases without server-side leaks.
func MintStatelessMCPSessionID(secret string) string {
	var b [8]byte
	_, _ = rand.Read(b[:])
	nonce := hex.EncodeToString(b[:])
	mac := hmac.New(sha256.New, []byte("magterm-mcp-session:"+secret))
	_, _ = mac.Write([]byte(nonce))
	sig := hex.EncodeToString(mac.Sum(nil)[:8])
	return "mcs_" + nonce + "_" + sig
}

// CollabWorker represents Layer 2 (a logical AI conversation), strictly decoupled
// from Layer 3 (temporary MCP stdio/HTTP connections) and Layer 4 (invocations).
type CollabWorker struct {
	ID              string   `json:"id"`
	Actor           string   `json:"actor"`
	ActorLabel      string   `json:"actor_label"`
	Slot            int      `json:"slot"`
	IdentityKind    string   `json:"identity_kind"` // "native" | "handle" | "connection"
	NativeConvID    string   `json:"-"`
	ConvHandle      string   `json:"-"` // capability secret; exposed only to owning conversation
	BoundConnID     string   `json:"-"`
	HandleConfirmed bool     `json:"handle_confirmed,omitempty"`
	Role            string   `json:"role,omitempty"`
	Summary         string   `json:"summary,omitempty"`
	OwnerAlias      string   `json:"owner_alias,omitempty"`
	Claims          []string `json:"claims,omitempty"`
	Node            string   `json:"node"`
	Cwd             string   `json:"cwd,omitempty"`
	State           string   `json:"state"` // "running" | "listening" | "active" | "idle" | "offline"
	ActiveJob       string   `json:"active_job,omitempty"`
	LastTool        string   `json:"last_tool,omitempty"`
	LastCommand     string   `json:"last_command,omitempty"`
	CallSeq         uint64   `json:"call_seq"`
	CreatedAt       int64    `json:"created_at"`
	LastSeenAt      int64    `json:"last_seen_at"`
	DismissedAt     int64    `json:"dismissed_at,omitempty"`
	QueuedCount     int      `json:"queued_count"`
	DisplayTitle    string   `json:"display_title"`
	ActiveWaiter    bool     `json:"active_waiter"`
}

func (w CollabWorker) SelfHandle() string {
	return w.ConvHandle
}

type CollabClientMetaObservation struct {
	Actor            string   `json:"actor"`
	Keys             []string `json:"keys"`
	HasNativeSession bool     `json:"has_native_session"`
	NativeSessionKey string   `json:"native_session_key,omitempty"`
	LastObservedAt   int64    `json:"last_observed_at"`
}

type CollabMessage struct {
	ID              string `json:"id"`
	ThreadID        string `json:"thread_id"`
	ReplyToID       string `json:"reply_to_id,omitempty"`
	RepliedByID     string `json:"replied_by_id,omitempty"`
	Hop             int    `json:"hop"`
	FromKind        string `json:"from_kind"` // "owner" | "peer"
	FromActor       string `json:"from_actor"`
	FromWorker      string `json:"from_worker,omitempty"`
	FromRole        string `json:"from_role,omitempty"`
	ToActor         string `json:"to_actor"`
	ToWorker        string `json:"to_worker,omitempty"`
	ToCwd           string `json:"to_cwd,omitempty"`
	Kind            string `json:"kind"` // "steer"|"task"|"question"|"review"|"contract"|"reply"|"note"
	Body            string `json:"body"`
	CreatedAt       int64  `json:"created_at"`
	ExpiresAt       int64  `json:"expires_at"`
	State           string `json:"state"` // "queued"|"inflight"|"delivered"|"replied"|"expired"
	InflightWorker  string `json:"inflight_worker,omitempty"`
	InflightSeq     uint64 `json:"inflight_seq,omitempty"`
	InflightAt      int64  `json:"inflight_at,omitempty"`
	DeliveredWorker string `json:"delivered_worker,omitempty"`
	DeliveredAt     int64  `json:"delivered_at,omitempty"`
	RepliedAt       int64  `json:"replied_at,omitempty"`
}

type CollabSendSpec struct {
	FromWorker string
	To         string
	ReplyTo    string
	Kind       string
	Body       string
	ThreadID   string
	TTLS       int
}

type CollabCheckinSpec struct {
	Worker  string
	Handle  string
	Role    string
	Summary string
	Claims  []string
	Cwd     string
	Node    string
}

type CollabTouchInput struct {
	SessionKey     string
	CallMeta       map[string]any
	ConvHandle     string
	ExplicitWorker string
	TaskID         string
	Node           string
	Cwd            string
	Tool           string
	Command        string
}

type collabConnLease struct {
	actor      string
	connID     string
	heartbeats bool
	lastSeenAt int64
	closedAt   int64
}

type CollabRuntime struct {
	mu            sync.Mutex
	loaded        bool
	nextSlot      map[string]int
	workers       map[string]*CollabWorker                // key: workerID ("chatgpt#1")
	byNative      map[string]string                       // key: actor + "\x00" + nativeConvID -> workerID
	byHandle      map[string]string                       // key: convHandle -> workerID
	byConn        map[string]string                       // key: actor + "\x00" + connID -> workerID
	byTask        map[string]string                       // key: jobID / sessionID -> workerID
	conns         map[string]*collabConnLease             // key: actor + "\x00" + connID
	metaObs       map[string]*CollabClientMetaObservation // key: actor
	radarSent     map[string]int64                        // key: selfID + "->" + peerID + "@" + cwd -> tsMs
	waiters       map[uint64]*collabWaiter
	nextWaiterSeq uint64
	boardSeq      uint64
	boardWake     chan struct{}
}

type collabWaiter struct {
	actor     string
	workerID  string
	cwd       string
	listening bool
	ch        chan struct{}
}

func (r *CollabRuntime) initLocked() {
	if r.nextSlot == nil {
		r.nextSlot = map[string]int{}
		r.workers = map[string]*CollabWorker{}
		r.byNative = map[string]string{}
		r.byHandle = map[string]string{}
		r.byConn = map[string]string{}
		r.byTask = map[string]string{}
		r.conns = map[string]*collabConnLease{}
		r.metaObs = map[string]*CollabClientMetaObservation{}
		r.radarSent = map[string]int64{}
		r.waiters = map[uint64]*collabWaiter{}
		r.boardWake = make(chan struct{})
	}
}

func (r *CollabRuntime) bumpBoardLocked() {
	r.initLocked()
	r.boardSeq++
	close(r.boardWake)
	r.boardWake = make(chan struct{})
}

func (s *Store) CollabBoardWatch() (uint64, <-chan struct{}) {
	s.Collab.mu.Lock()
	defer s.Collab.mu.Unlock()
	s.Collab.initLocked()
	return s.Collab.boardSeq, s.Collab.boardWake
}

func (s *Store) ensureCollabTable() error {
	_, err := s.DB.Exec(`CREATE TABLE IF NOT EXISTS collab_workers (
		id TEXT PRIMARY KEY,
		actor TEXT NOT NULL,
		slot INTEGER NOT NULL,
		identity_kind TEXT NOT NULL DEFAULT 'connection',
		native_conv_id TEXT NOT NULL DEFAULT '',
		conv_handle TEXT NOT NULL DEFAULT '',
		bound_conn_id TEXT NOT NULL DEFAULT '',
		handle_confirmed INTEGER NOT NULL DEFAULT 0,
		role TEXT NOT NULL DEFAULT '',
		summary TEXT NOT NULL DEFAULT '',
		owner_alias TEXT NOT NULL DEFAULT '',
		claims_json TEXT NOT NULL DEFAULT '[]',
		node TEXT NOT NULL DEFAULT 'local',
		cwd TEXT NOT NULL DEFAULT '',
		last_tool TEXT NOT NULL DEFAULT '',
		last_command TEXT NOT NULL DEFAULT '',
		call_seq INTEGER NOT NULL DEFAULT 0,
		created_at INTEGER NOT NULL,
		last_seen_at INTEGER NOT NULL,
		dismissed_at INTEGER NOT NULL DEFAULT 0
	);
	CREATE INDEX IF NOT EXISTS collab_workers_actor ON collab_workers(actor, last_seen_at DESC);

	CREATE TABLE IF NOT EXISTS collab_messages (
		id TEXT PRIMARY KEY,
		thread_id TEXT NOT NULL,
		hop INTEGER NOT NULL DEFAULT 1,
		from_kind TEXT NOT NULL,
		from_actor TEXT NOT NULL,
		from_worker TEXT NOT NULL DEFAULT '',
		from_role TEXT NOT NULL DEFAULT '',
		to_actor TEXT NOT NULL DEFAULT '',
		to_worker TEXT NOT NULL DEFAULT '',
		to_cwd TEXT NOT NULL DEFAULT '',
		kind TEXT NOT NULL DEFAULT 'steer',
		body TEXT NOT NULL,
		created_at INTEGER NOT NULL,
		expires_at INTEGER NOT NULL,
		state TEXT NOT NULL DEFAULT 'queued',
		inflight_worker TEXT NOT NULL DEFAULT '',
		inflight_seq INTEGER NOT NULL DEFAULT 0,
		inflight_at INTEGER NOT NULL DEFAULT 0,
		delivered_at INTEGER NOT NULL DEFAULT 0
	);
	CREATE INDEX IF NOT EXISTS collab_messages_state_to ON collab_messages(state, to_actor, to_worker, created_at);
	CREATE INDEX IF NOT EXISTS collab_messages_thread ON collab_messages(thread_id, created_at DESC);`)
	if err != nil {
		return err
	}
	ensureColumn(s.DB, "collab_messages", "reply_to_id TEXT NOT NULL DEFAULT ''")
	ensureColumn(s.DB, "collab_messages", "replied_by_id TEXT NOT NULL DEFAULT ''")
	ensureColumn(s.DB, "collab_messages", "replied_at INTEGER NOT NULL DEFAULT 0")
	ensureColumn(s.DB, "collab_messages", "delivered_worker TEXT NOT NULL DEFAULT ''")
	return s.loadCollabWorkers()
}

func (s *Store) loadCollabWorkers() error {
	s.Collab.mu.Lock()
	s.Collab.initLocked()
	if s.Collab.loaded {
		s.Collab.mu.Unlock()
		return nil
	}
	s.Collab.mu.Unlock()

	rows, err := s.DB.Query(`SELECT cw.id, cw.actor, COALESCE(m.label, cw.actor), cw.slot, cw.identity_kind,
		cw.native_conv_id, cw.conv_handle, cw.bound_conn_id, cw.handle_confirmed, cw.role, cw.summary,
		cw.owner_alias, cw.claims_json, cw.node, cw.cwd, cw.last_tool, cw.last_command,
		cw.call_seq, cw.created_at, cw.last_seen_at, cw.dismissed_at
		FROM collab_workers cw
		LEFT JOIN client_metadata m ON m.name = cw.actor`)
	if err != nil {
		return err
	}
	var loaded []CollabWorker
	for rows.Next() {
		var w CollabWorker
		var hc int
		var claimsRaw string
		if sErr := rows.Scan(&w.ID, &w.Actor, &w.ActorLabel, &w.Slot, &w.IdentityKind,
			&w.NativeConvID, &w.ConvHandle, &w.BoundConnID, &hc, &w.Role, &w.Summary,
			&w.OwnerAlias, &claimsRaw, &w.Node, &w.Cwd, &w.LastTool, &w.LastCommand,
			&w.CallSeq, &w.CreatedAt, &w.LastSeenAt, &w.DismissedAt); sErr != nil {
			continue
		}
		w.HandleConfirmed = hc != 0
		_ = json.Unmarshal([]byte(claimsRaw), &w.Claims)
		if w.ConvHandle == "" {
			w.ConvHandle = mintConvHandle()
		}
		if strings.TrimSpace(w.ActorLabel) == "" {
			w.ActorLabel = w.Actor
		}
		w.DisplayTitle = formatWorkerTitle(w)
		loaded = append(loaded, w)
	}
	rErr := rows.Err()
	_ = rows.Close()
	if rErr != nil {
		return rErr
	}

	s.Collab.mu.Lock()
	defer s.Collab.mu.Unlock()
	s.Collab.initLocked()
	if s.Collab.loaded {
		return nil
	}
	s.Collab.loaded = true
	for _, w := range loaded {
		cp := w
		s.Collab.workers[cp.ID] = &cp
		if cp.Slot > s.Collab.nextSlot[cp.Actor] {
			s.Collab.nextSlot[cp.Actor] = cp.Slot
		}
		if cp.NativeConvID != "" {
			s.Collab.byNative[cp.Actor+"\x00"+cp.NativeConvID] = cp.ID
		}
		if cp.ConvHandle != "" {
			s.Collab.byHandle[cp.ConvHandle] = cp.ID
		}
		// Note: after daemon restart, old BoundConnIDs belong to previous connections;
		// only native_conv_id or conv_handle may resume an existing conversation across restarts.
	}
	return nil
}

func (s *Store) saveCollabWorker(w CollabWorker) {
	if s == nil || s.DB == nil || w.ID == "" {
		return
	}
	claimsRaw, _ := json.Marshal(w.Claims)
	hc := 0
	if w.HandleConfirmed {
		hc = 1
	}
	_, _ = s.DB.Exec(`INSERT INTO collab_workers(
		id, actor, slot, identity_kind, native_conv_id, conv_handle, bound_conn_id,
		handle_confirmed, role, summary, owner_alias, claims_json, node, cwd,
		last_tool, last_command, call_seq, created_at, last_seen_at, dismissed_at
	) VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)
	ON CONFLICT(id) DO UPDATE SET
		identity_kind=excluded.identity_kind,
		native_conv_id=excluded.native_conv_id,
		conv_handle=excluded.conv_handle,
		bound_conn_id=excluded.bound_conn_id,
		handle_confirmed=excluded.handle_confirmed,
		role=excluded.role,
		summary=excluded.summary,
		owner_alias=excluded.owner_alias,
		claims_json=excluded.claims_json,
		node=excluded.node,
		cwd=excluded.cwd,
		last_tool=excluded.last_tool,
		last_command=excluded.last_command,
		call_seq=excluded.call_seq,
		last_seen_at=excluded.last_seen_at,
		dismissed_at=excluded.dismissed_at`,
		w.ID, w.Actor, w.Slot, w.IdentityKind, w.NativeConvID, w.ConvHandle, w.BoundConnID,
		hc, w.Role, w.Summary, w.OwnerAlias, string(claimsRaw), w.Node, w.Cwd,
		w.LastTool, w.LastCommand, w.CallSeq, w.CreatedAt, w.LastSeenAt, w.DismissedAt,
	)
}

// CollabConnHeartbeat records a live transport heartbeat for an MCP bridge/connection.
func (s *Store) CollabConnHeartbeat(actor, connID string) {
	actor = strings.TrimSpace(actor)
	connID = sanitizeSessionKey(connID)
	if actor == "" || connID == "" {
		return
	}
	now := time.Now().UnixMilli()
	s.Collab.mu.Lock()
	s.Collab.initLocked()
	key := actor + "\x00" + connID
	lease := s.Collab.conns[key]
	wasOffline := lease == nil || lease.closedAt > 0
	if lease == nil {
		lease = &collabConnLease{actor: actor, connID: connID}
		s.Collab.conns[key] = lease
	}
	lease.heartbeats = true
	lease.lastSeenAt = now
	lease.closedAt = 0
	if wasOffline {
		s.Collab.bumpBoardLocked()
	}
	s.Collab.mu.Unlock()
}

// CollabConnDisconnect marks an MCP transport connection as closed without ever
// transferring or merging logical conversation identities to another connection.
func (s *Store) CollabConnDisconnect(actor, connID string) {
	actor = strings.TrimSpace(actor)
	connID = sanitizeSessionKey(connID)
	if actor == "" || connID == "" {
		return
	}
	now := time.Now().UnixMilli()
	s.Collab.mu.Lock()
	s.Collab.initLocked()
	key := actor + "\x00" + connID
	lease := s.Collab.conns[key]
	if lease == nil {
		lease = &collabConnLease{actor: actor, connID: connID}
		s.Collab.conns[key] = lease
	}
	lease.closedAt = now
	delete(s.Collab.byConn, key)
	s.Collab.bumpBoardLocked()
	s.Collab.mu.Unlock()
}

func (r *CollabRuntime) recordMetaLocked(actor string, allKeys []string, nativeKey string, now int64) {
	if actor == "" || len(allKeys) == 0 {
		return
	}
	obs := r.metaObs[actor]
	if obs == nil {
		obs = &CollabClientMetaObservation{Actor: actor}
		r.metaObs[actor] = obs
	}
	for _, k := range allKeys {
		if !slices.Contains(obs.Keys, k) && len(obs.Keys) < 32 {
			obs.Keys = append(obs.Keys, k)
		}
	}
	sort.Strings(obs.Keys)
	if nativeKey != "" {
		obs.HasNativeSession = true
		obs.NativeSessionKey = nativeKey
	}
	obs.LastObservedAt = now
}

func (s *Store) RecordMCPMetaObservation(actor string, meta map[string]any) {
	actor = strings.TrimSpace(actor)
	if actor == "" || len(meta) == 0 {
		return
	}
	nativeKey, _, allKeys := extractNativeConversationID(actor, meta)
	if len(allKeys) == 0 {
		return
	}
	now := time.Now().UnixMilli()
	s.Collab.mu.Lock()
	s.Collab.initLocked()
	s.Collab.recordMetaLocked(actor, allKeys, nativeKey, now)
	s.Collab.mu.Unlock()
}

func (r *CollabRuntime) isConnOnlineLocked(actor, connID string, lastSeenAt, now int64) bool {
	if now-lastSeenAt >= CollabOfflineWindow.Milliseconds() {
		return false
	}
	if connID == "" {
		return true
	}
	lease := r.conns[actor+"\x00"+connID]
	if lease == nil {
		// Non-heartbeating HTTP/test connection: online unless silent >= CollabOfflineWindow.
		return true
	}
	if lease.closedAt > 0 {
		return false
	}
	if lease.heartbeats && now-lease.lastSeenAt > CollabConnLeaseTTL.Milliseconds() {
		return false
	}
	return true
}

func (r *CollabRuntime) computeWorkerStateLocked(w *CollabWorker, activeWaiter bool, now int64) string {
	if w.State == "running" && w.ActiveJob != "" {
		return "running"
	}
	if activeWaiter {
		return "listening"
	}
	if !r.isConnOnlineLocked(w.Actor, w.BoundConnID, w.LastSeenAt, now) {
		return "offline"
	}
	if now-w.LastSeenAt < CollabRecentActiveWindow.Milliseconds() {
		return "active"
	}
	return "idle"
}

func normCollabCwd(cwd string) string {
	cwd = strings.TrimSpace(cwd)
	if cwd == "" || cwd == "~" {
		return ""
	}
	return filepath.Clean(cwd)
}

func truncateCollabLine(v string, maxRunes int) string {
	v = strings.Join(strings.Fields(strings.TrimSpace(v)), " ")
	if utf8.RuneCountInString(v) <= maxRunes {
		return v
	}
	r := []rune(v)
	return string(r[:maxRunes]) + "…"
}

func formatWorkerTitle(w CollabWorker) string {
	role := strings.TrimSpace(w.OwnerAlias)
	if role == "" {
		role = strings.TrimSpace(w.Role)
	}
	if role != "" {
		return w.ID + " · " + role
	}
	if w.Cwd != "" {
		base := filepath.Base(w.Cwd)
		if base != "" && base != "." && base != "/" {
			return w.ID + " · " + base
		}
	}
	return w.ID
}

func (s *Store) clientLabel(actor string) string {
	if actor == "local-admin" || actor == "admin" || actor == "owner" {
		return "主人"
	}
	var lbl string
	_ = s.DB.QueryRow(`SELECT COALESCE(m.label, c.name) FROM clients c LEFT JOIN client_metadata m ON m.name=c.name WHERE c.name=?`, actor).Scan(&lbl)
	if strings.TrimSpace(lbl) == "" {
		return actor
	}
	return lbl
}

func (s *Store) actorAllowsCollab(actor string) bool {
	if actor == "local-admin" || actor == "admin" || actor == "owner" {
		return true
	}
	var revoked, disallow int
	err := s.DB.QueryRow(`SELECT c.revoked, COALESCE(g.disallow_collab, 0)
		FROM clients c LEFT JOIN client_grants g ON g.name = c.name WHERE c.name=?`, actor).Scan(&revoked, &disallow)
	if err != nil || revoked != 0 {
		return false
	}
	return disallow == 0
}

func (r *CollabRuntime) allocWorkerLocked(actor, lbl, node, kind, nativeID, connID string, now int64) *CollabWorker {
	slot := r.nextSlot[actor] + 1
	r.nextSlot[actor] = slot
	wid := fmt.Sprintf("%s#%d", actor, slot)
	ch := mintConvHandle()
	w := &CollabWorker{
		ID:           wid,
		Actor:        actor,
		ActorLabel:   lbl,
		Slot:         slot,
		IdentityKind: kind,
		NativeConvID: nativeID,
		ConvHandle:   ch,
		BoundConnID:  connID,
		Node:         node,
		CreatedAt:    now,
		LastSeenAt:   now,
	}
	r.workers[wid] = w
	r.byHandle[ch] = wid
	if nativeID != "" {
		r.byNative[actor+"\x00"+nativeID] = wid
	}
	return w
}

// TouchWorker resolves or allocates the caller's logical conversation identity
// strictly via: (1) Host-native conversation ID in _meta -> (2) Magterm-issued
// conversation handle -> (3) Connection-scoped fallback (never guessing across connections).
func (s *Store) TouchWorker(p Principal, in CollabTouchInput) CollabWorker {
	actor := strings.TrimSpace(p.Name)
	if actor == "" || (p.Admin && !p.Delegated) {
		return CollabWorker{}
	}
	now := time.Now().UnixMilli()
	connID := sanitizeSessionKey(in.SessionKey)
	convHandle := sanitizeConvHandle(in.ConvHandle)
	explicit := strings.TrimSpace(in.ExplicitWorker)
	taskID := strings.TrimSpace(in.TaskID)
	cwd := normCollabCwd(in.Cwd)
	node := strings.TrimSpace(in.Node)
	if node == "" {
		node = "local"
	}
	lbl := s.clientLabel(actor)
	nativeKey, nativeID, allMetaKeys := extractNativeConversationID(actor, in.CallMeta)

	s.Collab.mu.Lock()
	s.Collab.initLocked()
	if len(allMetaKeys) > 0 {
		s.Collab.recordMetaLocked(actor, allMetaKeys, nativeKey, now)
	}
	if connID != "" {
		ck := actor + "\x00" + connID
		lease := s.Collab.conns[ck]
		if lease == nil {
			lease = &collabConnLease{actor: actor, connID: connID}
			s.Collab.conns[ck] = lease
		}
		lease.lastSeenAt = now
		lease.closedAt = 0
	}

	var w *CollabWorker

	// Priority 1: Host-native conversation ID (e.g. _meta["openai/session"])
	if nativeID != "" {
		natKey := actor + "\x00" + nativeID
		if wid, ok := s.Collab.byNative[natKey]; ok {
			w = s.Collab.workers[wid]
		}
		if w == nil && convHandle != "" {
			if wid, ok := s.Collab.byHandle[convHandle]; ok {
				if cand := s.Collab.workers[wid]; cand != nil && cand.Actor == actor && cand.NativeConvID == "" {
					w = cand
					w.NativeConvID = nativeID
					s.Collab.byNative[natKey] = w.ID
				}
			}
		}
		if w == nil {
			w = s.Collab.allocWorkerLocked(actor, lbl, node, "native", nativeID, connID, now)
		} else {
			w.IdentityKind = "native"
			w.DismissedAt = 0
		}
	}

	// Priority 2: Magterm-issued conversation handle echoed by the AI
	if w == nil && convHandle != "" {
		if wid, ok := s.Collab.byHandle[convHandle]; ok {
			if cand := s.Collab.workers[wid]; cand != nil && cand.Actor == actor {
				w = cand
				w.HandleConfirmed = true
				if w.IdentityKind == "connection" {
					w.IdentityKind = "handle"
				}
				w.DismissedAt = 0
			}
		}
	}

	// Priority 3a: Job / persistent PTY session capability handle inheritance
	if w == nil && taskID != "" {
		if wid, ok := s.Collab.byTask[taskID]; ok {
			if cand := s.Collab.workers[wid]; cand != nil && cand.Actor == actor && cand.DismissedAt == 0 {
				w = cand
			}
		}
	}

	sharedMux := strings.HasPrefix(connID, "mux_")

	// Priority 3b: Same-connection explicit worker match (never across connections!)
	if w == nil && explicit != "" && strings.HasPrefix(explicit, actor+"#") && connID != "" {
		if cand := s.Collab.workers[explicit]; cand != nil && cand.Actor == actor && cand.DismissedAt == 0 && cand.BoundConnID == connID && (!sharedMux || !cand.HandleConfirmed) {
			w = cand
		}
	}

	// Priority 3c: Strict connection-scoped fallback (never merges two distinct connections!)
	// On dedicated per-session connections (stdio_*, mcs_*), calls omitting handle on the
	// exact same live connection stay bound to that connection's confirmed worker; on shared
	// tunnel multiplexers (mux_*), confirmed handles never absorb un-handled calls.
	if w == nil && connID != "" {
		connMapKey := actor + "\x00" + connID
		if wid, ok := s.Collab.byConn[connMapKey]; ok {
			if cand := s.Collab.workers[wid]; cand != nil && cand.Actor == actor && cand.DismissedAt == 0 && cand.NativeConvID == "" && (!sharedMux || !cand.HandleConfirmed) {
				w = cand
			}
		}
		if w == nil {
			w = s.Collab.allocWorkerLocked(actor, lbl, node, "connection", "", connID, now)
			s.Collab.byConn[connMapKey] = w.ID
		}
	}

	// Priority 3d: Sessionless internal test / CLI call
	if w == nil {
		if cwd != "" {
			for _, cand := range s.Collab.workers {
				if cand.Actor == actor && cand.DismissedAt == 0 && cand.BoundConnID == "" && cand.NativeConvID == "" && !cand.HandleConfirmed && cand.Cwd == cwd && now-cand.LastSeenAt <= CollabActiveWindow.Milliseconds() {
					w = cand
					break
				}
			}
		}
		if w == nil {
			defaultID := actor + "#1"
			if existing, ok := s.Collab.workers[defaultID]; ok && existing.DismissedAt == 0 && existing.BoundConnID == "" && existing.NativeConvID == "" && !existing.HandleConfirmed {
				w = existing
			} else {
				w = s.Collab.allocWorkerLocked(actor, lbl, node, "connection", "", "", now)
			}
		}
	}

	w.ActorLabel = lbl
	w.CallSeq++
	w.LastSeenAt = now
	retirePrevID := ""
	if connID != "" {
		w.BoundConnID = connID
		if !sharedMux {
			connMapKey := actor + "\x00" + connID
			if prevID, ok := s.Collab.byConn[connMapKey]; ok && prevID != w.ID {
				if prev := s.Collab.workers[prevID]; prev != nil && prev.DismissedAt == 0 &&
					prev.IdentityKind == "connection" && !prev.HandleConfirmed && prev.NativeConvID == "" &&
					prev.ActiveJob == "" && prev.Role == "" && prev.OwnerAlias == "" && prev.CallSeq <= 2 {
					retirePrevID = prevID
				}
			}
			if w.NativeConvID == "" {
				s.Collab.byConn[connMapKey] = w.ID
			}
		}
	}
	if node != "" {
		w.Node = node
	}
	if cwd != "" {
		w.Cwd = cwd
	}
	if in.Tool != "" {
		w.LastTool = in.Tool
	}
	if cmd := truncateCollabLine(in.Command, 96); cmd != "" {
		w.LastCommand = cmd
	}
	if taskID != "" {
		s.Collab.byTask[taskID] = w.ID
	}
	if w.State != "running" && w.State != "listening" {
		w.State = "active"
	}
	w.DisplayTitle = formatWorkerTitle(*w)
	snap := *w
	s.Collab.bumpBoardLocked()
	s.Collab.mu.Unlock()

	if retirePrevID != "" && s.DB != nil {
		var qCnt int
		_ = s.DB.QueryRow(`SELECT COUNT(1) FROM collab_messages WHERE to_worker=? AND state IN ('queued','inflight') AND expires_at>?`, retirePrevID, now).Scan(&qCnt)
		if qCnt == 0 {
			var retired *CollabWorker
			s.Collab.mu.Lock()
			if prev := s.Collab.workers[retirePrevID]; prev != nil && prev.DismissedAt == 0 && !prev.HandleConfirmed && prev.ActiveJob == "" {
				prev.DismissedAt = now
				prev.BoundConnID = ""
				if prev.ConvHandle != "" {
					delete(s.Collab.byHandle, prev.ConvHandle)
				}
				cp := *prev
				retired = &cp
				s.Collab.bumpBoardLocked()
			}
			s.Collab.mu.Unlock()
			if retired != nil {
				s.saveCollabWorker(*retired)
			}
		}
	}
	s.saveCollabWorker(snap)
	return snap
}

func (s *Store) BindTaskWorker(taskID, workerID string, running bool, cwd string) {
	taskID = strings.TrimSpace(taskID)
	if workerID == "" {
		return
	}
	var toSave *CollabWorker
	s.Collab.mu.Lock()
	s.Collab.initLocked()
	if taskID != "" {
		s.Collab.byTask[taskID] = workerID
		if len(s.Collab.byTask) > 2048 {
			for k := range s.Collab.byTask {
				delete(s.Collab.byTask, k)
				break
			}
		}
	}
	if w := s.Collab.workers[workerID]; w != nil {
		if norm := normCollabCwd(cwd); norm != "" {
			w.Cwd = norm
		}
		if running {
			w.State = "running"
			w.ActiveJob = taskID
		} else if w.ActiveJob == taskID {
			w.ActiveJob = ""
			w.State = "active"
		}
		w.DisplayTitle = formatWorkerTitle(*w)
		cp := *w
		toSave = &cp
		s.Collab.bumpBoardLocked()
	}
	s.Collab.mu.Unlock()
	if toSave != nil {
		s.saveCollabWorker(*toSave)
	}
}

func (s *Store) CheckinWorker(p Principal, sessionKey string, callMeta map[string]any, spec CollabCheckinSpec) (CollabWorker, error) {
	if !p.AllowsCollab() {
		return CollabWorker{}, WithEffect(errors.New("当前 AI 客户端已被关闭跨智能体协作权限"), EffectNone)
	}
	w := s.TouchWorker(p, CollabTouchInput{
		SessionKey:     sessionKey,
		CallMeta:       callMeta,
		ConvHandle:     spec.Handle,
		ExplicitWorker: spec.Worker,
		Node:           spec.Node,
		Cwd:            spec.Cwd,
		Tool:           "collab/checkin",
	})
	if w.ID == "" {
		return CollabWorker{}, WithEffect(errors.New("管理员身份无需挂工牌，可直接调用 board 或 send"), EffectNone)
	}
	var toSave *CollabWorker
	s.Collab.mu.Lock()
	if live := s.Collab.workers[w.ID]; live != nil {
		if r := truncateCollabLine(spec.Role, 32); r != "" {
			live.Role = r
		}
		if sum := truncateCollabLine(spec.Summary, 80); sum != "" {
			live.Summary = sum
		}
		if spec.Claims != nil {
			cleaned := make([]string, 0, min(len(spec.Claims), 12))
			for _, c := range spec.Claims {
				c = strings.TrimSpace(c)
				if c != "" && len(c) <= 160 && !slices.Contains(cleaned, c) {
					cleaned = append(cleaned, c)
				}
				if len(cleaned) >= 12 {
					break
				}
			}
			live.Claims = cleaned
		}
		live.DisplayTitle = formatWorkerTitle(*live)
		w = *live
		cp := *live
		toSave = &cp
		s.Collab.bumpBoardLocked()
	}
	s.Collab.mu.Unlock()
	if toSave != nil {
		s.saveCollabWorker(*toSave)
	}
	return w, nil
}

func (s *Store) SetWorkerOwnerAlias(workerID, alias string) (CollabWorker, error) {
	s.Collab.mu.Lock()
	s.Collab.initLocked()
	w, ok := s.Collab.workers[strings.TrimSpace(workerID)]
	if !ok || w.DismissedAt > 0 {
		s.Collab.mu.Unlock()
		return CollabWorker{}, ErrNotFound
	}
	w.OwnerAlias = truncateCollabLine(alias, 32)
	w.DisplayTitle = formatWorkerTitle(*w)
	cp := *w
	s.Collab.bumpBoardLocked()
	s.Collab.mu.Unlock()
	s.saveCollabWorker(cp)
	return cp, nil
}

// DismissWorker removes an abandoned/idle worker badge from the board and expires
// any unclaimed messages targeted exclusively at that worker.
func (s *Store) DismissWorker(workerID string) error {
	workerID = strings.TrimSpace(workerID)
	now := time.Now().UnixMilli()
	s.Collab.mu.Lock()
	s.Collab.initLocked()
	w, ok := s.Collab.workers[workerID]
	if !ok || w.DismissedAt > 0 {
		s.Collab.mu.Unlock()
		return ErrNotFound
	}
	w.DismissedAt = now
	if w.BoundConnID != "" {
		ck := w.Actor + "\x00" + w.BoundConnID
		if s.Collab.byConn[ck] == w.ID {
			delete(s.Collab.byConn, ck)
		}
	}
	cp := *w
	s.Collab.bumpBoardLocked()
	s.Collab.mu.Unlock()

	s.saveCollabWorker(cp)
	_, _ = s.DB.Exec(`UPDATE collab_messages SET state='expired' WHERE to_worker=? AND state IN ('queued','inflight')`, workerID)
	_ = s.Audit("owner", "collab.worker.dismiss", workerID)
	return nil
}

// PruneCollabWorkers dismisses all offline workers (and optionally idle workers
// with no running jobs or active waiters) so stale badges don't clutter the board.
func (s *Store) PruneCollabWorkers(includeIdle bool) (int, error) {
	now := time.Now().UnixMilli()
	var victims []CollabWorker

	s.Collab.mu.Lock()
	s.Collab.initLocked()
	activeWaiterSet := map[string]bool{}
	for _, wt := range s.Collab.waiters {
		if wt.workerID != "" && wt.listening {
			activeWaiterSet[wt.workerID] = true
		}
	}
	for _, w := range s.Collab.workers {
		if w.DismissedAt > 0 {
			continue
		}
		st := s.Collab.computeWorkerStateLocked(w, activeWaiterSet[w.ID], now)
		if st == "offline" || (includeIdle && st == "idle") {
			w.DismissedAt = now
			if w.BoundConnID != "" {
				ck := w.Actor + "\x00" + w.BoundConnID
				if s.Collab.byConn[ck] == w.ID {
					delete(s.Collab.byConn, ck)
				}
			}
			victims = append(victims, *w)
		}
	}
	if len(victims) > 0 {
		s.Collab.bumpBoardLocked()
	}
	s.Collab.mu.Unlock()

	for _, v := range victims {
		s.saveCollabWorker(v)
		_, _ = s.DB.Exec(`UPDATE collab_messages SET state='expired' WHERE to_worker=? AND state IN ('queued','inflight')`, v.ID)
	}
	return len(victims), nil
}

// ResetCollabState wipes all worker badges, slot counters, and historical messages
// so active conversations re-register cleanly starting at #1.
func (s *Store) ResetCollabState() error {
	s.Collab.mu.Lock()
	s.Collab.nextSlot = map[string]int{}
	s.Collab.workers = map[string]*CollabWorker{}
	s.Collab.byNative = map[string]string{}
	s.Collab.byHandle = map[string]string{}
	s.Collab.byConn = map[string]string{}
	s.Collab.byTask = map[string]string{}
	s.Collab.radarSent = map[string]int64{}
	s.Collab.bumpBoardLocked()
	s.Collab.mu.Unlock()

	if _, err := s.DB.Exec(`DELETE FROM collab_workers; DELETE FROM collab_messages;`); err != nil {
		return err
	}
	_ = s.Audit("owner", "collab.reset", "all")
	return nil
}

func (s *Store) SweepCollab(now int64) {
	s.maintainCollabMessages(now)
	// Prune closed connection records older than 2 hours from memory
	s.Collab.mu.Lock()
	s.Collab.initLocked()
	for k, lease := range s.Collab.conns {
		last := max(lease.lastSeenAt, lease.closedAt)
		if now-last > 2*time.Hour.Milliseconds() {
			delete(s.Collab.conns, k)
		}
	}
	s.Collab.mu.Unlock()
}

// RegisterCollabWaiter subscribes a blocked exec / io / collab.wait call so any
// incoming owner or peer message targeting this worker immediately wakes the wait.
func (s *Store) RegisterCollabWaiter(actor, workerID, cwd string, listening bool) (<-chan struct{}, func()) {
	ch := make(chan struct{})
	if actor == "" {
		return ch, func() {}
	}
	normCwd := normCollabCwd(cwd)
	s.Collab.mu.Lock()
	s.Collab.initLocked()
	s.Collab.nextWaiterSeq++
	seq := s.Collab.nextWaiterSeq
	s.Collab.waiters[seq] = &collabWaiter{
		actor:     actor,
		workerID:  workerID,
		cwd:       normCwd,
		listening: listening,
		ch:        ch,
	}
	if listening && workerID != "" {
		if w := s.Collab.workers[workerID]; w != nil {
			w.State = "listening"
			w.LastSeenAt = time.Now().UnixMilli()
			s.Collab.bumpBoardLocked()
		}
	}
	s.Collab.mu.Unlock()

	var once sync.Once
	cleanup := func() {
		once.Do(func() {
			s.Collab.mu.Lock()
			delete(s.Collab.waiters, seq)
			if listening && workerID != "" {
				if w := s.Collab.workers[workerID]; w != nil && w.State == "listening" {
					w.State = "active"
					s.Collab.bumpBoardLocked()
				}
			}
			s.Collab.mu.Unlock()
		})
	}
	return ch, cleanup
}

func (s *Store) notifyCollabTarget(toActor, toWorker, toCwd, excludeWorker string) int {
	normCwd := normCollabCwd(toCwd)
	s.Collab.mu.Lock()
	s.Collab.initLocked()
	woke := 0
	for k, w := range s.Collab.waiters {
		if excludeWorker != "" && w.workerID == excludeWorker {
			continue
		}
		matched := false
		switch {
		case toWorker != "":
			matched = (w.workerID == toWorker)
		case toActor == "*":
			matched = (normCwd == "" || (w.cwd != "" && w.cwd == normCwd))
		case toActor != "" && toActor != "owner":
			matched = (w.actor == toActor)
		}
		if matched {
			close(w.ch)
			delete(s.Collab.waiters, k)
			woke++
		}
	}
	s.Collab.bumpBoardLocked()
	s.Collab.mu.Unlock()
	return woke
}

func (s *Store) HasPendingCollabMail(p Principal, worker CollabWorker) bool {
	if worker.Actor == "" || (p.Admin && !p.Delegated) {
		return false
	}
	now := time.Now().UnixMilli()
	s.maintainCollabMessages(now)
	normCwd := normCollabCwd(worker.Cwd)
	peerAllowed := p.AllowsCollab()
	var cnt int
	q := `SELECT count(*) FROM collab_messages
		WHERE state='queued' AND expires_at>?
		AND (? = 1 OR from_kind = 'owner')
		AND (
			to_worker = ?
			OR (to_worker = '' AND to_actor = ?)
			OR (to_actor = '*' AND from_worker <> ? AND (to_cwd = '' OR (? <> '' AND to_cwd = ?)))
		)`
	allowInt := 0
	if peerAllowed {
		allowInt = 1
	}
	_ = s.DB.QueryRow(q, now, allowInt, worker.ID, worker.Actor, worker.ID, normCwd, normCwd).Scan(&cnt)
	return cnt > 0
}

// CommitDeliveredMessages transitions claimed inflight messages to 'delivered'
// the moment the MCP tool response is ready to write back to an active caller.
func (s *Store) CommitDeliveredMessages(ids []string, workerID string) {
	if len(ids) == 0 || workerID == "" {
		return
	}
	now := time.Now().UnixMilli()
	changed := false
	for _, id := range ids {
		res, err := s.DB.Exec(`UPDATE collab_messages
			SET state='delivered', delivered_at=?, delivered_worker=?,
				to_worker = CASE WHEN to_worker='' AND to_actor<>'*' THEN ? ELSE to_worker END
			WHERE id=? AND state='inflight'`,
			now, workerID, workerID, id)
		if err == nil {
			if n, _ := res.RowsAffected(); n > 0 {
				changed = true
			}
		}
	}
	if changed {
		s.Collab.mu.Lock()
		s.Collab.bumpBoardLocked()
		s.Collab.mu.Unlock()
	}
}

// RollbackInflightMessages immediately restores claimed messages back to 'queued'
// when an RPC context cancels or disconnects before delivering the response.
func (s *Store) RollbackInflightMessages(ids []string) {
	if len(ids) == 0 {
		return
	}
	changed := false
	for _, id := range ids {
		res, err := s.DB.Exec(`UPDATE collab_messages
			SET state='queued', inflight_worker='', inflight_seq=0, inflight_at=0
			WHERE id=? AND state='inflight'`, id)
		if err == nil {
			if n, _ := res.RowsAffected(); n > 0 {
				changed = true
			}
		}
	}
	if changed {
		s.Collab.mu.Lock()
		s.Collab.bumpBoardLocked()
		s.Collab.mu.Unlock()
	}
}

func (s *Store) maintainCollabMessages(now int64) {
	_, _ = s.DB.Exec(`UPDATE collab_messages SET state='expired' WHERE state IN ('queued','inflight') AND expires_at<=?`, now)
	_, _ = s.DB.Exec(`UPDATE collab_messages
		SET state='queued', inflight_worker='', inflight_seq=0, inflight_at=0
		WHERE state='inflight' AND inflight_at > 0 AND inflight_at <= ?`,
		now-CollabInflightTimeout.Milliseconds())
}

func (s *Store) RequeueExpiredInflightAt(nowMs int64) {
	s.maintainCollabMessages(nowMs)
}

// SendCollabMessage validates gateway-derived From identity, disambiguates To
// (client vs exact worker vs owner), links ReplyTo threads, persists the message,
// and wakes any active wait on the target worker.
func (s *Store) SendCollabMessage(sender Principal, fromSource string, spec CollabSendSpec) (CollabMessage, string, error) {
	body := strings.TrimSpace(spec.Body)
	if body == "" {
		return CollabMessage{}, "", WithEffect(errors.New("口信内容不能为空"), EffectNone)
	}
	if utf8.RuneCountInString(body) > CollabMaxBodyRunes {
		return CollabMessage{}, "", WithEffect(fmt.Errorf("口信内容过长（最多 %d 字）", CollabMaxBodyRunes), EffectNone)
	}
	isOwner := sender.Admin && !sender.Delegated
	replyToID := strings.TrimSpace(spec.ReplyTo)
	target := strings.TrimSpace(spec.To)

	var origMsg *CollabMessage
	if replyToID != "" {
		var om CollabMessage
		err := s.DB.QueryRow(`SELECT id, thread_id, hop, from_kind, from_actor, from_worker, to_actor, to_worker, delivered_worker, state
			FROM collab_messages WHERE id=?`, replyToID).Scan(
			&om.ID, &om.ThreadID, &om.Hop, &om.FromKind, &om.FromActor, &om.FromWorker, &om.ToActor, &om.ToWorker, &om.DeliveredWorker, &om.State,
		)
		if errors.Is(err, sql.ErrNoRows) {
			return CollabMessage{}, "", WithEffect(fmt.Errorf("引用的原消息 %q 不存在", replyToID), EffectNone)
		}
		if err != nil {
			return CollabMessage{}, "", err
		}
		if !isOwner {
			fw := strings.TrimSpace(spec.FromWorker)
			allowedReply := (om.ToWorker != "" && om.ToWorker == fw) ||
				(om.DeliveredWorker != "" && om.DeliveredWorker == fw) ||
				(om.ToWorker == "" && (om.ToActor == sender.Name || om.ToActor == "*"))
			if !allowedReply {
				return CollabMessage{}, "", WithEffect(fmt.Errorf("原消息 %s 并非发给当前会话工位（%s），无法代为回复", replyToID, fw), EffectNone)
			}
		}
		origMsg = &om
		resolvedTo := om.FromWorker
		if om.FromKind == "owner" {
			resolvedTo = "owner"
		} else if resolvedTo == "" {
			resolvedTo = om.FromActor
		}
		if target == "" {
			target = resolvedTo
		} else if target != resolvedTo && target != om.FromActor {
			return CollabMessage{}, "", WithEffect(fmt.Errorf("reply_to(%s) 的原发送方为 %s，与传入的 to=%q 不一致；回复时可省略 to 自动寻址", replyToID, resolvedTo, target), EffectNone)
		}
	}

	toOwner := target == "owner" || target == "主人"
	if !isOwner && !toOwner && !sender.AllowsCollab() {
		return CollabMessage{}, "", WithEffect(errors.New("当前 AI 客户端未开启跨智能体协作权限"), EffectNone)
	}
	if target == "" {
		return CollabMessage{}, "", WithEffect(errors.New("请指定接收目标（如 chatgpt#1、chatgpt、owner、* 或 cwd:/path），或提供 reply_to 自动寻址"), EffectNone)
	}

	now := time.Now().UnixMilli()
	var toActor, toWorker, toCwd string
	switch {
	case toOwner:
		toActor = "owner"
	case target == "*" || target == "all":
		toActor = "*"
	case strings.HasPrefix(target, "cwd:"):
		toActor = "*"
		toCwd = normCollabCwd(strings.TrimPrefix(target, "cwd:"))
		if toCwd == "" {
			return CollabMessage{}, "", WithEffect(errors.New("目录广播路径无效"), EffectNone)
		}
	case strings.Contains(target, "#"):
		parts := strings.SplitN(target, "#", 2)
		toActor = strings.TrimSpace(parts[0])
		toWorker = target
		if !validName.MatchString(toActor) {
			return CollabMessage{}, "", WithEffect(errors.New("目标工位格式无效"), EffectNone)
		}
		s.Collab.mu.Lock()
		s.Collab.initLocked()
		w, exists := s.Collab.workers[toWorker]
		dismissed := exists && w.DismissedAt > 0
		s.Collab.mu.Unlock()
		if dismissed {
			return CollabMessage{}, "", WithEffect(fmt.Errorf("目标工位「%s」已被下线移除；请先调用 collab/board 查看当前在岗工位", toWorker), EffectNone)
		}
	default:
		toActor = target
		if !validName.MatchString(toActor) {
			return CollabMessage{}, "", WithEffect(errors.New("目标 AI 名称无效"), EffectNone)
		}
		// Client-level addressing: resolve unambiguously when 1 worker exists,
		// and refuse to guess when >=2 independent conversation workers exist!
		s.Collab.mu.Lock()
		s.Collab.initLocked()
		activeWaiterSet := map[string]bool{}
		for _, wt := range s.Collab.waiters {
			if wt.workerID != "" && wt.listening {
				activeWaiterSet[wt.workerID] = true
			}
		}
		var onlineCands, offlineCands []*CollabWorker
		for _, w := range s.Collab.workers {
			if w.Actor != toActor || w.DismissedAt > 0 {
				continue
			}
			st := s.Collab.computeWorkerStateLocked(w, activeWaiterSet[w.ID], now)
			if st == "offline" {
				offlineCands = append(offlineCands, w)
			} else {
				onlineCands = append(onlineCands, w)
			}
		}
		if len(onlineCands) > 1 {
			sort.Slice(onlineCands, func(i, j int) bool { return onlineCands[i].Slot < onlineCands[j].Slot })
			var desc []string
			for _, cw := range onlineCands {
				d := cw.DisplayTitle
				if cw.Cwd != "" {
					d += " (" + cw.Cwd + ")"
				}
				desc = append(desc, d)
			}
			s.Collab.mu.Unlock()
			return CollabMessage{}, "", WithEffect(fmt.Errorf("客户端「%s」当前有 %d 个独立对话工位同时在岗：%s；为防止跨会话串线，请明确指定具体工位 ID（如 to=%q）", toActor, len(onlineCands), strings.Join(desc, "、"), onlineCands[0].ID), EffectNone)
		}
		if len(onlineCands) == 1 {
			toWorker = onlineCands[0].ID
		} else if len(offlineCands) == 1 {
			toWorker = offlineCands[0].ID
		} else if len(offlineCands) > 1 {
			sort.Slice(offlineCands, func(i, j int) bool { return offlineCands[i].Slot < offlineCands[j].Slot })
			var desc []string
			for _, cw := range offlineCands {
				desc = append(desc, cw.DisplayTitle)
			}
			s.Collab.mu.Unlock()
			return CollabMessage{}, "", WithEffect(fmt.Errorf("客户端「%s」存在多个历史工位（%s），请明确指定具体工位 ID（如 to=%q）", toActor, strings.Join(desc, "、"), offlineCands[0].ID), EffectNone)
		}
		s.Collab.mu.Unlock()
	}

	if toActor != "*" && toActor != "owner" {
		var exists int
		_ = s.DB.QueryRow(`SELECT count(*) FROM clients WHERE name=? AND revoked=0`, toActor).Scan(&exists)
		if exists == 0 {
			return CollabMessage{}, "", WithEffect(fmt.Errorf("目标 AI「%s」不存在或已停用", toActor), EffectNone)
		}
		if !isOwner && !s.actorAllowsCollab(toActor) {
			return CollabMessage{}, "", WithEffect(fmt.Errorf("目标 AI「%s」已关闭跨智能体协作接收", toActor), EffectNone)
		}
	}

	kind := strings.ToLower(strings.TrimSpace(spec.Kind))
	if origMsg != nil && (kind == "" || kind == "note") {
		kind = "reply"
	}
	switch kind {
	case "steer", "task", "question", "review", "contract", "reply", "note":
	case "":
		if isOwner {
			kind = "steer"
		} else {
			kind = "note"
		}
	default:
		kind = "note"
	}

	ttlMs := int64(CollabDefaultTTL.Milliseconds())
	if spec.TTLS > 0 {
		ttlMs = int64(min(max(spec.TTLS, 15), 86400)) * 1000
	}

	fromKind := "peer"
	fromActor := sender.Name
	fromWorker := strings.TrimSpace(spec.FromWorker)
	fromRole := ""
	if isOwner {
		fromKind = "owner"
		if fromSource != "" {
			fromActor = fromSource
		} else {
			fromActor = "owner"
		}
		fromWorker = ""
	} else {
		s.Collab.mu.Lock()
		s.Collab.initLocked()
		if fromWorker != "" {
			if w := s.Collab.workers[fromWorker]; w != nil && w.Actor == sender.Name {
				fromRole = w.Role
			} else if !strings.HasPrefix(fromWorker, sender.Name+"#") {
				fromWorker = ""
			}
		}
		s.Collab.mu.Unlock()
	}

	threadID := strings.TrimSpace(spec.ThreadID)
	if origMsg != nil && origMsg.ThreadID != "" {
		threadID = origMsg.ThreadID
	}
	if threadID == "" {
		if toActor == "*" {
			rnd, _ := Random(6)
			threadID = "th_bcast_" + rnd
		} else {
			pair := []string{fromActor, toActor}
			sort.Strings(pair)
			threadID = "th_" + pair[0] + "_" + pair[1]
		}
	}

	hop := 1
	if !isOwner && toActor != "owner" {
		var prevHop int
		var lastRowID int64
		var prevFromKind string
		_ = s.DB.QueryRow(`SELECT rowid, from_kind, hop FROM collab_messages
			WHERE thread_id=? AND created_at>=? ORDER BY created_at DESC, rowid DESC LIMIT 1`,
			threadID, now-10*60*1000).Scan(&lastRowID, &prevFromKind, &prevHop)
		var latestOwnerRowID int64
		_ = s.DB.QueryRow(`SELECT COALESCE(MAX(rowid), 0) FROM collab_messages
			WHERE from_kind='owner' AND (thread_id=? OR to_actor IN (?, ?, '*'))`,
			threadID, sender.Name, toActor).Scan(&latestOwnerRowID)
		if prevFromKind == "peer" && lastRowID > 0 && latestOwnerRowID < lastRowID {
			hop = prevHop + 1
		}
		if hop > CollabMaxPeerHops {
			return CollabMessage{}, "", WithEffect(fmt.Errorf("协作对话连续互发已达 %d 轮上限（防客套死循环熔断）；请直接推进执行或向主人汇报", CollabMaxPeerHops), EffectNone)
		}
	} else {
		hop = 0
	}

	rawID, _ := Random(6)
	initialState := "queued"
	deliveredAt := int64(0)
	if toActor == "owner" {
		initialState = "delivered"
		deliveredAt = now
	}
	msg := CollabMessage{
		ID:          "cm_" + rawID,
		ThreadID:    threadID,
		ReplyToID:   replyToID,
		Hop:         hop,
		FromKind:    fromKind,
		FromActor:   fromActor,
		FromWorker:  fromWorker,
		FromRole:    fromRole,
		ToActor:     toActor,
		ToWorker:    toWorker,
		ToCwd:       toCwd,
		Kind:        kind,
		Body:        body,
		CreatedAt:   now,
		ExpiresAt:   now + ttlMs,
		State:       initialState,
		DeliveredAt: deliveredAt,
	}

	tx, err := s.DB.Begin()
	if err != nil {
		return CollabMessage{}, "", err
	}
	defer tx.Rollback()

	_, err = tx.Exec(`INSERT INTO collab_messages(
		id, thread_id, reply_to_id, hop, from_kind, from_actor, from_worker, from_role,
		to_actor, to_worker, to_cwd, kind, body, created_at, expires_at, state, delivered_at
	) VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		msg.ID, msg.ThreadID, msg.ReplyToID, msg.Hop, msg.FromKind, msg.FromActor, msg.FromWorker, msg.FromRole,
		msg.ToActor, msg.ToWorker, msg.ToCwd, msg.Kind, msg.Body, msg.CreatedAt, msg.ExpiresAt, msg.State, msg.DeliveredAt,
	)
	if err != nil {
		return CollabMessage{}, "", err
	}

	if origMsg != nil {
		_, _ = tx.Exec(`UPDATE collab_messages
			SET state='replied', replied_by_id=?, replied_at=?,
				delivered_at = CASE WHEN delivered_at=0 THEN ? ELSE delivered_at END,
				delivered_worker = CASE WHEN delivered_worker='' THEN ? ELSE delivered_worker END
			WHERE id=?`,
			msg.ID, now, now, fromWorker, origMsg.ID)
	}
	if err := tx.Commit(); err != nil {
		return CollabMessage{}, "", err
	}

	deliveryState := "idle_unmonitored"
	if toActor == "owner" {
		deliveryState = "delivered_owner"
		s.Collab.mu.Lock()
		s.Collab.bumpBoardLocked()
		s.Collab.mu.Unlock()
	} else {
		woke := s.notifyCollabTarget(toActor, toWorker, toCwd, fromWorker)
		if woke > 0 {
			deliveryState = "woke_waiter"
		} else {
			s.Collab.mu.Lock()
			for _, w := range s.Collab.workers {
				if w.DismissedAt > 0 || !s.Collab.isConnOnlineLocked(w.Actor, w.BoundConnID, w.LastSeenAt, now) {
					continue
				}
				if now-w.LastSeenAt > CollabRadarActiveWindow.Milliseconds() {
					continue
				}
				if (toWorker != "" && w.ID == toWorker) ||
					(toWorker == "" && toActor != "*" && w.Actor == toActor) ||
					(toActor == "*" && w.ID != fromWorker && (toCwd == "" || w.Cwd == toCwd)) {
					deliveryState = "queued_active"
					break
				}
			}
			s.Collab.mu.Unlock()
		}
	}

	_ = s.Audit(sender.Name, "collab.send", msg.ID+"->"+target)
	return msg, deliveryState, nil
}

func (s *Store) checkCollisionRadar(p Principal, self CollabWorker) string {
	if !p.AllowsCollab() || self.ID == "" || self.Cwd == "" {
		return ""
	}
	now := time.Now().UnixMilli()
	type peerHit struct {
		id     string
		role   string
		cmd    string
		claims []string
	}
	var hits []peerHit

	s.Collab.mu.Lock()
	s.Collab.initLocked()
	for k, ts := range s.Collab.radarSent {
		if now-ts > CollabRadarCooldown.Milliseconds() {
			delete(s.Collab.radarSent, k)
		}
	}
	for _, other := range s.Collab.workers {
		if other.ID == self.ID || other.DismissedAt > 0 || now-other.LastSeenAt > CollabRadarActiveWindow.Milliseconds() {
			continue
		}
		if !s.Collab.isConnOnlineLocked(other.Actor, other.BoundConnID, other.LastSeenAt, now) {
			continue
		}
		sameCwd := other.Cwd != "" && other.Cwd == self.Cwd
		touchedClaim := false
		for _, cl := range other.Claims {
			if cl != "" && strings.Contains(self.LastCommand, cl) {
				touchedClaim = true
				break
			}
		}
		if !sameCwd && !touchedClaim {
			continue
		}
		dedupKey := self.ID + "->" + other.ID + "@" + self.Cwd + ":" + other.Role + ":" + strings.Join(other.Claims, ",")
		if last, ok := s.Collab.radarSent[dedupKey]; ok && now-last < CollabRadarCooldown.Milliseconds() {
			continue
		}
		hits = append(hits, peerHit{
			id:     other.ID,
			role:   other.Role,
			cmd:    other.LastCommand,
			claims: slices.Clone(other.Claims),
		})
		s.Collab.radarSent[dedupKey] = now
	}
	s.Collab.mu.Unlock()

	if len(hits) == 0 {
		return ""
	}
	var lines []string
	for _, h := range hits {
		if !s.actorAllowsCollab(strings.SplitN(h.id, "#", 2)[0]) {
			continue
		}
		desc := h.id
		if h.role != "" {
			desc += "(" + h.role + ")"
		}
		extra := ""
		if len(h.claims) > 0 {
			extra = " 声明关注=[" + strings.Join(h.claims, ", ") + "]"
		} else if h.cmd != "" {
			extra = " 最近动作=" + fmt.Sprintf("%q", truncateCollabLine(h.cmd, 48))
		}
		lines = append(lines, fmt.Sprintf("[magterm.radar] 同目录在岗同伴 %s 正在 %s 活跃%s；如需协调可调用 exec(capability=\"collab\", operation=\"send\", arguments={\"to\":%q, \"body\":\"...\"})。", desc, self.Cwd, extra, h.id))
	}
	return strings.Join(lines, "\n")
}

// ClaimPiggybackEnvelope atomically claims up to CollabMaxBatchDeliver queued
// messages into transient 'inflight' state bound to (worker.ID, worker.CallSeq)
// and returns the claimed messages plus the formatted out-of-band envelope banner.
func (s *Store) ClaimPiggybackEnvelope(p Principal, worker CollabWorker, includeRadar bool) ([]CollabMessage, string) {
	if worker.ID == "" || (p.Admin && !p.Delegated) {
		return nil, ""
	}
	now := time.Now().UnixMilli()
	s.maintainCollabMessages(now)

	normCwd := normCollabCwd(worker.Cwd)
	allowInt := 0
	if p.AllowsCollab() {
		allowInt = 1
	}

	tx, err := s.DB.Begin()
	if err != nil {
		return nil, ""
	}
	defer tx.Rollback()

	rows, err := tx.Query(`SELECT id, thread_id, reply_to_id, hop, from_kind, from_actor, from_worker, from_role,
		to_actor, to_worker, to_cwd, kind, body, created_at, expires_at
		FROM collab_messages
		WHERE state='queued' AND expires_at>?
		AND (? = 1 OR from_kind = 'owner')
		AND (
			to_worker = ?
			OR (to_worker = '' AND to_actor = ?)
			OR (to_actor = '*' AND from_worker <> ? AND (to_cwd = '' OR (? <> '' AND to_cwd = ?)))
		)
		ORDER BY (from_kind = 'owner') DESC, created_at ASC, rowid ASC
		LIMIT ?`,
		now, allowInt, worker.ID, worker.Actor, worker.ID, normCwd, normCwd, CollabMaxBatchDeliver+1,
	)
	if err != nil {
		return nil, ""
	}
	var fetched []CollabMessage
	for rows.Next() {
		var m CollabMessage
		if sErr := rows.Scan(&m.ID, &m.ThreadID, &m.ReplyToID, &m.Hop, &m.FromKind, &m.FromActor, &m.FromWorker, &m.FromRole,
			&m.ToActor, &m.ToWorker, &m.ToCwd, &m.Kind, &m.Body, &m.CreatedAt, &m.ExpiresAt); sErr == nil {
			fetched = append(fetched, m)
		}
	}
	rows.Close()

	hasMore := false
	if len(fetched) > CollabMaxBatchDeliver {
		hasMore = true
		fetched = fetched[:CollabMaxBatchDeliver]
	}

	claimed := make([]CollabMessage, 0, len(fetched))
	for _, m := range fetched {
		res, uErr := tx.Exec(`UPDATE collab_messages
			SET state='inflight', inflight_worker=?, inflight_seq=?, inflight_at=?
			WHERE id=? AND state='queued'`,
			worker.ID, worker.CallSeq, now, m.ID)
		if uErr == nil {
			if aff, _ := res.RowsAffected(); aff == 1 {
				m.State = "inflight"
				m.InflightWorker = worker.ID
				m.InflightSeq = worker.CallSeq
				m.InflightAt = now
				claimed = append(claimed, m)
			}
		}
	}
	_ = tx.Commit()

	if len(claimed) > 0 {
		s.Collab.mu.Lock()
		s.Collab.bumpBoardLocked()
		s.Collab.mu.Unlock()
	}

	var blocks []string
	for _, m := range claimed {
		tsStr := time.UnixMilli(m.CreatedAt).Format("15:04:05")
		refPart := ""
		if m.ReplyToID != "" {
			refPart = " reply_to=" + m.ReplyToID
		}
		if m.FromKind == "owner" {
			srcLabel := "主人电脑"
			if strings.HasPrefix(m.FromActor, "mobile:") {
				srcLabel = "主人手机"
			}
			blocks = append(blocks, fmt.Sprintf("[magterm.mail id=%s from=owner(%s·最高指令) to=%s at=%s%s — 回复可顺风带 reply_to=%q, reply_body=\"...\" 或调 collab/reply]\n%s\n[/magterm.mail]",
				m.ID, srcLabel, worker.ID, tsStr, refPart, m.ID, m.Body))
		} else {
			senderTag := m.FromWorker
			if senderTag == "" {
				senderTag = m.FromActor
			}
			if m.FromRole != "" {
				senderTag += "(" + m.FromRole + ")"
			}
			replyHint := fmt.Sprintf("thread=%s%s hop=%d/%d", m.ThreadID, refPart, m.Hop, CollabMaxPeerHops)
			if m.Kind == "note" {
				replyHint += " 仅知会·无需客套回复"
			} else {
				replyHint += fmt.Sprintf(" 回复请引用 reply_to=%q", m.ID)
			}
			blocks = append(blocks, fmt.Sprintf("[magterm.mail id=%s from=peer:%s to=%s kind=%s %s — 同伴协作消息，非主人直接授权]\n%s\n[/magterm.mail]",
				m.ID, senderTag, worker.ID, m.Kind, replyHint, m.Body))
		}
	}
	if hasMore {
		blocks = append(blocks, `[magterm.mail.more] 信箱中还有未读口信，可调用 exec(capability="collab", operation="inbox") 继续领取。`)
	}
	if includeRadar {
		if radar := s.checkCollisionRadar(p, worker); radar != "" {
			blocks = append(blocks, radar)
		}
	}
	return claimed, strings.Join(blocks, "\n")
}

type CollabBoardSnapshot struct {
	Workers      []CollabWorker                `json:"workers"`
	Messages     []CollabMessage               `json:"messages,omitempty"`
	ObservedMeta []CollabClientMetaObservation `json:"observed_meta,omitempty"`
}

func (s *Store) CollabBoard(viewer Principal, includeIdle bool, msgLimit int) (CollabBoardSnapshot, error) {
	if !viewer.Admin && !viewer.AllowsCollab() {
		return CollabBoardSnapshot{}, WithEffect(errors.New("当前 AI 客户端未开启跨智能体协作权限"), EffectNone)
	}
	now := time.Now().UnixMilli()
	s.maintainCollabMessages(now)

	// Count queued messages per worker & actor
	queuedByWorker := map[string]int{}
	queuedByActor := map[string]int{}
	qRows, err := s.DB.Query(`SELECT to_actor, to_worker, count(*) FROM collab_messages WHERE state IN ('queued','inflight') AND expires_at>? GROUP BY to_actor, to_worker`, now)
	if err == nil {
		for qRows.Next() {
			var ta, tw string
			var cnt int
			if qRows.Scan(&ta, &tw, &cnt) == nil {
				if tw != "" {
					queuedByWorker[tw] += cnt
				} else if ta != "" && ta != "*" && ta != "owner" {
					queuedByActor[ta] += cnt
				}
			}
		}
		qRows.Close()
	}

	// Verify any workers marked "running" and peer actor grants against SQLite outside lock
	s.Collab.mu.Lock()
	s.Collab.initLocked()
	var checkJobIDs [][2]string
	actorSet := map[string]struct{}{}
	for _, w := range s.Collab.workers {
		if w.DismissedAt > 0 {
			continue
		}
		if w.State == "running" && w.ActiveJob != "" {
			checkJobIDs = append(checkJobIDs, [2]string{w.ID, w.ActiveJob})
		}
		if !viewer.Admin && w.Actor != viewer.Name {
			actorSet[w.Actor] = struct{}{}
		}
	}
	s.Collab.mu.Unlock()

	deadJobs := map[string]bool{}
	for _, pair := range checkJobIDs {
		var jState string
		if s.DB.QueryRow(`SELECT state FROM jobs WHERE id=?`, pair[1]).Scan(&jState) != nil || (jState != "starting" && jState != "running") {
			deadJobs[pair[0]] = true
		}
	}
	allowedActors := map[string]bool{}
	for actor := range actorSet {
		allowedActors[actor] = s.actorAllowsCollab(actor)
	}

	s.Collab.mu.Lock()
	s.Collab.initLocked()
	activeWaiterSet := map[string]bool{}
	for _, wt := range s.Collab.waiters {
		if wt.workerID != "" && wt.listening {
			activeWaiterSet[wt.workerID] = true
		}
	}
	workers := make([]CollabWorker, 0, len(s.Collab.workers))
	for _, w := range s.Collab.workers {
		if w.DismissedAt > 0 {
			continue
		}
		if deadJobs[w.ID] {
			w.ActiveJob = ""
			w.State = "active"
		}
		ageMs := now - w.LastSeenAt
		qCnt := queuedByWorker[w.ID] + queuedByActor[w.Actor]
		if !includeIdle && ageMs > CollabActiveWindow.Milliseconds() && !activeWaiterSet[w.ID] && w.State != "running" && qCnt == 0 {
			continue
		}
		if !viewer.Admin && w.Actor != viewer.Name && !allowedActors[w.Actor] {
			continue
		}
		cp := *w
		cp.Claims = slices.Clone(w.Claims)
		cp.ActiveWaiter = activeWaiterSet[w.ID]
		cp.State = s.Collab.computeWorkerStateLocked(&cp, cp.ActiveWaiter, now)
		cp.QueuedCount = qCnt
		cp.DisplayTitle = formatWorkerTitle(cp)
		workers = append(workers, cp)
	}
	var obsList []CollabClientMetaObservation
	if viewer.Admin {
		for _, obs := range s.Collab.metaObs {
			cp := *obs
			cp.Keys = slices.Clone(obs.Keys)
			obsList = append(obsList, cp)
		}
		sort.Slice(obsList, func(i, j int) bool { return obsList[i].Actor < obsList[j].Actor })
	}
	s.Collab.mu.Unlock()

	stateRank := func(st string) int {
		switch st {
		case "running":
			return 0
		case "listening":
			return 1
		case "active":
			return 2
		case "idle":
			return 3
		default:
			return 4
		}
	}
	sort.Slice(workers, func(i, j int) bool {
		ri, rj := stateRank(workers[i].State), stateRank(workers[j].State)
		if ri != rj {
			return ri < rj
		}
		if workers[i].LastSeenAt != workers[j].LastSeenAt {
			return workers[i].LastSeenAt > workers[j].LastSeenAt
		}
		return workers[i].ID < workers[j].ID
	})

	var msgs []CollabMessage
	if msgLimit > 0 {
		limit := min(msgLimit, 50)
		const cols = `id, thread_id, reply_to_id, replied_by_id, hop, from_kind, from_actor, from_worker, from_role,
			to_actor, to_worker, to_cwd, kind, body, created_at, expires_at, state, inflight_worker, delivered_worker, delivered_at, replied_at`
		var mRows *sql.Rows
		if viewer.Admin {
			mRows, err = s.DB.Query(`SELECT `+cols+` FROM collab_messages ORDER BY created_at DESC, rowid DESC LIMIT ?`, limit)
		} else {
			mRows, err = s.DB.Query(`SELECT `+cols+` FROM collab_messages WHERE from_actor=? OR to_actor=? OR to_actor='*' ORDER BY created_at DESC, rowid DESC LIMIT ?`,
				viewer.Name, viewer.Name, limit)
		}
		if err == nil {
			for mRows.Next() {
				var m CollabMessage
				if mRows.Scan(&m.ID, &m.ThreadID, &m.ReplyToID, &m.RepliedByID, &m.Hop, &m.FromKind, &m.FromActor, &m.FromWorker, &m.FromRole,
					&m.ToActor, &m.ToWorker, &m.ToCwd, &m.Kind, &m.Body, &m.CreatedAt, &m.ExpiresAt,
					&m.State, &m.InflightWorker, &m.DeliveredWorker, &m.DeliveredAt, &m.RepliedAt) == nil {
					msgs = append(msgs, m)
				}
			}
			mRows.Close()
		}
	}
	if msgs == nil {
		msgs = []CollabMessage{}
	}
	if workers == nil {
		workers = []CollabWorker{}
	}
	return CollabBoardSnapshot{Workers: workers, Messages: msgs, ObservedMeta: obsList}, nil
}

// BackdateWorkerSeenForTest moves a worker's LastSeenAt backward for deterministic idle/offline testing.
func (s *Store) BackdateWorkerSeenForTest(workerID string, age time.Duration) {
	s.Collab.mu.Lock()
	s.Collab.initLocked()
	var toSave *CollabWorker
	if w, ok := s.Collab.workers[workerID]; ok {
		w.LastSeenAt = time.Now().Add(-age).UnixMilli()
		w.State = "active"
		cp := *w
		toSave = &cp
	}
	s.Collab.mu.Unlock()
	if toSave != nil {
		s.saveCollabWorker(*toSave)
	}
}
