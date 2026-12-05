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
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"
)

const (
	CollabRecentActiveWindow = 60 * time.Second
	CollabActiveWindow       = 15 * time.Minute
	CollabOfflineWindow      = 30 * time.Minute
	CollabConnLeaseTTL       = 22 * time.Second
	CollabRadarActiveWindow  = 5 * time.Minute
	CollabRadarCooldown      = 60 * time.Minute
	CollabInflightTimeout    = 30 * time.Second
	CollabDefaultTTL         = 30 * time.Minute
	CollabMaxPeerHops        = 16
	CollabPiggybackBytes     = 32 << 10
	CollabInboxBatchBytes    = 512 << 10
	CollabMaxBatchDeliver    = 8
	CollabMaxExplicitDeliver = 20
)

type collabSessionCtxKey struct{}
type collabCallMetaCtxKey struct{}
type collabStatelessHTTPCtxKey struct{}

// Modern HTTP has no session identity contract. Do not reuse a legacy
// transport header as a conversation locator even when a client sends one.
func WithCollabStatelessHTTP(ctx context.Context) context.Context {
	ctx = context.WithValue(ctx, collabSessionCtxKey{}, "")
	return context.WithValue(ctx, collabStatelessHTTPCtxKey{}, true)
}
func CollabStatelessHTTP(ctx context.Context) bool {
	if ctx == nil {
		return false
	}
	v, _ := ctx.Value(collabStatelessHTTPCtxKey{}).(bool)
	return v
}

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

// NamedLocalTransport identifies the actual random connection IDs emitted by
// magterm mcp --client. They identify a subprocess, never a conversation.
func NamedLocalTransport(raw string) bool {
	id, ok := strings.CutPrefix(sanitizeSessionKey(raw), "stdio_")
	if !ok || len(id) != 16 {
		return false
	}
	_, err := hex.DecodeString(id)
	return err == nil
}

func HasNativeConversation(actor string, meta map[string]any) bool {
	_, id, _ := extractNativeConversationID(actor, meta)
	return id != ""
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

func MintStatelessMCPSessionID(secret string) string {
	var b [8]byte
	_, _ = rand.Read(b[:])
	nonce := hex.EncodeToString(b[:])
	mac := hmac.New(sha256.New, []byte("magterm-mcp-session:"+secret))
	_, _ = mac.Write([]byte(nonce))
	sig := hex.EncodeToString(mac.Sum(nil)[:8])
	return "mcs_" + nonce + "_" + sig
}

type CollabWorker struct {
	ID              string   `json:"id"`
	Actor           string   `json:"actor"`
	ActorLabel      string   `json:"actor_label"`
	Slot            int      `json:"slot"`
	IdentityKind    string   `json:"identity_kind"`
	NativeConvID    string   `json:"-"`
	ConvHandle      string   `json:"-"`
	BoundConnID     string   `json:"-"`
	HandleConfirmed bool     `json:"handle_confirmed,omitempty"`
	Role            string   `json:"role,omitempty"`
	Summary         string   `json:"summary,omitempty"`
	OwnerAlias      string   `json:"owner_alias,omitempty"`
	Claims          []string `json:"claims,omitempty"`
	Node            string   `json:"node"`
	Cwd             string   `json:"cwd,omitempty"`
	State           string   `json:"state"`
	ActiveJob       string   `json:"active_job,omitempty"`
	LastTool        string   `json:"last_tool,omitempty"`
	LastCommand     string   `json:"last_command,omitempty"`
	CallSeq         uint64   `json:"call_seq"`
	CreatedAt       int64    `json:"created_at"`
	LastSeenAt      int64    `json:"last_seen_at"`
	DismissedAt     int64    `json:"dismissed_at,omitempty"`
	QueuedCount     int      `json:"queued_count"`
	PendingAckCount int      `json:"pending_ack_count"`
	InFlight        int      `json:"inflight"`
	ReceptionState  string   `json:"reception_state"`
	HostKind        string   `json:"host_kind,omitempty"`
	HostLocator     string   `json:"host_locator,omitempty"`
	LocatorVerified bool     `json:"locator_verified"`
	WakeSupported   bool     `json:"wake_supported"`
	WakePending     bool     `json:"wake_pending"`
	DisplayTitle    string   `json:"display_title"`
	ActiveWaiter    bool     `json:"active_waiter"`
	ConnectionState string   `json:"connection_state"`
	Executing       bool     `json:"executing"`
	RecentActivity  bool     `json:"recent_activity"`
	WakeState       string   `json:"wake_state,omitempty"`
	ExplicitCwd     bool     `json:"explicit_cwd,omitempty"`
	OnboardReminds  int      `json:"onboard_reminds,omitempty"`
	DoneAt          int64    `json:"done_at,omitempty"`
	DoneSummary     string   `json:"done_summary,omitempty"`
	Lifecycle       string   `json:"lifecycle,omitempty"`
	ActivityDetail  string   `json:"activity_detail,omitempty"`
	Archived        bool     `json:"archived,omitempty"`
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
	FromKind        string `json:"from_kind"`
	FromActor       string `json:"from_actor"`
	FromWorker      string `json:"from_worker,omitempty"`
	FromRole        string `json:"from_role,omitempty"`
	ToActor         string `json:"to_actor"`
	ToWorker        string `json:"to_worker,omitempty"`
	ToCwd           string `json:"to_cwd,omitempty"`
	Kind            string `json:"kind"`
	Body            string `json:"body"`
	CreatedAt       int64  `json:"created_at"`
	ExpiresAt       int64  `json:"expires_at"`
	State           string `json:"state"`
	InflightWorker  string `json:"inflight_worker,omitempty"`
	InflightSeq     uint64 `json:"inflight_seq,omitempty"`
	InflightAt      int64  `json:"inflight_at,omitempty"`
	DeliveredWorker string `json:"delivered_worker,omitempty"`
	DeliveredSeq    uint64 `json:"delivered_seq,omitempty"`
	DeliveredAt     int64  `json:"delivered_at,omitempty"`
	AcknowledgedAt  int64  `json:"acknowledged_at,omitempty"`
	AckRequired     bool   `json:"ack_required"`
	TransportSeen   bool   `json:"transport_seen,omitempty"`
	RepliedAt       int64  `json:"replied_at,omitempty"`
	BodyOmitted     bool   `json:"body_omitted,omitempty"`
}

const CollabMaxExplicitRecipients = 16

type CollabSendSpec struct {
	RequestID  string
	FromWorker string
	To         string
	ToWorkers  []string `json:"to_workers,omitempty"`
	ReplyTo    string
	Kind       string
	Body       string
	ThreadID   string
	TTLS       int
}

type CollabCheckinSpec struct {
	StatelessHTTP bool
	Worker        string
	Handle        string
	Role          string
	Summary       string
	Claims        []string
	Cwd           string
	ExplicitCwd   bool
	FallbackCwd   string
	Node          string
}

type CollabTouchInput struct {
	StatelessHTTP   bool
	SessionKey      string
	CallMeta        map[string]any
	ConvHandle      string
	ExplicitWorker  string
	TaskID          string
	Node            string
	Cwd             string
	ExplicitCwd     bool
	FallbackCwd     string
	Task            string
	ClearDoneOnWork bool
	Tool            string
	Command         string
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
	taskMu        sync.Mutex
	axSem         chan struct{}
	deliveryMu    sync.Mutex
	sendMu        sync.Mutex
	loaded        bool
	nextSlot      map[string]int
	workers       map[string]*CollabWorker
	byNative      map[string]string
	byHandle      map[string]string
	byConn        map[string]string
	byTask        map[string]string
	conns         map[string]*collabConnLease
	metaObs       map[string]*CollabClientMetaObservation
	radarSent     map[string]int64
	waiters       map[uint64]*collabWaiter
	inflight      map[string]int
	adapters      map[string]CollabResumeAdapter
	listenIntent  map[string]int64
	controlSent   map[string]int64
	axEdgeSent    map[string]int64
	lastHUD       map[string]string
	bgTracked     map[string]map[string]struct{}
	causalSeq     atomic.Uint64
	nextWaiterSeq uint64
	boardSeq      uint64
	boardWake     chan struct{}
}

type collabWaiter struct {
	actor     string
	workerID  string
	cwd       string
	listening bool
	notified  bool
	stop      chan struct{}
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
		r.inflight = map[string]int{}
		r.adapters = map[string]CollabResumeAdapter{}
		r.listenIntent = map[string]int64{}
		r.controlSent = map[string]int64{}
		r.axEdgeSent = map[string]int64{}
		r.lastHUD = map[string]string{}
		r.bgTracked = map[string]map[string]struct{}{}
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
 CREATE TABLE IF NOT EXISTS collab_task_bindings (
   task_id TEXT PRIMARY KEY, worker_id TEXT NOT NULL, created_at INTEGER NOT NULL
 );
 CREATE INDEX IF NOT EXISTS collab_task_worker ON collab_task_bindings(worker_id);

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
	ensureColumn(s.DB, "collab_messages", "ack_required INTEGER NOT NULL DEFAULT 0")
	ensureColumn(s.DB, "collab_messages", "acknowledged_at INTEGER NOT NULL DEFAULT 0")
	ensureColumn(s.DB, "collab_messages", "send_key TEXT NOT NULL DEFAULT ''")
	ensureColumn(s.DB, "collab_messages", "send_fingerprint TEXT NOT NULL DEFAULT ''")
	ensureColumn(s.DB, "collab_messages", "progress_epoch INTEGER NOT NULL DEFAULT 0")
	if _, err := s.DB.Exec(`CREATE TABLE IF NOT EXISTS collab_progress(worker_id TEXT NOT NULL,task_id TEXT NOT NULL,kind TEXT NOT NULL,value INTEGER NOT NULL,PRIMARY KEY(worker_id,task_id,kind));
 CREATE TABLE IF NOT EXISTS collab_progress_clock(id INTEGER PRIMARY KEY CHECK(id=1),epoch INTEGER NOT NULL);
 INSERT OR IGNORE INTO collab_progress_clock(id,epoch) VALUES(1,0);
 CREATE TABLE IF NOT EXISTS collab_progress_epochs(worker_id TEXT PRIMARY KEY,epoch INTEGER NOT NULL);
 CREATE TABLE IF NOT EXISTS collab_locators(worker_id TEXT PRIMARY KEY,host_kind TEXT NOT NULL,host_locator TEXT NOT NULL,verified INTEGER NOT NULL DEFAULT 0);
 CREATE UNIQUE INDEX IF NOT EXISTS collab_locator_verified ON collab_locators(host_kind,host_locator) WHERE verified=1;
 CREATE TABLE IF NOT EXISTS collab_wake_requests(message_id TEXT PRIMARY KEY,worker_id TEXT NOT NULL,requested_at INTEGER NOT NULL);
 CREATE INDEX IF NOT EXISTS collab_wake_worker ON collab_wake_requests(worker_id);`); err != nil {
		return err
	}
	if _, err := s.DB.Exec(`CREATE UNIQUE INDEX IF NOT EXISTS collab_send_key ON collab_messages(send_key) WHERE send_key<>''`); err != nil {
		return err
	}
	if _, err := s.DB.Exec(`CREATE TABLE IF NOT EXISTS collab_budgets(a TEXT NOT NULL,b TEXT NOT NULL,rounds INTEGER NOT NULL,messages_used INTEGER NOT NULL DEFAULT 0,wakes_used INTEGER NOT NULL DEFAULT 0,expires_at INTEGER NOT NULL,generation INTEGER NOT NULL,PRIMARY KEY(a,b));
	CREATE TABLE IF NOT EXISTS collab_wake_breaker(id INTEGER PRIMARY KEY CHECK(id=1),max_auto_turns INTEGER NOT NULL DEFAULT 20,used_auto_turns INTEGER NOT NULL DEFAULT 0,tripped INTEGER NOT NULL DEFAULT 0,updated_at INTEGER NOT NULL DEFAULT 0);
	INSERT OR IGNORE INTO collab_wake_breaker(id,max_auto_turns,used_auto_turns,tripped,updated_at) VALUES(1,20,0,0,0);`); err != nil {
		return err
	}
	ensureColumn(s.DB, "collab_wake_requests", "lifecycle TEXT NOT NULL DEFAULT 'manual_notified'")
	ensureColumn(s.DB, "collab_budgets", "ttl_s INTEGER NOT NULL DEFAULT 28800")
	ensureColumn(s.DB, "collab_wake_requests", "updated_at INTEGER NOT NULL DEFAULT 0")
	ensureColumn(s.DB, "collab_wake_requests", "attempt_id TEXT NOT NULL DEFAULT ''")
	ensureColumn(s.DB, "collab_workers", "explicit_cwd INTEGER NOT NULL DEFAULT 0")
	ensureColumn(s.DB, "collab_workers", "onboard_reminds INTEGER NOT NULL DEFAULT 0")
	ensureColumn(s.DB, "collab_workers", "done_at INTEGER NOT NULL DEFAULT 0")
	ensureColumn(s.DB, "collab_workers", "done_summary TEXT NOT NULL DEFAULT ''")
	ensureColumn(s.DB, "collab_messages", "delivered_seq INTEGER NOT NULL DEFAULT 0")
	ensureColumn(s.DB, "collab_messages", "transport_seen INTEGER NOT NULL DEFAULT 0")
	if err := s.ensureAXObservationTable(); err != nil {
		return err
	}
	if err := s.ensureCollabContinuityTable(); err != nil {
		return err
	}
	if err := s.ensureMemoTable(); err != nil {
		return err
	}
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
		cw.owner_alias, cw.claims_json, cw.node, cw.cwd, cw.explicit_cwd, cw.onboard_reminds, cw.done_at, cw.done_summary,
		cw.last_tool, cw.last_command,
		cw.call_seq, cw.created_at, cw.last_seen_at, cw.dismissed_at
		FROM collab_workers cw
		LEFT JOIN client_metadata m ON m.name = cw.actor`)
	if err != nil {
		return err
	}
	var loaded []CollabWorker
	for rows.Next() {
		var w CollabWorker
		var hc, expCwd int
		var claimsRaw string
		if sErr := rows.Scan(&w.ID, &w.Actor, &w.ActorLabel, &w.Slot, &w.IdentityKind,
			&w.NativeConvID, &w.ConvHandle, &w.BoundConnID, &hc, &w.Role, &w.Summary,
			&w.OwnerAlias, &claimsRaw, &w.Node, &w.Cwd, &expCwd, &w.OnboardReminds, &w.DoneAt, &w.DoneSummary,
			&w.LastTool, &w.LastCommand,
			&w.CallSeq, &w.CreatedAt, &w.LastSeenAt, &w.DismissedAt); sErr != nil {
			continue
		}
		w.HandleConfirmed = hc != 0
		w.ExplicitCwd = expCwd != 0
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

	var maxDeliveredSeq uint64
	_ = s.DB.QueryRow(`SELECT COALESCE(MAX(delivered_seq), 0) FROM collab_messages`).Scan(&maxDeliveredSeq)

	s.Collab.mu.Lock()
	defer s.Collab.mu.Unlock()
	s.Collab.initLocked()
	if s.Collab.loaded {
		return nil
	}
	s.Collab.loaded = true
	if s.Collab.causalSeq.Load() < maxDeliveredSeq {
		s.Collab.causalSeq.Store(maxDeliveredSeq)
	}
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
	expCwd := 0
	if w.ExplicitCwd {
		expCwd = 1
	}
	_, _ = s.DB.Exec(`INSERT INTO collab_workers(
		id, actor, slot, identity_kind, native_conv_id, conv_handle, bound_conn_id,
		handle_confirmed, role, summary, owner_alias, claims_json, node, cwd,
		explicit_cwd, onboard_reminds, done_at, done_summary,
		last_tool, last_command, call_seq, created_at, last_seen_at, dismissed_at
	) VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)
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
		explicit_cwd=excluded.explicit_cwd,
		onboard_reminds=excluded.onboard_reminds,
		done_at=excluded.done_at,
		done_summary=excluded.done_summary,
		last_tool=excluded.last_tool,
		last_command=excluded.last_command,
		call_seq=excluded.call_seq,
		last_seen_at=excluded.last_seen_at,
		dismissed_at=excluded.dismissed_at WHERE excluded.call_seq>=collab_workers.call_seq`,
		w.ID, w.Actor, w.Slot, w.IdentityKind, w.NativeConvID, w.ConvHandle, w.BoundConnID,
		hc, w.Role, w.Summary, w.OwnerAlias, string(claimsRaw), w.Node, w.Cwd,
		expCwd, w.OnboardReminds, w.DoneAt, w.DoneSummary,
		w.LastTool, w.LastCommand, w.CallSeq, w.CreatedAt, w.LastSeenAt, w.DismissedAt,
	)
}

func (r *CollabRuntime) hasActiveWorkerOnConnLocked(actor, connID string) bool {
	for _, w := range r.workers {
		if w.Actor == actor && w.BoundConnID == connID && w.DismissedAt == 0 {
			return true
		}
	}
	return false
}

func (s *Store) CollabConnHeartbeat(actor, connID string) {
	actor = strings.TrimSpace(actor)
	connID = sanitizeSessionKey(connID)
	if actor == "" || connID == "" {
		return
	}
	now := time.Now().UnixMilli()
	s.Collab.mu.Lock()
	s.Collab.initLocked()
	if NamedLocalTransport(connID) && !s.Collab.hasActiveWorkerOnConnLocked(actor, connID) {
		s.Collab.mu.Unlock()
		return
	}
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
	if NamedLocalTransport(connID) && !s.Collab.hasActiveWorkerOnConnLocked(actor, connID) {
		changed := lease != nil
		delete(s.Collab.conns, key)
		if _, ok := s.Collab.byConn[key]; ok {
			delete(s.Collab.byConn, key)
			changed = true
		}
		if changed {
			s.Collab.bumpBoardLocked()
		}
		s.Collab.mu.Unlock()
		return
	}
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
	if connID == "" {
		return now-lastSeenAt < CollabOfflineWindow.Milliseconds()
	}
	lease := r.conns[actor+"\x00"+connID]
	if lease == nil {
		return now-lastSeenAt < CollabOfflineWindow.Milliseconds()
	}
	if lease.closedAt > 0 {
		return false
	}
	if lease.heartbeats {
		return now-lease.lastSeenAt <= CollabConnLeaseTTL.Milliseconds()
	}
	return now-lastSeenAt < CollabOfflineWindow.Milliseconds()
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
	cleaned := filepath.Clean(cwd)
	if resolved, err := filepath.EvalSymlinks(cleaned); err == nil && resolved != "" {
		return filepath.Clean(resolved)
	}
	return cleaned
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
	if w.DoneAt > 0 && strings.TrimSpace(w.DoneSummary) != "" {
		return w.ID + " · " + truncateCollabLine(w.DoneSummary, 32)
	}
	if w.Cwd != "" && (w.ExplicitCwd || strings.TrimSpace(w.LastCommand) != "") {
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

func (s *Store) TouchWorker(p Principal, in CollabTouchInput) CollabWorker {
	actor := strings.TrimSpace(p.Name)
	if actor == "" || (p.Admin && !p.Delegated) {
		return CollabWorker{}
	}
	now := time.Now().UnixMilli()
	connID := sanitizeSessionKey(in.SessionKey)
	if in.StatelessHTTP {
		connID = ""
	}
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
	var durableWorkerID string
	if taskID != "" {
		_ = s.DB.QueryRow(`SELECT b.worker_id FROM collab_task_bindings b JOIN collab_workers w ON w.id=b.worker_id WHERE b.task_id=? AND w.actor=? AND w.dismissed_at=0`, taskID, actor).Scan(&durableWorkerID)
	}
	s.Collab.mu.Lock()
	s.Collab.initLocked()
	if len(allMetaKeys) > 0 {
		s.Collab.recordMetaLocked(actor, allMetaKeys, nativeKey, now)
	}

	var w *CollabWorker

	if nativeID != "" {
		natKey := actor + "\x00" + nativeID
		if wid, ok := s.Collab.byNative[natKey]; ok {
			w = s.Collab.workers[wid]
		}
		if w == nil && convHandle != "" {
			if wid, ok := s.Collab.byHandle[convHandle]; ok {
				if cand := s.Collab.workers[wid]; cand != nil && cand.Actor == actor && cand.NativeConvID == "" && (!(in.StatelessHTTP || NamedLocalTransport(connID)) || cand.DismissedAt == 0) {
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

	if w == nil && convHandle != "" {
		if wid, ok := s.Collab.byHandle[convHandle]; ok {
			if cand := s.Collab.workers[wid]; cand != nil && cand.Actor == actor && (!(in.StatelessHTTP || NamedLocalTransport(connID)) || cand.DismissedAt == 0) {
				w = cand
				w.HandleConfirmed = true
				if w.IdentityKind == "connection" {
					w.IdentityKind = "handle"
				}
				w.DismissedAt = 0
			}
		}
	}

	if w == nil && taskID != "" {
		wid := durableWorkerID
		if wid == "" {
			wid = s.Collab.byTask[taskID]
		}
		if cand := s.Collab.workers[wid]; cand != nil && cand.Actor == actor && cand.DismissedAt == 0 {
			w = cand
		}
	}

	transportOnly := in.StatelessHTTP || NamedLocalTransport(connID)
	if transportOnly && w == nil {
		if in.Tool != "collab/checkin" || strings.TrimSpace(in.ConvHandle) != "" || explicit != "" {
			s.Collab.mu.Unlock()
			return CollabWorker{}
		}
		w = s.Collab.allocWorkerLocked(actor, lbl, node, "handle", "", connID, now)
		w.HandleConfirmed = true
	}

	sharedMux := strings.HasPrefix(connID, "mux_")

	if w == nil && explicit != "" && strings.HasPrefix(explicit, actor+"#") && connID != "" {
		if cand := s.Collab.workers[explicit]; cand != nil && cand.Actor == actor && cand.DismissedAt == 0 && cand.BoundConnID == connID && !cand.HandleConfirmed {
			w = cand
		}
	}

	if w == nil && connID != "" {
		connMapKey := actor + "\x00" + connID
		if wid, ok := s.Collab.byConn[connMapKey]; ok {
			if cand := s.Collab.workers[wid]; cand != nil && cand.Actor == actor && cand.DismissedAt == 0 && cand.NativeConvID == "" && !cand.HandleConfirmed {
				w = cand
			}
		}
		if w == nil {
			w = s.Collab.allocWorkerLocked(actor, lbl, node, "connection", "", connID, now)
			s.Collab.byConn[connMapKey] = w.ID
		}
	}

	if w == nil {
		if w == nil {
			defaultID := actor + "#1"
			if existing, ok := s.Collab.workers[defaultID]; ok && existing.DismissedAt == 0 && existing.BoundConnID == "" && existing.NativeConvID == "" && !existing.HandleConfirmed {
				w = existing
			} else {
				w = s.Collab.allocWorkerLocked(actor, lbl, node, "connection", "", "", now)
			}
		}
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

	w.ActorLabel = lbl
	w.CallSeq++
	w.LastSeenAt = now
	retirePrevID := ""
	if connID != "" {
		w.BoundConnID = connID
		if !sharedMux && !transportOnly {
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
	if cwd != "" && in.ExplicitCwd {
		w.Cwd = cwd
		w.ExplicitCwd = true
	} else if cwd != "" && w.Cwd == "" {
		w.Cwd = cwd
	} else if w.Cwd == "" && in.FallbackCwd != "" {
		w.Cwd = normCollabCwd(in.FallbackCwd)
	}
	if task := strings.TrimSpace(in.Task); task != "" {
		w.Summary = truncateCollabLine(task, 80)
		if strings.TrimSpace(w.Role) == "" {
			w.Role = truncateCollabLine(task, 32)
		}
		w.DoneAt = 0
		w.DoneSummary = ""
		w.OnboardReminds = 0
	} else if in.ClearDoneOnWork && w.DoneAt > 0 {
		w.DoneAt = 0
		w.DoneSummary = ""
	}
	if in.Tool != "" {
		w.LastTool = in.Tool
	}
	if cmd := truncateCollabLine(in.Command, 96); cmd != "" {
		w.LastCommand = cmd
	}
	if w.State != "running" && w.State != "listening" {
		w.State = "active"
	}
	w.DisplayTitle = formatWorkerTitle(*w)
	w.Lifecycle, w.ActivityDetail = s.Collab.computeWorkerLifecycleLocked(w, false, s.Collab.inflight[w.ID], now)
	snap := *w
	s.Collab.bumpBoardLocked()
	s.Collab.mu.Unlock()

	if retirePrevID != "" && s.DB != nil {
		var qCnt int
		_ = s.DB.QueryRow(`SELECT COUNT(1) FROM collab_messages WHERE to_worker=? AND (state IN ('queued','inflight') OR (state='delivered' AND ack_required=1)) AND expires_at>?`, retirePrevID, now).Scan(&qCnt)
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
	s.bindTaskWorker(taskID, workerID, running, cwd, true)
}

// RefreshTaskWorker updates a known binding without adopting historical work.
func (s *Store) RefreshTaskWorker(taskID, workerID string, running bool, cwd string) {
	s.bindTaskWorker(taskID, workerID, running, cwd, false)
}

func (s *Store) bindTaskWorker(taskID, workerID string, running bool, cwd string, create bool) {
	taskID = strings.TrimSpace(taskID)
	if s == nil || s.DB == nil || workerID == "" || taskID == "" {
		return
	}
	s.Collab.taskMu.Lock()
	defer s.Collab.taskMu.Unlock()
	if create {
		if _, err := s.DB.Exec(`INSERT OR IGNORE INTO collab_task_bindings(task_id,worker_id,created_at) VALUES(?,?,?)`, taskID, workerID, time.Now().UnixMilli()); err != nil {
			return
		}
	}
	var bound string
	if err := s.DB.QueryRow(`SELECT worker_id FROM collab_task_bindings WHERE task_id=?`, taskID).Scan(&bound); err != nil || bound != workerID {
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
			w.ExplicitCwd = true
		}
		if running {
			w.State = "running"
			w.ActiveJob = taskID
			w.DoneAt = 0
			w.DoneSummary = ""
			tracked := s.Collab.bgTracked[workerID]
			if tracked == nil {
				tracked = map[string]struct{}{}
				s.Collab.bgTracked[workerID] = tracked
			}
			if len(tracked) >= 64 {
				for old := range tracked {
					delete(tracked, old)
					break
				}
			}
			tracked[taskID] = struct{}{}
		} else {
			if tracked := s.Collab.bgTracked[workerID]; tracked != nil {
				delete(tracked, taskID)
				if len(tracked) == 0 {
					delete(s.Collab.bgTracked, workerID)
				}
			}
			if w.ActiveJob == taskID {
				w.ActiveJob = ""
				w.State = "active"
			}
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

func (s *Store) ClearTrackedBgJob(workerID, taskID string) {
	workerID = strings.TrimSpace(workerID)
	taskID = strings.TrimSpace(taskID)
	if s == nil || workerID == "" || taskID == "" {
		return
	}
	s.Collab.mu.Lock()
	defer s.Collab.mu.Unlock()
	if tracked := s.Collab.bgTracked[workerID]; tracked != nil {
		delete(tracked, taskID)
		if len(tracked) == 0 {
			delete(s.Collab.bgTracked, workerID)
		}
	}
}

func (s *Store) CheckinWorker(p Principal, sessionKey string, callMeta map[string]any, spec CollabCheckinSpec) (CollabWorker, error) {
	if p.Delegated {
		return CollabWorker{}, WithEffect(ErrDenied, EffectNone)
	}
	w := s.TouchWorker(p, CollabTouchInput{
		StatelessHTTP:  spec.StatelessHTTP,
		SessionKey:     sessionKey,
		CallMeta:       callMeta,
		ConvHandle:     spec.Handle,
		ExplicitWorker: spec.Worker,
		Node:           spec.Node,
		Cwd:            spec.Cwd,
		ExplicitCwd:    spec.ExplicitCwd,
		FallbackCwd:    spec.FallbackCwd,
		Tool:           "collab/checkin",
	})
	if w.ID == "" {
		return CollabWorker{}, WithEffect(errors.New("无法建立会话身份；已有会话请携带原 handle，新会话请用 checkin 且不传旧工牌"), EffectNone)
	}
	var toSave *CollabWorker
	s.Collab.mu.Lock()
	if live := s.Collab.workers[w.ID]; live != nil {
		live.DoneAt = 0
		live.DoneSummary = ""
		if r := truncateCollabLine(spec.Role, 32); r != "" {
			live.Role = r
			live.OnboardReminds = 0
		}
		if sum := truncateCollabLine(spec.Summary, 80); sum != "" {
			live.Summary = sum
			if strings.TrimSpace(live.Role) == "" {
				live.Role = truncateCollabLine(spec.Summary, 32)
			}
			live.OnboardReminds = 0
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
		live.Lifecycle, live.ActivityDetail = s.Collab.computeWorkerLifecycleLocked(live, false, s.Collab.inflight[live.ID], time.Now().UnixMilli())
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
	if w.OwnerAlias != "" {
		w.OnboardReminds = 0
	}
	w.DisplayTitle = formatWorkerTitle(*w)
	cp := *w
	s.Collab.bumpBoardLocked()
	s.Collab.mu.Unlock()
	s.saveCollabWorker(cp)
	return cp, nil
}

func (s *Store) DismissWorker(workerID string) error {
	s.Collab.sendMu.Lock()
	defer s.Collab.sendMu.Unlock()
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
	_, _ = s.DB.Exec(`UPDATE collab_messages SET state='expired' WHERE to_worker=? AND (state IN ('queued','inflight') OR (state='delivered' AND ack_required=1))`, workerID)
	_ = s.Audit("owner", "collab.worker.dismiss", workerID)
	return nil
}

func (s *Store) PruneCollabWorkers(includeIdle bool) (int, error) {
	s.Collab.sendMu.Lock()
	defer s.Collab.sendMu.Unlock()
	now := time.Now().UnixMilli()
	var victims []CollabWorker
	pending := map[string]bool{}
	rows, err := s.DB.Query(`SELECT DISTINCT to_worker FROM collab_messages WHERE to_worker<>'' AND expires_at>? AND (state IN ('queued','inflight') OR (state='delivered' AND ack_required=1)) UNION SELECT worker_id FROM collab_locators WHERE verified=1 UNION SELECT a FROM collab_budgets WHERE rounds>0 UNION SELECT b FROM collab_budgets WHERE rounds>0`, now)
	if err != nil {
		return 0, err
	}
	for rows.Next() {
		var id string
		if rows.Scan(&id) == nil {
			pending[id] = true
		}
	}
	rows.Close()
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
		if !pending[w.ID] && s.Collab.inflight[w.ID] == 0 && (st == "offline" || (includeIdle && st == "idle")) {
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
		_, _ = s.DB.Exec(`UPDATE collab_messages SET state='expired' WHERE to_worker=? AND (state IN ('queued','inflight') OR (state='delivered' AND ack_required=1))`, v.ID)
	}
	return len(victims), nil
}

func (s *Store) ResetCollabState() error {
	s.Collab.sendMu.Lock()
	defer s.Collab.sendMu.Unlock()
	s.Collab.mu.Lock()
	s.Collab.nextSlot = map[string]int{}
	s.Collab.workers = map[string]*CollabWorker{}
	s.Collab.byNative = map[string]string{}
	s.Collab.byHandle = map[string]string{}
	s.Collab.byConn = map[string]string{}
	s.Collab.byTask = map[string]string{}
	s.Collab.radarSent = map[string]int64{}
	s.Collab.listenIntent = map[string]int64{}
	s.Collab.controlSent = map[string]int64{}
	s.Collab.axEdgeSent = map[string]int64{}
	s.Collab.lastHUD = map[string]string{}
	s.Collab.bgTracked = map[string]map[string]struct{}{}
	s.Collab.bumpBoardLocked()
	s.Collab.mu.Unlock()

	if _, err := s.DB.Exec(`DELETE FROM collab_budgets; DELETE FROM collab_wake_requests; DELETE FROM collab_locators; DELETE FROM collab_progress; DELETE FROM collab_progress_epochs; DELETE FROM collab_task_bindings; DELETE FROM collab_workers; DELETE FROM collab_messages; UPDATE collab_wake_breaker SET used_auto_turns=0, tripped=0, updated_at=0 WHERE id=1;`); err != nil {
		return err
	}
	_ = s.Audit("owner", "collab.reset", "all")
	return nil
}

func (s *Store) SweepCollab(now int64) {
	s.maintainCollabMessages(now)
	s.SweepAXObservations(now)
	_, _ = s.DB.Exec("DELETE FROM collab_progress WHERE NOT EXISTS (SELECT 1 FROM jobs WHERE jobs.id=collab_progress.task_id)")
	_, _ = s.DB.Exec("DELETE FROM collab_wake_requests WHERE NOT EXISTS (SELECT 1 FROM collab_messages WHERE collab_messages.id=collab_wake_requests.message_id)")
	_, _ = s.DB.Exec(`DELETE FROM collab_task_bindings WHERE created_at<? AND NOT EXISTS (SELECT 1 FROM jobs WHERE jobs.id=collab_task_bindings.task_id)`, now-(24*time.Hour).Milliseconds())
	s.Collab.mu.Lock()
	s.Collab.initLocked()
	for k, expiry := range s.Collab.listenIntent {
		if expiry <= now {
			delete(s.Collab.listenIntent, k)
		}
	}
	for k, sent := range s.Collab.controlSent {
		if now-sent > (2 * time.Minute).Milliseconds() {
			delete(s.Collab.controlSent, k)
		}
	}
	for k, lease := range s.Collab.conns {
		last := max(lease.lastSeenAt, lease.closedAt)
		if now-last > 2*time.Hour.Milliseconds() {
			delete(s.Collab.conns, k)
		}
	}
	s.Collab.mu.Unlock()
}

func (s *Store) RegisterCollabWaiter(actor, workerID, cwd string, listening bool) (<-chan struct{}, func(), <-chan struct{}) {
	ch := make(chan struct{})
	stop := make(chan struct{})
	if actor == "" {
		return ch, func() {}, stop
	}
	normCwd := normCollabCwd(cwd)
	s.Collab.deliveryMu.Lock()
	defer s.Collab.deliveryMu.Unlock()
	s.Collab.mu.Lock()
	s.Collab.initLocked()
	s.Collab.nextWaiterSeq++
	seq := s.Collab.nextWaiterSeq
	s.Collab.waiters[seq] = &collabWaiter{
		actor:     actor,
		workerID:  workerID,
		cwd:       normCwd,
		listening: listening,
		stop:      stop,
		ch:        ch,
	}
	if listening && workerID != "" {
		s.Collab.bumpBoardLocked()
	}
	s.Collab.mu.Unlock()

	var once sync.Once
	cleanup := func() {
		once.Do(func() {
			s.Collab.deliveryMu.Lock()
			s.Collab.mu.Lock()
			delete(s.Collab.waiters, seq)
			if listening && workerID != "" {
				s.Collab.bumpBoardLocked()
			}
			s.Collab.mu.Unlock()
			s.Collab.deliveryMu.Unlock()
			if listening && workerID != "" && !s.HasDedicatedCollabWaiter(workerID) {
				var pending int
				_ = s.DB.QueryRow(`SELECT COUNT(*) FROM collab_messages WHERE state='queued' AND expires_at>? AND (to_worker=? OR (to_worker='' AND to_actor=?))`, time.Now().UnixMilli(), workerID, actor).Scan(&pending)
				if pending > 0 {
					s.notifyCollabTarget(actor, workerID, "", "")
				}
			}
		})
	}
	return ch, cleanup, stop
}

func (s *Store) notifyCollabTarget(toActor, toWorker, toCwd, excludeWorker string) int {
	normCwd := normCollabCwd(toCwd)
	s.Collab.deliveryMu.Lock()
	defer s.Collab.deliveryMu.Unlock()
	s.Collab.mu.Lock()
	defer s.Collab.mu.Unlock()
	s.Collab.initLocked()
	matched := func(w *collabWaiter) bool {
		if excludeWorker != "" && w.workerID == excludeWorker {
			return false
		}
		switch {
		case toWorker != "":
			return w.workerID == toWorker
		case toActor == "*":
			return normCwd == "" || (w.cwd != "" && w.cwd == normCwd)
		default:
			return toActor != "" && toActor != "owner" && w.actor == toActor
		}
	}
	preferred := map[string]bool{}
	for _, w := range s.Collab.waiters {
		if w.listening && matched(w) {
			preferred[w.workerID] = true
		}
	}
	woke := 0
	for _, w := range s.Collab.waiters {
		if !matched(w) || (!w.listening && preferred[w.workerID]) {
			continue
		}
		if !w.notified {
			close(w.ch)
			w.notified = true
		}
		woke++
	}
	s.Collab.bumpBoardLocked()
	return woke
}

func (s *Store) SetCollabListenIntent(id string, want bool) {
	if id == "" {
		return
	}
	s.Collab.deliveryMu.Lock()
	defer s.Collab.deliveryMu.Unlock()
	s.Collab.mu.Lock()
	defer s.Collab.mu.Unlock()
	s.Collab.initLocked()
	if want {
		s.Collab.listenIntent[id] = time.Now().Add(2 * time.Minute).UnixMilli()
		return
	}
	delete(s.Collab.listenIntent, id)
	for k, wt := range s.Collab.waiters {
		if wt.workerID == id && wt.listening {
			close(wt.stop)
			delete(s.Collab.waiters, k)
		}
	}
	s.Collab.bumpBoardLocked()
}

func (s *Store) CollabControlHint(w CollabWorker, allowPeer bool) string {
	if w.ID == "" {
		return ""
	}
	s.Collab.mu.Lock()
	defer s.Collab.mu.Unlock()
	s.Collab.initLocked()
	now := time.Now().UnixMilli()
	var hints []string
	for _, wt := range s.Collab.waiters {
		if wt.workerID == w.ID && wt.listening {
			delete(s.Collab.controlSent, w.ID+"/wait")
			return ""
		}
	}
	if w.IdentityKind == "connection" && !w.HandleConfirmed && w.ConvHandle != "" {
		key := w.ID + "/identity"
		if now-s.Collab.controlSent[key] >= 60000 {
			s.Collab.controlSent[key] = now
			hints = append(hints, "identity=connection_only action=echo_current_handle_on_next_call")
		}
	}
	if allowPeer && s.Collab.listenIntent[w.ID] > now {
		key := w.ID + "/wait"
		if now-s.Collab.controlSent[key] >= 60000 {
			s.Collab.controlSent[key] = now
			hints = append(hints, "listener=offline action=resume_wait_while_working_if_host_supports_parallel_results")
		}
	}
	if len(hints) == 0 {
		return ""
	}
	return "[magterm.control] " + strings.Join(hints, "; ")
}

func (s *Store) HasOrdinaryCollabWaiter(workerID string) bool {
	s.Collab.mu.Lock()
	defer s.Collab.mu.Unlock()
	for _, w := range s.Collab.waiters {
		if w.workerID == workerID && !w.listening && !w.notified {
			return true
		}
	}
	return false
}

func (s *Store) HasDedicatedCollabWaiter(workerID string) bool {
	s.Collab.mu.Lock()
	defer s.Collab.mu.Unlock()
	for _, w := range s.Collab.waiters {
		if w.workerID == workerID && w.listening {
			return true
		}
	}
	return false
}

func (s *Store) HasPendingCollabMail(p Principal, worker CollabWorker) bool {
	if worker.Actor == "" || (p.Admin && !p.Delegated) || s.HasDedicatedCollabWaiter(worker.ID) {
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
			OR (to_actor = '*' AND from_worker <> ? AND (delivered_worker='' OR delivered_worker=?) AND (to_cwd = '' OR (? <> '' AND to_cwd = ?)))
		)`
	allowInt := 0
	if peerAllowed {
		allowInt = 1
	}
	_ = s.DB.QueryRow(q, now, allowInt, worker.ID, worker.Actor, worker.ID, worker.ID, normCwd, normCwd).Scan(&cnt)
	return cnt > 0
}

func (s *Store) FinalizeCollabClaims(claims []CollabMessage, workerID string, aborted bool) {
	changed := false
	for _, m := range claims {
		var res sql.Result
		var err error
		if aborted {
			res, err = s.DB.Exec(`UPDATE collab_messages SET state='queued', inflight_worker='', inflight_seq=0, inflight_at=0 WHERE id=? AND state='inflight' AND inflight_worker=? AND inflight_seq=?`, m.ID, workerID, m.InflightSeq)
		} else {
			dseq := s.NextCollabCausalSeq()
			res, err = s.DB.Exec(`UPDATE collab_messages SET state='delivered', delivered_at=?, delivered_worker=?, delivered_seq=?, ack_required=1, transport_seen=0,
     to_worker=CASE WHEN to_worker='' AND to_actor<>'*' THEN ? ELSE to_worker END
     WHERE id=? AND state='inflight' AND inflight_worker=? AND inflight_seq=?`, time.Now().UnixMilli(), workerID, dseq, workerID, m.ID, workerID, m.InflightSeq)
		}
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

func (s *Store) AcknowledgeCollabMessages(worker CollabWorker, ids []string) ([]string, error) {
	if worker.ID == "" || len(ids) == 0 || len(ids) > 64 {
		return nil, errors.New("ack requires 1..64 message_ids and a resolved recipient")
	}
	tx, err := s.DB.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	now := time.Now().UnixMilli()
	acked := []string{}
	seen := map[string]bool{}
	for _, id := range ids {
		if seen[id] {
			continue
		}
		seen[id] = true
		var state, recipient string
		var expiry int64
		if err := tx.QueryRow(`SELECT state, delivered_worker, expires_at FROM collab_messages WHERE id=?`, id).Scan(&state, &recipient, &expiry); err != nil || recipient != worker.ID {
			return nil, WithEffect(fmt.Errorf("消息 %q 尚未投递给当前会话，不能确认", id), EffectNone)
		}
		if state == "acknowledged" || state == "replied" {
			acked = append(acked, id)
			continue
		}
		if expiry <= now || state == "expired" {
			return nil, WithEffect(fmt.Errorf("消息 %q 已过期", id), EffectNone)
		}
		if _, err := tx.Exec(`UPDATE collab_messages SET state='acknowledged', acknowledged_at=?, ack_required=0 WHERE id=? AND delivered_worker=? AND state IN ('delivered','queued','inflight')`, now, id, worker.ID); err != nil {
			return nil, err
		}
		acked = append(acked, id)
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	s.Collab.mu.Lock()
	s.Collab.bumpBoardLocked()
	s.Collab.mu.Unlock()
	s.maintainCollabWakeLifecycle(time.Now().UnixMilli())
	return acked, nil
}

func (s *Store) maintainCollabMessages(now int64) {
	defer s.maintainCollabWakeLifecycle(now)
	_, _ = s.DB.Exec(`UPDATE collab_messages SET state='expired' WHERE to_actor<>'owner' AND (state IN ('queued','inflight') OR (state='delivered' AND ack_required=1)) AND expires_at<=?`, now)
	_, _ = s.DB.Exec(`UPDATE collab_messages
		SET state='queued', inflight_worker='', inflight_seq=0, inflight_at=0
		WHERE to_actor<>'owner' AND state='inflight' AND inflight_at > 0 AND inflight_at <= ?`,
		now-CollabInflightTimeout.Milliseconds())
	_, _ = s.DB.Exec(`UPDATE collab_messages SET state='queued', inflight_worker='', inflight_seq=0, inflight_at=0
 WHERE to_actor<>'owner' AND state='delivered' AND ack_required=1 AND transport_seen=0 AND delivered_at<=? AND expires_at>?`, now-CollabInflightTimeout.Milliseconds(), now)
}

func (s *Store) RequeueExpiredInflightAt(nowMs int64) {
	s.maintainCollabMessages(nowMs)
}

func (s *Store) SendCollabMessage(sender Principal, fromSource string, spec CollabSendSpec) (CollabMessage, string, error) {
	res, err := s.SendCollabMessages(sender, fromSource, spec)
	if err != nil {
		return CollabMessage{}, "", err
	}
	if res.State == "reused" {
		return res.Message, "reused", nil
	}
	return res.Message, res.Delivery, nil
}

func (s *Store) sendSingleOrBroadcastCollabLocked(sender Principal, fromSource string, spec CollabSendSpec) (CollabMessage, string, error) {
	requestID, err := normalizeRequestID(spec.RequestID)
	if err != nil {
		return CollabMessage{}, "", WithEffect(err, EffectNone)
	}
	sendKey, fingerprint := "", ""
	if requestID != "" {
		canon := spec
		canon.ToWorkers = nil
		sendKey = InvocationFingerprint([]string{sender.Name, fromSource, spec.FromWorker, requestID})
		fingerprint = InvocationFingerprint(canon)
		var msg CollabMessage
		var oldFingerprint string
		err := s.DB.QueryRow(`SELECT id,thread_id,reply_to_id,hop,from_kind,from_actor,from_worker,from_role,to_actor,to_worker,to_cwd,kind,body,created_at,expires_at,state,delivered_at,send_fingerprint FROM collab_messages WHERE send_key=?`, sendKey).Scan(&msg.ID, &msg.ThreadID, &msg.ReplyToID, &msg.Hop, &msg.FromKind, &msg.FromActor, &msg.FromWorker, &msg.FromRole, &msg.ToActor, &msg.ToWorker, &msg.ToCwd, &msg.Kind, &msg.Body, &msg.CreatedAt, &msg.ExpiresAt, &msg.State, &msg.DeliveredAt, &oldFingerprint)
		if err == nil {
			if oldFingerprint != fingerprint {
				return CollabMessage{}, "", WithEffect(ErrRequestConflict, EffectNone)
			}
			return msg, "reused", nil
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return CollabMessage{}, "", err
		}
	}
	body := spec.Body
	if strings.TrimSpace(body) == "" {
		return CollabMessage{}, "", WithEffect(errors.New("口信内容不能为空"), EffectNone)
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
				(om.ToWorker == "" && om.DeliveredWorker == "" && om.ToActor == sender.Name)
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
		} else if target == om.FromActor && om.FromWorker != "" {
			target = resolvedTo
		} else if target != resolvedTo {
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
			if fromWorker != "" && toWorker != "" {
				pair = []string{fromWorker, toWorker}
			}
			sort.Strings(pair)
			threadID = "th_" + pair[0] + "_" + pair[1]
		}
	}

	computeHopForTarget := func(targetActor, targetWorker string) (int, int64, error) {
		if isOwner || targetActor == "owner" {
			return 0, 0, nil
		}
		var pEpoch int64
		if err := s.DB.QueryRow("SELECT COALESCE(MAX(epoch),0) FROM collab_progress_epochs WHERE worker_id IN (?,?)", fromWorker, targetWorker).Scan(&pEpoch); err != nil {
			return 0, 0, err
		}
		h := 1
		var prevHop int
		var lastRowID, prevEpoch int64
		var prevFromKind string
		err := s.DB.QueryRow(`SELECT rowid,from_kind,hop,progress_epoch FROM collab_messages WHERE created_at>=? AND ((from_worker=? AND to_worker=? AND from_actor=? AND to_actor=?) OR (from_worker=? AND to_worker=? AND from_actor=? AND to_actor=?)) ORDER BY rowid DESC LIMIT 1`,
			now-10*60*1000, fromWorker, targetWorker, fromActor, targetActor, targetWorker, fromWorker, targetActor, fromActor).Scan(&lastRowID, &prevFromKind, &prevHop, &prevEpoch)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return 0, 0, err
		}
		var ownerRow int64
		if err := s.DB.QueryRow(`SELECT COALESCE(MAX(rowid),0) FROM collab_messages WHERE from_kind='owner' AND ((to_worker<>'' AND to_worker IN (?,?)) OR (to_worker='' AND to_actor IN (?,?,'*')))`,
			fromWorker, targetWorker, fromActor, targetActor).Scan(&ownerRow); err != nil {
			return 0, 0, err
		}
		if prevFromKind == "peer" && lastRowID > ownerRow && pEpoch <= prevEpoch {
			h = prevHop + 1
		}
		if h > CollabMaxPeerHops {
			a, b := collabPair(fromWorker, targetWorker)
			var granted int
			if err := s.DB.QueryRow("SELECT COUNT(*) FROM collab_budgets WHERE a=? AND b=? AND rounds>0 AND expires_at>? AND messages_used<rounds*2", a, b, now).Scan(&granted); err != nil {
				return 0, 0, err
			}
			if granted == 0 {
				return 0, 0, WithEffect(fmt.Errorf("连续 %d 条消息无新执行进展，已达空转上限；请推进真实任务或由主人继续", CollabMaxPeerHops), EffectNone)
			}
		}
		return h, pEpoch, nil
	}

	var bcastTargets []CollabWorker
	if toActor == "*" {
		s.Collab.mu.Lock()
		s.Collab.initLocked()
		activeWaiters := map[string]bool{}
		for _, wt := range s.Collab.waiters {
			if wt.workerID != "" && wt.listening {
				activeWaiters[wt.workerID] = true
			}
		}
		for _, w := range s.Collab.workers {
			if w == nil || w.DismissedAt > 0 || w.DoneAt > 0 {
				continue
			}
			if fromWorker != "" && w.ID == fromWorker {
				continue
			}
			if !isOwner && fromWorker == "" && w.Actor == sender.Name {
				continue
			}
			if toCwd != "" && normCollabCwd(w.Cwd) != toCwd {
				continue
			}
			lc, _ := s.Collab.computeWorkerLifecycleLocked(w, activeWaiters[w.ID], s.Collab.inflight[w.ID], now)
			if lc == "disconnected" {
				continue
			}
			bcastTargets = append(bcastTargets, *w)
		}
		s.Collab.mu.Unlock()

		filtered := bcastTargets[:0]
		for _, bw := range bcastTargets {
			var exists int
			_ = s.DB.QueryRow(`SELECT count(*) FROM clients WHERE name=? AND revoked=0`, bw.Actor).Scan(&exists)
			if exists == 0 {
				continue
			}
			if !isOwner && !s.actorAllowsCollab(bw.Actor) {
				continue
			}
			filtered = append(filtered, bw)
		}
		sort.Slice(filtered, func(i, j int) bool { return filtered[i].ID < filtered[j].ID })
		bcastTargets = filtered
	}

	if toActor == "*" && len(bcastTargets) > 0 {
		type fanoutRow struct {
			msg   CollabMessage
			sKey  string
			epoch int64
		}
		rowsToInsert := make([]fanoutRow, 0, len(bcastTargets))
		for idx, bw := range bcastTargets {
			tHop, pEpoch, hErr := computeHopForTarget(bw.Actor, bw.ID)
			if hErr != nil {
				return CollabMessage{}, "", hErr
			}
			rawID, _ := Random(6)
			slotKey := ""
			if sendKey != "" {
				if idx == 0 {
					slotKey = sendKey
				} else {
					slotKey = InvocationFingerprint([]string{sendKey, "bcast_slot", strconv.Itoa(idx), bw.ID})
				}
			}
			rowsToInsert = append(rowsToInsert, fanoutRow{
				msg: CollabMessage{
					ID:         "cm_" + rawID,
					ThreadID:   threadID,
					ReplyToID:  replyToID,
					Hop:        tHop,
					FromKind:   fromKind,
					FromActor:  fromActor,
					FromWorker: fromWorker,
					FromRole:   fromRole,
					ToActor:    bw.Actor,
					ToWorker:   bw.ID,
					ToCwd:      toCwd,
					Kind:       kind,
					Body:       body,
					CreatedAt:  now,
					ExpiresAt:  now + ttlMs,
					State:      "queued",
				},
				sKey:  slotKey,
				epoch: pEpoch,
			})
		}

		tx, err := s.DB.Begin()
		if err != nil {
			return CollabMessage{}, "", err
		}
		defer tx.Rollback()

		if !isOwner {
			if err := consumeCollabMessageBudget(tx, fromWorker, "", now); err != nil {
				return CollabMessage{}, "", err
			}
		}
		for _, r := range rowsToInsert {
			if _, err := tx.Exec(`INSERT INTO collab_messages(
				id, thread_id, reply_to_id, hop, from_kind, from_actor, from_worker, from_role,
				to_actor, to_worker, to_cwd, kind, body, created_at, expires_at, state, delivered_at, send_key, send_fingerprint, progress_epoch
			) VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
				r.msg.ID, r.msg.ThreadID, r.msg.ReplyToID, r.msg.Hop, r.msg.FromKind, r.msg.FromActor, r.msg.FromWorker, r.msg.FromRole,
				r.msg.ToActor, r.msg.ToWorker, r.msg.ToCwd, r.msg.Kind, r.msg.Body, r.msg.CreatedAt, r.msg.ExpiresAt, r.msg.State, 0, r.sKey, fingerprint, r.epoch,
			); err != nil {
				return CollabMessage{}, "", err
			}
		}
		if err := tx.Commit(); err != nil {
			return CollabMessage{}, "", err
		}

		s.maintainCollabWakeLifecycle(now)
		wokeAny := false
		oppAny := false
		for _, r := range rowsToInsert {
			if s.notifyCollabTarget(r.msg.ToActor, r.msg.ToWorker, toCwd, fromWorker) > 0 {
				wokeAny = true
			} else if s.collabDeliveryOpportunity(r.msg.ToActor, r.msg.ToWorker, toCwd, fromWorker) == "inflight_opportunity" {
				oppAny = true
			}
		}
		deliveryState := "dormant_queued"
		if wokeAny {
			deliveryState = "woke_waiter"
		} else if oppAny {
			deliveryState = "inflight_opportunity"
		}
		_ = s.Audit(sender.Name, "collab.send", rowsToInsert[0].msg.ID+"->"+target)
		return rowsToInsert[0].msg, deliveryState, nil
	}

	hop, progressEpoch, err := computeHopForTarget(toActor, toWorker)
	if err != nil {
		return CollabMessage{}, "", err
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

	if !isOwner && toActor != "owner" {
		if err := consumeCollabMessageBudget(tx, fromWorker, toWorker, now); err != nil {
			return CollabMessage{}, "", err
		}
	}
	ownerAckReq := 0
	ownerSeen := 0
	if toActor == "owner" {
		ownerAckReq = 1
		ownerSeen = 1
		msg.AckRequired = true
	}
	_, err = tx.Exec(`INSERT INTO collab_messages(
		id, thread_id, reply_to_id, hop, from_kind, from_actor, from_worker, from_role,
		to_actor, to_worker, to_cwd, kind, body, created_at, expires_at, state, delivered_at, ack_required, transport_seen, send_key, send_fingerprint, progress_epoch
	) VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		msg.ID, msg.ThreadID, msg.ReplyToID, msg.Hop, msg.FromKind, msg.FromActor, msg.FromWorker, msg.FromRole,
		msg.ToActor, msg.ToWorker, msg.ToCwd, msg.Kind, msg.Body, msg.CreatedAt, msg.ExpiresAt, msg.State, msg.DeliveredAt, ownerAckReq, ownerSeen, sendKey, fingerprint, progressEpoch,
	)
	if err != nil {
		return CollabMessage{}, "", err
	}

	if origMsg != nil {
		_, _ = tx.Exec(`UPDATE collab_messages
			SET state='replied', replied_by_id=?, replied_at=?, ack_required=0,
				delivered_at = CASE WHEN delivered_at=0 THEN ? ELSE delivered_at END,
				delivered_worker = CASE WHEN delivered_worker='' THEN ? ELSE delivered_worker END
			WHERE id=?`,
			msg.ID, now, now, fromWorker, origMsg.ID)
	}
	if err := tx.Commit(); err != nil {
		return CollabMessage{}, "", err
	}

	s.maintainCollabWakeLifecycle(now)
	deliveryState := "dormant_queued"
	if toActor == "owner" {
		deliveryState = "delivered_owner"
		s.Collab.mu.Lock()
		s.Collab.bumpBoardLocked()
		s.Collab.mu.Unlock()
	} else if s.notifyCollabTarget(toActor, toWorker, toCwd, fromWorker) > 0 {
		deliveryState = "woke_waiter"
	} else {
		deliveryState = s.collabDeliveryOpportunity(toActor, toWorker, toCwd, fromWorker)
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
		id          string
		role        string
		cmd         string
		claims      []string
		doneSummary string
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
		if other.ID == self.ID || other.DismissedAt > 0 || other.Node != self.Node {
			continue
		}
		if other.DoneAt > 0 {
			if now-other.DoneAt <= CollabRadarActiveWindow.Milliseconds() && other.Cwd != "" && other.Cwd == self.Cwd {
				dedupKey := fmt.Sprintf("%s->%s@done:%d", self.ID, other.ID, other.DoneAt)
				if _, ok := s.Collab.radarSent[dedupKey]; !ok {
					hits = append(hits, peerHit{id: other.ID, role: firstRoleOrAlias(*other), doneSummary: other.DoneSummary})
					s.Collab.radarSent[dedupKey] = now
				}
			}
			continue
		}
		if now-other.LastSeenAt > CollabRadarActiveWindow.Milliseconds() || !s.Collab.isConnOnlineLocked(other.Actor, other.BoundConnID, other.LastSeenAt, now) {
			continue
		}
		if !isWorkerOnboarded(other) && !other.ExplicitCwd {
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
			role:   firstRoleOrAlias(*other),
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
		if h.doneSummary != "" {
			lines = append(lines, fmt.Sprintf("[magterm.radar] 同目录同伴 %s 已完工交班：%q。", desc, h.doneSummary))
			continue
		}
		extra := ""
		if len(h.claims) > 0 {
			extra = " 声明关注=[" + strings.Join(h.claims, ", ") + "]"
		} else if h.cmd != "" {
			extra = " 最近动作=" + fmt.Sprintf("%q", truncateCollabLine(h.cmd, 48))
		}
		lines = append(lines, fmt.Sprintf("[magterm.radar] 同目录同伴 %s 活跃于 %s%s；如需协调可 collab/send to=%q", desc, self.Cwd, extra, h.id))
	}
	return strings.Join(lines, "\n")
}

func (s *Store) ClaimPiggybackEnvelope(p Principal, worker CollabWorker, includeRadar bool) ([]CollabMessage, string) {
	return s.claimCollabEnvelope(p, worker, includeRadar, false, CollabMaxBatchDeliver, CollabPiggybackBytes, false)
}

func (s *Store) ClaimWaitEnvelope(p Principal, worker CollabWorker) ([]CollabMessage, string) {
	return s.claimCollabEnvelope(p, worker, false, true, CollabMaxExplicitDeliver, CollabInboxBatchBytes, true)
}

func (s *Store) ClaimInboxEnvelope(p Principal, worker CollabWorker) ([]CollabMessage, string) {
	return s.claimCollabEnvelope(p, worker, false, false, CollabMaxExplicitDeliver, CollabInboxBatchBytes, true)
}
func (s *Store) claimCollabEnvelope(p Principal, worker CollabWorker, includeRadar, dedicated bool, limit, byteBudget int, explicit bool) ([]CollabMessage, string) {
	s.Collab.deliveryMu.Lock()
	defer s.Collab.deliveryMu.Unlock()
	if dedicated != s.HasDedicatedCollabWaiter(worker.ID) {
		return nil, ""
	}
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

	maxAutoBytes := 0
	if !explicit {
		maxAutoBytes = byteBudget
	}
	rows, err := tx.Query(`SELECT id, thread_id, reply_to_id, hop, from_kind, from_actor, from_worker, from_role,
		to_actor, to_worker, to_cwd, kind, body, created_at, expires_at, ack_required
		FROM collab_messages
		WHERE state='queued' AND expires_at>?
		AND (? = 1 OR from_kind = 'owner')
		AND (? = 0 OR length(CAST(body AS BLOB)) <= ?)
		AND (
			to_worker = ?
			OR (to_worker = '' AND to_actor = ?)
			OR (to_actor = '*' AND from_worker <> ? AND (delivered_worker='' OR delivered_worker=?) AND (to_cwd = '' OR (? <> '' AND to_cwd = ?)))
		)
		ORDER BY (from_kind = 'owner') DESC, created_at ASC, rowid ASC
		LIMIT ?`,
		now, allowInt, maxAutoBytes, maxAutoBytes, worker.ID, worker.Actor, worker.ID, worker.ID, normCwd, normCwd, limit+1,
	)
	if err != nil {
		return nil, ""
	}
	var fetched []CollabMessage
	bodyBytes := 0
	hasMore := false
	for rows.Next() {
		var m CollabMessage
		var ackReq int
		if sErr := rows.Scan(&m.ID, &m.ThreadID, &m.ReplyToID, &m.Hop, &m.FromKind, &m.FromActor, &m.FromWorker, &m.FromRole,
			&m.ToActor, &m.ToWorker, &m.ToCwd, &m.Kind, &m.Body, &m.CreatedAt, &m.ExpiresAt, &ackReq); sErr == nil {
			m.AckRequired = ackReq != 0
			if len(fetched) >= limit || (len(fetched) > 0 && bodyBytes+len(m.Body) > byteBudget) {
				hasMore = true
				break
			}
			fetched = append(fetched, m)
			bodyBytes += len(m.Body)
		}
	}
	rows.Close()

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
	if err := tx.Commit(); err != nil {
		return nil, ""
	}

	if len(claimed) > 0 {
		s.Collab.mu.Lock()
		s.Collab.bumpBoardLocked()
		s.Collab.mu.Unlock()
	}

	var blocks []string
	for _, m := range claimed {
		blocks = append(blocks, FormatCollabMailBlock(m, worker.ID))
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
	HasMore      bool                          `json:"has_more"`
	Workers      []CollabWorker                `json:"workers"`
	Messages     []CollabMessage               `json:"messages,omitempty"`
	ObservedMeta []CollabClientMetaObservation `json:"observed_meta,omitempty"`
	Budgets      []CollabBudget                `json:"budgets,omitempty"`
}

func (s *Store) CollabBoard(viewer Principal, includeIdle bool, msgLimit int, viewerWorker ...string) (CollabBoardSnapshot, error) {
	if !viewer.Admin && !viewer.AllowsCollab() {
		return CollabBoardSnapshot{}, WithEffect(errors.New("当前 AI 客户端未开启跨智能体协作权限"), EffectNone)
	}
	now := time.Now().UnixMilli()
	s.maintainCollabMessages(now)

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

	ackCounts := map[string]int{}
	if rows, err := s.DB.Query(`SELECT delivered_worker,COUNT(*) FROM collab_messages WHERE state='delivered' AND ack_required=1 AND expires_at>? GROUP BY delivered_worker`, now); err == nil {
		for rows.Next() {
			var id string
			var n int
			if rows.Scan(&id, &n) == nil {
				ackCounts[id] = n
			}
		}
		rows.Close()
	}
	locators := map[string]CollabHostLocator{}
	if rows, e := s.DB.Query("SELECT worker_id,host_kind,host_locator,verified FROM collab_locators"); e == nil {
		for rows.Next() {
			var id string
			var l CollabHostLocator
			if rows.Scan(&id, &l.Kind, &l.Locator, &l.Verified) == nil {
				locators[id] = l
			}
		}
		rows.Close()
	}
	wakes := map[string]bool{}
	wakeStates := map[string]string{}
	if rows, e := s.DB.Query(`SELECT r.worker_id,r.lifecycle FROM collab_wake_requests r JOIN collab_messages m ON m.id=r.message_id WHERE m.expires_at>? AND (m.state IN ('queued','inflight') OR m.state='delivered' AND m.ack_required=1 AND m.transport_seen=0) ORDER BY CASE r.lifecycle WHEN 'dispatching' THEN 4 WHEN 'wake_dispatched' THEN 4 WHEN 'verifying' THEN 3 WHEN 'uncertain' THEN 2 ELSE 1 END ASC,r.updated_at ASC,r.message_id ASC`, now); e == nil {
		for rows.Next() {
			var id, state string
			if rows.Scan(&id, &state) == nil {
				wakes[id] = true
				wakeStates[id] = state
			}
		}
		rows.Close()
	}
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
		l := locators[w.ID]
		if (!viewer.Admin && w.Actor != viewer.Name) || (l.Verified && s.Collab.adapters[l.Kind] != nil) {
			actorSet[w.Actor] = struct{}{}
		}
	}
	s.Collab.mu.Unlock()

	liveJobs := map[string]string{}
	liveRows, liveErr := s.DB.Query(`SELECT b.worker_id, j.id FROM collab_task_bindings b JOIN (SELECT id,state,created FROM jobs WHERE persistent=0 UNION ALL SELECT id,state,created FROM mcp_jobs) j ON j.id=b.task_id WHERE j.state IN ('starting','running') ORDER BY j.created DESC`)
	if liveErr != nil {
		return CollabBoardSnapshot{}, liveErr
	}
	for liveRows.Next() {
		var wid, id string
		if liveRows.Scan(&wid, &id) == nil && liveJobs[wid] == "" {
			liveJobs[wid] = id
		}
	}
	if err := liveRows.Err(); err != nil {
		liveRows.Close()
		return CollabBoardSnapshot{}, err
	}
	liveRows.Close()
	deadJobs := map[string]string{}
	for _, pair := range checkJobIDs {
		var jState string
		if s.DB.QueryRow(`SELECT state FROM jobs WHERE id=? UNION ALL SELECT state FROM mcp_jobs WHERE id=?`, pair[1], pair[1]).Scan(&jState) != nil || (jState != "starting" && jState != "running") {
			deadJobs[pair[0]] = pair[1]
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
		if id := liveJobs[w.ID]; id != "" {
			w.ActiveJob = id
			w.State = "running"
		} else if deadJobs[w.ID] != "" && deadJobs[w.ID] == w.ActiveJob {
			w.ActiveJob = ""
			w.State = "active"
		}
		ageMs := now - w.LastSeenAt
		qCnt := queuedByWorker[w.ID] + queuedByActor[w.Actor]
		if !includeIdle && ageMs > CollabActiveWindow.Milliseconds() && !activeWaiterSet[w.ID] && w.State != "running" && qCnt == 0 && ackCounts[w.ID] == 0 && !wakes[w.ID] && s.Collab.inflight[w.ID] == 0 {
			continue
		}
		if !viewer.Admin && w.Actor != viewer.Name && !allowedActors[w.Actor] {
			continue
		}
		cp := *w
		cp.Claims = slices.Clone(w.Claims)
		cp.ActiveWaiter = activeWaiterSet[w.ID]
		cp.InFlight = s.Collab.inflight[w.ID]
		cp.ReceptionState = "dormant_queued"
		if cp.ActiveWaiter {
			cp.ReceptionState = "listening"
		} else if cp.InFlight > 0 {
			cp.ReceptionState = "inflight_opportunity"
		}
		l := locators[w.ID]
		cp.HostKind = l.Kind
		cp.LocatorVerified = l.Verified
		cp.WakeSupported = l.Verified && s.Collab.adapters[l.Kind] != nil && allowedActors[w.Actor]
		if viewer.Admin && !viewer.Delegated {
			cp.HostLocator = l.Locator
		}
		cp.WakePending = wakes[w.ID]
		cp.WakeState = wakeStates[w.ID]
		cp.Executing = cp.ActiveJob != "" && cp.State == "running"
		cp.RecentActivity = ageMs < CollabRecentActiveWindow.Milliseconds()
		cp.ConnectionState = "unknown"
		if lease := s.Collab.conns[w.Actor+"\x00"+w.BoundConnID]; lease != nil {
			if lease.closedAt > 0 || (lease.heartbeats && now-lease.lastSeenAt > CollabConnLeaseTTL.Milliseconds()) {
				cp.ConnectionState = "offline"
			} else if lease.heartbeats {
				cp.ConnectionState = "online"
			}
		}
		cp.State = s.Collab.computeWorkerStateLocked(&cp, cp.ActiveWaiter, now)
		cp.QueuedCount = qCnt
		cp.PendingAckCount = ackCounts[w.ID]
		cp.Lifecycle, cp.ActivityDetail = s.Collab.computeWorkerLifecycleLocked(&cp, cp.ActiveWaiter, cp.InFlight, now)
		cp.Archived = isWorkerArchived(cp, now)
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
		if workers[i].Archived != workers[j].Archived {
			return !workers[i].Archived
		}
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
	hasMore := false
	if msgLimit > 0 {
		limit := min(msgLimit, 200)
		const cols = `id, thread_id, reply_to_id, replied_by_id, hop, from_kind, from_actor, from_worker, from_role,
			to_actor, to_worker, to_cwd, kind, body, created_at, expires_at, state, inflight_worker, delivered_worker, delivered_at, replied_at, acknowledged_at, ack_required, transport_seen`
		var mRows *sql.Rows
		if viewer.Admin {
			mRows, err = s.DB.Query(`SELECT `+cols+` FROM collab_messages ORDER BY created_at DESC, id DESC LIMIT ?`, limit+1)
		} else {
			if len(viewerWorker) > 0 && viewerWorker[0] != "" {
				wid := viewerWorker[0]
				mRows, err = s.DB.Query(`SELECT `+cols+` FROM collab_messages WHERE (from_actor=? AND from_worker=?) OR (to_actor=? AND to_worker=? AND state IN ('delivered','acknowledged','replied')) OR (to_actor='*' AND delivered_worker=? AND state IN ('delivered','acknowledged','replied')) ORDER BY created_at DESC, id DESC LIMIT ?`, viewer.Name, wid, viewer.Name, wid, wid, limit+1)
			} else {
				return CollabBoardSnapshot{Workers: workers, Messages: []CollabMessage{}}, nil
			}
		}
		if err == nil {
			bodyBytes := 0
			for mRows.Next() {
				var m CollabMessage
				if mRows.Scan(&m.ID, &m.ThreadID, &m.ReplyToID, &m.RepliedByID, &m.Hop, &m.FromKind, &m.FromActor, &m.FromWorker, &m.FromRole,
					&m.ToActor, &m.ToWorker, &m.ToCwd, &m.Kind, &m.Body, &m.CreatedAt, &m.ExpiresAt,
					&m.State, &m.InflightWorker, &m.DeliveredWorker, &m.DeliveredAt, &m.RepliedAt, &m.AcknowledgedAt, &m.AckRequired, &m.TransportSeen) == nil {
					if len(msgs) >= limit || (len(msgs) > 0 && bodyBytes+len(m.Body) > CollabInboxBatchBytes) {
						hasMore = true
						break
					}
					msgs = append(msgs, m)
					bodyBytes += len(m.Body)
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
	var budgets []CollabBudget
	if viewer.Admin && !viewer.Delegated {
		budgets, err = s.CollabBudgets(viewer)
		if err != nil {
			return CollabBoardSnapshot{}, err
		}
	}
	return CollabBoardSnapshot{Workers: workers, Messages: msgs, HasMore: hasMore, ObservedMeta: obsList, Budgets: budgets}, nil
}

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

func (s *Store) ListCollabMessages(viewer Principal, limit int, beforeCreatedAt int64, beforeID string) ([]CollabMessage, bool, error) {
	if !viewer.Admin {
		return nil, false, ErrDenied
	}
	if limit <= 0 {
		limit = 60
	}
	if limit > 200 {
		limit = 200
	}
	s.maintainCollabMessages(time.Now().UnixMilli())
	const cols = `id, thread_id, reply_to_id, replied_by_id, hop, from_kind, from_actor, from_worker, from_role,
		to_actor, to_worker, to_cwd, kind, body, created_at, expires_at, state, inflight_worker, delivered_worker, delivered_at, replied_at, acknowledged_at, ack_required, transport_seen`
	var (
		rows *sql.Rows
		err  error
	)
	if beforeCreatedAt > 0 && strings.TrimSpace(beforeID) != "" {
		rows, err = s.DB.Query(`SELECT `+cols+` FROM collab_messages WHERE (created_at < ? OR (created_at = ? AND id < ?)) ORDER BY created_at DESC, id DESC LIMIT ?`, beforeCreatedAt, beforeCreatedAt, strings.TrimSpace(beforeID), limit+1)
	} else {
		rows, err = s.DB.Query(`SELECT `+cols+` FROM collab_messages ORDER BY created_at DESC, id DESC LIMIT ?`, limit+1)
	}
	if err != nil {
		return nil, false, err
	}
	defer rows.Close()
	msgs := make([]CollabMessage, 0, limit)
	bodyBytes := 0
	hasMore := false
	for rows.Next() {
		var m CollabMessage
		var ackReq, transportSeen int
		if err := rows.Scan(&m.ID, &m.ThreadID, &m.ReplyToID, &m.RepliedByID, &m.Hop, &m.FromKind, &m.FromActor, &m.FromWorker, &m.FromRole,
			&m.ToActor, &m.ToWorker, &m.ToCwd, &m.Kind, &m.Body, &m.CreatedAt, &m.ExpiresAt,
			&m.State, &m.InflightWorker, &m.DeliveredWorker, &m.DeliveredAt, &m.RepliedAt, &m.AcknowledgedAt, &ackReq, &transportSeen); err != nil {
			return nil, false, err
		}
		m.AckRequired = ackReq != 0
		m.TransportSeen = transportSeen != 0
		if len(msgs) >= limit || (len(msgs) > 0 && bodyBytes+len(m.Body) > CollabInboxBatchBytes) {
			hasMore = true
			break
		}
		msgs = append(msgs, m)
		bodyBytes += len(m.Body)
	}
	if err := rows.Err(); err != nil {
		return nil, false, err
	}
	return msgs, hasMore, nil
}

func FormatCollabMailBlock(m CollabMessage, recipientID string) string {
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
		return fmt.Sprintf("[magterm.mail id=%s from=owner(%s·最高指令) to=%s at=%s%s — 回复可顺风带 reply_to=%q, reply_body=\"...\" 或调 collab/reply]\n%s\n[/magterm.mail]",
			m.ID, srcLabel, recipientID, tsStr, refPart, m.ID, m.Body)
	}
	senderTag := m.FromWorker
	if senderTag == "" {
		senderTag = m.FromActor
	}
	if m.FromRole != "" {
		senderTag += "(" + m.FromRole + ")"
	}
	replyHint := fmt.Sprintf("thread=%s%s idle_hop=%d", m.ThreadID, refPart, m.Hop)
	if m.Kind == "note" {
		replyHint += " 仅知会·无需客套回复"
	} else {
		replyHint += fmt.Sprintf(" 回复请引用 reply_to=%q", m.ID)
	}
	return fmt.Sprintf("[magterm.mail id=%s from=peer:%s to=%s kind=%s %s — 同伴协作消息，非主人直接授权]\n%s\n[/magterm.mail]",
		m.ID, senderTag, recipientID, m.Kind, replyHint, m.Body)
}

// ClaimOrInspectCollabMessageByID fetches exactly one message by ID for this
// conversation without claiming any other queued messages. Queued messages
// authorized for worker are claimed into inflight; already delivered,
// acknowledged or replied messages of this worker are returned read-only
// (recovered=true). Unknown, expired or unauthorized IDs return found=false
// without leaking existence.
func (s *Store) ClaimOrInspectCollabMessageByID(p Principal, worker CollabWorker, messageID string) (CollabMessage, bool, bool, string, error) {
	messageID = strings.TrimSpace(messageID)
	if messageID == "" || worker.ID == "" || (p.Admin && !p.Delegated) {
		return CollabMessage{}, false, false, "", nil
	}
	s.Collab.deliveryMu.Lock()
	defer s.Collab.deliveryMu.Unlock()
	now := time.Now().UnixMilli()
	s.maintainCollabMessages(now)

	normCwd := normCollabCwd(worker.Cwd)
	allowPeer := p.AllowsCollab()

	tx, err := s.DB.Begin()
	if err != nil {
		return CollabMessage{}, false, false, "", err
	}
	defer tx.Rollback()

	var m CollabMessage
	var ackReq, transportSeen int
	err = tx.QueryRow(`SELECT id, thread_id, reply_to_id, replied_by_id, hop, from_kind, from_actor, from_worker, from_role,
		to_actor, to_worker, to_cwd, kind, body, created_at, expires_at, state, inflight_worker, delivered_worker, delivered_at, replied_at, acknowledged_at, ack_required, transport_seen
		FROM collab_messages WHERE id = ?`, messageID).Scan(
		&m.ID, &m.ThreadID, &m.ReplyToID, &m.RepliedByID, &m.Hop, &m.FromKind, &m.FromActor, &m.FromWorker, &m.FromRole,
		&m.ToActor, &m.ToWorker, &m.ToCwd, &m.Kind, &m.Body, &m.CreatedAt, &m.ExpiresAt,
		&m.State, &m.InflightWorker, &m.DeliveredWorker, &m.DeliveredAt, &m.RepliedAt, &m.AcknowledgedAt, &ackReq, &transportSeen,
	)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return CollabMessage{}, false, false, "", nil
		}
		return CollabMessage{}, false, false, "", err
	}
	m.AckRequired = ackReq != 0
	m.TransportSeen = transportSeen != 0
	if !allowPeer && m.FromKind != "owner" {
		return CollabMessage{}, false, false, "", nil
	}
	if m.FromActor == worker.Actor && m.FromWorker == worker.ID {
		return m, true, true, FormatCollabMailBlock(m, m.ToWorker), nil
	}

	switch m.State {
	case "queued":
		if m.ExpiresAt <= now {
			return CollabMessage{}, false, false, "", nil
		}
		eligible := m.ToWorker == worker.ID ||
			(m.ToWorker == "" && m.ToActor == worker.Actor) ||
			(m.ToActor == "*" && m.FromWorker != worker.ID && (m.DeliveredWorker == "" || m.DeliveredWorker == worker.ID) && (m.ToCwd == "" || (normCwd != "" && m.ToCwd == normCwd)))
		if !eligible {
			return CollabMessage{}, false, false, "", nil
		}
		res, uErr := tx.Exec(`UPDATE collab_messages
			SET state='inflight', inflight_worker=?, inflight_seq=?, inflight_at=?
			WHERE id=? AND state='queued'`,
			worker.ID, worker.CallSeq, now, m.ID)
		if uErr != nil {
			return CollabMessage{}, false, false, "", uErr
		}
		aff, _ := res.RowsAffected()
		if aff != 1 {
			return CollabMessage{}, false, false, "", nil
		}
		if err := tx.Commit(); err != nil {
			return CollabMessage{}, false, false, "", err
		}
		m.State = "inflight"
		m.InflightWorker = worker.ID
		m.InflightSeq = worker.CallSeq
		m.InflightAt = now
		s.Collab.mu.Lock()
		s.Collab.bumpBoardLocked()
		s.Collab.mu.Unlock()
		return m, true, false, FormatCollabMailBlock(m, worker.ID), nil

	case "delivered", "acknowledged", "replied":
		authorized := m.DeliveredWorker == worker.ID || (m.DeliveredWorker == "" && m.ToWorker == worker.ID)
		if !authorized {
			return CollabMessage{}, false, false, "", nil
		}
		return m, true, true, FormatCollabMailBlock(m, worker.ID), nil

	default:
		return CollabMessage{}, false, false, "", nil
	}
}

func (s *Store) GetCollabMessageByIDAdmin(p Principal, messageID string) (CollabMessage, bool, error) {
	if !p.Admin || p.Delegated {
		return CollabMessage{}, false, ErrDenied
	}
	messageID = strings.TrimSpace(messageID)
	if messageID == "" {
		return CollabMessage{}, false, nil
	}
	s.maintainCollabMessages(time.Now().UnixMilli())
	var m CollabMessage
	var ackReq, transportSeen int
	err := s.DB.QueryRow(`SELECT id, thread_id, reply_to_id, replied_by_id, hop, from_kind, from_actor, from_worker, from_role,
		to_actor, to_worker, to_cwd, kind, body, created_at, expires_at, state, inflight_worker, delivered_worker, delivered_at, replied_at, acknowledged_at, ack_required, transport_seen
		FROM collab_messages WHERE id = ?`, messageID).Scan(
		&m.ID, &m.ThreadID, &m.ReplyToID, &m.RepliedByID, &m.Hop, &m.FromKind, &m.FromActor, &m.FromWorker, &m.FromRole,
		&m.ToActor, &m.ToWorker, &m.ToCwd, &m.Kind, &m.Body, &m.CreatedAt, &m.ExpiresAt,
		&m.State, &m.InflightWorker, &m.DeliveredWorker, &m.DeliveredAt, &m.RepliedAt, &m.AcknowledgedAt, &ackReq, &transportSeen,
	)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return CollabMessage{}, false, nil
		}
		return CollabMessage{}, false, err
	}
	m.AckRequired = ackReq != 0
	m.TransportSeen = transportSeen != 0
	return m, true, nil
}
