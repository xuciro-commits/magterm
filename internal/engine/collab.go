package engine

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"sort"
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
	CollabHandoffTTL         = 24 * time.Hour
	CollabMaxPeerHops        = 16
	CollabPiggybackBytes     = 32 << 10
	CollabInboxBatchBytes    = 512 << 10
	CollabMaxBatchDeliver    = 8
	CollabMaxExplicitDeliver = 20
)

// resolveCollabMessageTTLMs assigns a 24h default TTL to owner directives and
// structured cross-session handoff/reply kinds when ttl_s is omitted, while
// keeping ephemeral peer notes/questions at CollabDefaultTTL (30m).
func resolveCollabMessageTTLMs(isOwner bool, kind string, explicitTTLS int) int64 {
	if explicitTTLS > 0 {
		return int64(min(max(explicitTTLS, 15), 86400)) * 1000
	}
	if isOwner {
		return CollabHandoffTTL.Milliseconds()
	}
	switch kind {
	case "steer", "task", "review", "contract", "reply":
		return CollabHandoffTTL.Milliseconds()
	default:
		return CollabDefaultTTL.Milliseconds()
	}
}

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
	taskOrder     []string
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
	bgOrder       map[string][]string
	peerSeen      map[string]map[string]struct{}
	peerSeenOrder map[string][]string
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
		r.taskOrder = nil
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
		r.bgOrder = map[string][]string{}
		r.peerSeen = map[string]map[string]struct{}{}
		r.peerSeenOrder = map[string][]string{}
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
		defaultID := actor + "#1"
		if existing, ok := s.Collab.workers[defaultID]; ok && existing.DismissedAt == 0 && existing.BoundConnID == "" && existing.NativeConvID == "" && !existing.HandleConfirmed {
			w = existing
		} else {
			w = s.Collab.allocWorkerLocked(actor, lbl, node, "connection", "", "", now)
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
	s.Collab.forgetDismissedPeerLocked(workerID)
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
	s.Collab.taskOrder = nil
	s.Collab.radarSent = map[string]int64{}
	s.Collab.listenIntent = map[string]int64{}
	s.Collab.controlSent = map[string]int64{}
	s.Collab.axEdgeSent = map[string]int64{}
	s.Collab.lastHUD = map[string]string{}
	s.Collab.bgTracked = map[string]map[string]struct{}{}
	s.Collab.bgOrder = map[string][]string{}
	s.Collab.peerSeen = map[string]map[string]struct{}{}
	s.Collab.peerSeenOrder = map[string][]string{}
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
