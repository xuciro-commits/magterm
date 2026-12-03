package engine

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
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
	CollabActiveWindow      = 15 * time.Minute
	CollabRadarActiveWindow = 5 * time.Minute
	CollabRadarCooldown     = 15 * time.Minute
	CollabInflightTimeout   = 45 * time.Second
	CollabDefaultTTL        = 30 * time.Minute
	CollabMaxPeerHops       = 8
	CollabMaxBodyRunes      = 4000
	CollabMaxBatchDeliver   = 3
)

type collabSessionCtxKey struct{}

// WithCollabSession attaches a transport-level MCP session identifier (e.g.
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

// MintStatelessMCPSessionID issues a stateless HMAC-authenticated Mcp-Session-Id
// on MCP initialize so multiple concurrent chat tabs under the same Client token
// automatically split into distinct workers without server-side session leaks.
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
	ID           string   `json:"id"`
	Actor        string   `json:"actor"`
	ActorLabel   string   `json:"actor_label"`
	Slot         int      `json:"slot"`
	SessionKey   string   `json:"-"`
	Role         string   `json:"role,omitempty"`
	Summary      string   `json:"summary,omitempty"`
	OwnerAlias   string   `json:"owner_alias,omitempty"`
	Claims       []string `json:"claims,omitempty"`
	Node         string   `json:"node"`
	Cwd          string   `json:"cwd,omitempty"`
	State        string   `json:"state"` // "running" | "listening" | "active" | "idle"
	ActiveJob    string   `json:"active_job,omitempty"`
	LastTool     string   `json:"last_tool,omitempty"`
	LastCommand  string   `json:"last_command,omitempty"`
	CallSeq      uint64   `json:"call_seq"`
	CreatedAt    int64    `json:"created_at"`
	LastSeenAt   int64    `json:"last_seen_at"`
	QueuedCount  int      `json:"queued_count"`
	DisplayTitle string   `json:"display_title"`
	ActiveWaiter bool     `json:"active_waiter"`
}

type CollabMessage struct {
	ID             string `json:"id"`
	ThreadID       string `json:"thread_id"`
	Hop            int    `json:"hop"`
	FromKind       string `json:"from_kind"` // "owner" | "peer"
	FromActor      string `json:"from_actor"`
	FromWorker     string `json:"from_worker,omitempty"`
	FromRole       string `json:"from_role,omitempty"`
	ToActor        string `json:"to_actor"`
	ToWorker       string `json:"to_worker,omitempty"`
	ToCwd          string `json:"to_cwd,omitempty"`
	Kind           string `json:"kind"` // "steer"|"task"|"question"|"review"|"contract"|"reply"|"note"
	Body           string `json:"body"`
	CreatedAt      int64  `json:"created_at"`
	ExpiresAt      int64  `json:"expires_at"`
	State          string `json:"state"` // "queued"|"inflight"|"delivered"|"expired"
	InflightWorker string `json:"inflight_worker,omitempty"`
	InflightSeq    uint64 `json:"inflight_seq,omitempty"`
	InflightAt     int64  `json:"inflight_at,omitempty"`
	DeliveredAt    int64  `json:"delivered_at,omitempty"`
}

type CollabSendSpec struct {
	FromWorker string
	To         string
	Kind       string
	Body       string
	ThreadID   string
	TTLS       int
}

type CollabCheckinSpec struct {
	Worker  string
	Role    string
	Summary string
	Claims  []string
	Cwd     string
	Node    string
}

type CollabTouchInput struct {
	SessionKey     string
	ExplicitWorker string
	TaskID         string
	Node           string
	Cwd            string
	Tool           string
	Command        string
}

type CollabRuntime struct {
	mu            sync.Mutex
	nextSlot      map[string]int
	workers       map[string]*CollabWorker // key: workerID ("chatgpt#1")
	bySession     map[string]string        // key: actor + "\x00" + sessionKey -> workerID
	byTask        map[string]string        // key: jobID / sessionID -> workerID
	radarSent     map[string]int64         // key: selfID + "->" + peerID + "@" + cwd -> tsMs
	waiters       map[uint64]*collabWaiter
	nextWaiterSeq uint64
	boardSeq      uint64
	boardWake     chan struct{}
}

type collabWaiter struct {
	actor    string
	workerID string
	cwd      string
	ch       chan struct{}
}

func (r *CollabRuntime) initLocked() {
	if r.nextSlot == nil {
		r.nextSlot = map[string]int{}
		r.workers = map[string]*CollabWorker{}
		r.bySession = map[string]string{}
		r.byTask = map[string]string{}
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
	_, err := s.DB.Exec(`CREATE TABLE IF NOT EXISTS collab_messages (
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
	return err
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

// TouchWorker resolves or allocates the caller's session-scoped CollabWorker
// via the 3-tier waterfall, increments CallSeq, and implicitly ACKs any prior
// inflight messages that were piggybacked on an earlier call of this worker.
func (s *Store) TouchWorker(p Principal, in CollabTouchInput) CollabWorker {
	actor := strings.TrimSpace(p.Name)
	if actor == "" || (p.Admin && !p.Delegated) {
		return CollabWorker{}
	}
	now := time.Now().UnixMilli()
	sessKey := sanitizeSessionKey(in.SessionKey)
	explicit := strings.TrimSpace(in.ExplicitWorker)
	taskID := strings.TrimSpace(in.TaskID)
	cwd := normCollabCwd(in.Cwd)
	node := strings.TrimSpace(in.Node)
	if node == "" {
		node = "local"
	}
	lbl := s.clientLabel(actor)

	s.Collab.mu.Lock()
	s.Collab.initLocked()

	var w *CollabWorker
	// Tier 1: Explicit worker owned by this actor
	if explicit != "" && strings.HasPrefix(explicit, actor+"#") {
		if existing, ok := s.Collab.workers[explicit]; ok && existing.Actor == actor {
			w = existing
			if sessKey != "" && w.SessionKey == "" {
				w.SessionKey = sessKey
				s.Collab.bySession[actor+"\x00"+sessKey] = w.ID
			}
		}
	}
	// Tier 2: Transport session key (stdio instance or Mcp-Session-Id)
	if w == nil && sessKey != "" {
		mapKey := actor + "\x00" + sessKey
		if wid, ok := s.Collab.bySession[mapKey]; ok {
			w = s.Collab.workers[wid]
		}
		if w == nil {
			slot := s.Collab.nextSlot[actor] + 1
			s.Collab.nextSlot[actor] = slot
			wid := fmt.Sprintf("%s#%d", actor, slot)
			w = &CollabWorker{
				ID:         wid,
				Actor:      actor,
				ActorLabel: lbl,
				Slot:       slot,
				SessionKey: sessKey,
				Node:       node,
				CreatedAt:  now,
			}
			s.Collab.workers[wid] = w
			s.Collab.bySession[mapKey] = wid
		}
	}
	// Tier 3a: Task / Session handle inheritance
	if w == nil && taskID != "" {
		if wid, ok := s.Collab.byTask[taskID]; ok {
			if existing := s.Collab.workers[wid]; existing != nil && existing.Actor == actor {
				w = existing
			}
		}
	}
	// Tier 3b: Cwd affinity among sessionless workers, or default actor#1
	if w == nil {
		if cwd != "" {
			for _, cand := range s.Collab.workers {
				if cand.Actor == actor && cand.SessionKey == "" && cand.Cwd == cwd && now-cand.LastSeenAt <= CollabActiveWindow.Milliseconds() {
					w = cand
					break
				}
			}
		}
		if w == nil {
			defaultID := actor + "#1"
			if existing, ok := s.Collab.workers[defaultID]; ok && existing.SessionKey == "" {
				w = existing
			} else {
				slot := s.Collab.nextSlot[actor] + 1
				s.Collab.nextSlot[actor] = slot
				wid := fmt.Sprintf("%s#%d", actor, slot)
				w = &CollabWorker{
					ID:         wid,
					Actor:      actor,
					ActorLabel: lbl,
					Slot:       slot,
					Node:       node,
					CreatedAt:  now,
				}
				s.Collab.workers[wid] = w
			}
		}
	}

	w.ActorLabel = lbl
	w.CallSeq++
	w.LastSeenAt = now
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
	if w.State == "" || w.State == "idle" {
		w.State = "active"
	}
	w.DisplayTitle = formatWorkerTitle(*w)
	snap := *w
	s.Collab.bumpBoardLocked()
	s.Collab.mu.Unlock()

	s.ackInflightMessages(snap.ID, snap.CallSeq)
	return snap
}

func (s *Store) BindTaskWorker(taskID, workerID string, running bool, cwd string) {
	taskID = strings.TrimSpace(taskID)
	if workerID == "" {
		return
	}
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
		s.Collab.bumpBoardLocked()
	}
	s.Collab.mu.Unlock()
}

func (s *Store) CheckinWorker(p Principal, sessionKey string, spec CollabCheckinSpec) (CollabWorker, error) {
	if !p.AllowsCollab() {
		return CollabWorker{}, WithEffect(errors.New("当前 AI 客户端已被关闭跨智能体协作权限"), EffectNone)
	}
	w := s.TouchWorker(p, CollabTouchInput{
		SessionKey:     sessionKey,
		ExplicitWorker: spec.Worker,
		Node:           spec.Node,
		Cwd:            spec.Cwd,
		Tool:           "collab/checkin",
	})
	if w.ID == "" {
		return CollabWorker{}, WithEffect(errors.New("管理员身份无需挂工牌，可直接调用 board 或 send"), EffectNone)
	}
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
		s.Collab.bumpBoardLocked()
	}
	s.Collab.mu.Unlock()
	return w, nil
}

func (s *Store) SetWorkerOwnerAlias(workerID, alias string) (CollabWorker, error) {
	s.Collab.mu.Lock()
	defer s.Collab.mu.Unlock()
	s.Collab.initLocked()
	w, ok := s.Collab.workers[strings.TrimSpace(workerID)]
	if !ok {
		return CollabWorker{}, ErrNotFound
	}
	w.OwnerAlias = truncateCollabLine(alias, 32)
	w.DisplayTitle = formatWorkerTitle(*w)
	s.Collab.bumpBoardLocked()
	return *w, nil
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
		actor:    actor,
		workerID: workerID,
		cwd:      normCwd,
		ch:       ch,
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
		case toActor != "":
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

func (s *Store) ackInflightMessages(workerID string, currentSeq uint64) {
	if workerID == "" || currentSeq <= 1 {
		return
	}
	now := time.Now().UnixMilli()
	res, err := s.DB.Exec(`UPDATE collab_messages
		SET state='delivered', delivered_at=?
		WHERE state='inflight' AND inflight_worker=? AND inflight_seq < ?`,
		now, workerID, currentSeq)
	if err == nil {
		if n, _ := res.RowsAffected(); n > 0 {
			s.Collab.mu.Lock()
			s.Collab.bumpBoardLocked()
			s.Collab.mu.Unlock()
		}
	}
}

func (s *Store) maintainCollabMessages(now int64) {
	_, _ = s.DB.Exec(`UPDATE collab_messages SET state='expired' WHERE state IN ('queued','inflight') AND expires_at<=?`, now)
	_, _ = s.DB.Exec(`UPDATE collab_messages
		SET state='queued', inflight_worker='', inflight_seq=0, inflight_at=0
		WHERE state='inflight' AND inflight_at > 0 AND inflight_at <= ?`,
		now-CollabInflightTimeout.Milliseconds())
}

// RequeueExpiredInflightForTest allows deterministic verification of the 2-phase
// lease timeout recovery without sleeping 45 seconds in unit tests.
func (s *Store) RequeueExpiredInflightAt(nowMs int64) {
	s.maintainCollabMessages(nowMs)
}

// SendCollabMessage validates permissions and hop budget, persists the message,
// wakes any active wait on the target worker, and returns an honest delivery state.
func (s *Store) SendCollabMessage(sender Principal, fromSource string, spec CollabSendSpec) (CollabMessage, string, error) {
	body := strings.TrimSpace(spec.Body)
	if body == "" {
		return CollabMessage{}, "", WithEffect(errors.New("口信内容不能为空"), EffectNone)
	}
	if utf8.RuneCountInString(body) > CollabMaxBodyRunes {
		return CollabMessage{}, "", WithEffect(fmt.Errorf("口信内容过长（最多 %d 字）", CollabMaxBodyRunes), EffectNone)
	}
	isOwner := sender.Admin && !sender.Delegated
	if !isOwner && !sender.AllowsCollab() {
		return CollabMessage{}, "", WithEffect(errors.New("当前 AI 客户端未开启跨智能体协作权限"), EffectNone)
	}

	target := strings.TrimSpace(spec.To)
	if target == "" {
		return CollabMessage{}, "", WithEffect(errors.New("请指定接收目标（如 chatgpt#1、chatgpt、* 或 cwd:/path）"), EffectNone)
	}

	var toActor, toWorker, toCwd string
	switch {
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
	default:
		toActor = target
		if !validName.MatchString(toActor) {
			return CollabMessage{}, "", WithEffect(errors.New("目标 AI 名称无效"), EffectNone)
		}
	}

	if toActor != "*" {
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

	now := time.Now().UnixMilli()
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
			}
		}
		s.Collab.mu.Unlock()
	}

	threadID := strings.TrimSpace(spec.ThreadID)
	if threadID == "" {
		if toActor == "*" {
			rnd, _ := Random(6)
			threadID = "th_bcast_" + rnd
		} else {
			pair := []string{sender.Name, toActor}
			sort.Strings(pair)
			threadID = "th_" + pair[0] + "_" + pair[1]
		}
	}

	hop := 1
	if !isOwner {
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
	msg := CollabMessage{
		ID:         "cm_" + rawID,
		ThreadID:   threadID,
		Hop:        hop,
		FromKind:   fromKind,
		FromActor:  fromActor,
		FromWorker: fromWorker,
		FromRole:   fromRole,
		ToActor:    toActor,
		ToWorker:   toWorker,
		ToCwd:      toCwd,
		Kind:       kind,
		Body:       body,
		CreatedAt:  now,
		ExpiresAt:  now + ttlMs,
		State:      "queued",
	}

	_, err := s.DB.Exec(`INSERT INTO collab_messages(
		id, thread_id, hop, from_kind, from_actor, from_worker, from_role,
		to_actor, to_worker, to_cwd, kind, body, created_at, expires_at, state
	) VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		msg.ID, msg.ThreadID, msg.Hop, msg.FromKind, msg.FromActor, msg.FromWorker, msg.FromRole,
		msg.ToActor, msg.ToWorker, msg.ToCwd, msg.Kind, msg.Body, msg.CreatedAt, msg.ExpiresAt, msg.State,
	)
	if err != nil {
		return CollabMessage{}, "", err
	}

	woke := s.notifyCollabTarget(toActor, toWorker, toCwd, fromWorker)
	deliveryState := "idle_unmonitored"
	if woke > 0 {
		deliveryState = "woke_waiter"
	} else {
		s.Collab.mu.Lock()
		for _, w := range s.Collab.workers {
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
		if other.ID == self.ID || now-other.LastSeenAt > CollabRadarActiveWindow.Milliseconds() {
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
		lines = append(lines, fmt.Sprintf("[magterm.radar] 同目录在岗同伴 %s 正在 %s 活跃%s；如需协调避免冲突可调用 exec(capability=\"collab\", operation=\"send\", arguments={\"to\":%q, \"body\":\"...\"})。", desc, self.Cwd, extra, h.id))
	}
	return strings.Join(lines, "\n")
}

// ClaimPiggybackEnvelope atomically claims up to CollabMaxBatchDeliver queued
// messages into 'inflight' state bound to (worker.ID, worker.CallSeq) and
// returns the formatted out-of-band envelope banner (plus any single-shot radar notice).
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

	rows, err := tx.Query(`SELECT id, thread_id, hop, from_kind, from_actor, from_worker, from_role,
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
		if sErr := rows.Scan(&m.ID, &m.ThreadID, &m.Hop, &m.FromKind, &m.FromActor, &m.FromWorker, &m.FromRole,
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
		if m.FromKind == "owner" {
			srcLabel := "主人电脑"
			if strings.HasPrefix(m.FromActor, "mobile:") {
				srcLabel = "主人手机"
			}
			blocks = append(blocks, fmt.Sprintf("[magterm.mail id=%s from=owner(%s·最高指令) to=%s at=%s]\n%s\n[/magterm.mail]",
				m.ID, srcLabel, worker.ID, tsStr, m.Body))
		} else {
			senderTag := m.FromWorker
			if senderTag == "" {
				senderTag = m.FromActor
			}
			if m.FromRole != "" {
				senderTag += "(" + m.FromRole + ")"
			}
			replyHint := fmt.Sprintf("thread=%s hop=%d/%d", m.ThreadID, m.Hop, CollabMaxPeerHops)
			if m.Kind == "note" {
				replyHint += " 仅知会·无需礼貌回复"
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
	Workers  []CollabWorker  `json:"workers"`
	Messages []CollabMessage `json:"messages,omitempty"`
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
				} else if ta != "" && ta != "*" {
					queuedByActor[ta] += cnt
				}
			}
		}
		qRows.Close()
	}

	s.Collab.mu.Lock()
	s.Collab.initLocked()
	activeWaiterSet := map[string]bool{}
	for _, wt := range s.Collab.waiters {
		if wt.workerID != "" {
			activeWaiterSet[wt.workerID] = true
		}
	}
	seenActors := map[string]bool{}
	workers := make([]CollabWorker, 0, len(s.Collab.workers))
	for _, w := range s.Collab.workers {
		seenActors[w.Actor] = true
		ageMs := now - w.LastSeenAt
		if !includeIdle && ageMs > CollabActiveWindow.Milliseconds() && !activeWaiterSet[w.ID] && queuedByWorker[w.ID] == 0 && queuedByActor[w.Actor] == 0 {
			continue
		}
		if !viewer.Admin && w.Actor != viewer.Name && !s.actorAllowsCollab(w.Actor) {
			continue
		}
		cp := *w
		cp.Claims = slices.Clone(w.Claims)
		cp.ActiveWaiter = activeWaiterSet[w.ID]
		if cp.State == "running" && cp.ActiveJob != "" {
			var jState string
			if s.DB.QueryRow(`SELECT state FROM jobs WHERE id=?`, cp.ActiveJob).Scan(&jState) == nil && jState != "starting" && jState != "running" {
				cp.ActiveJob = ""
				cp.State = "active"
			}
		}
		if cp.State != "running" && cp.State != "listening" {
			if ageMs > 3*60*1000 {
				cp.State = "idle"
			} else {
				cp.State = "active"
			}
		}
		cp.QueuedCount = queuedByWorker[w.ID] + queuedByActor[w.Actor]
		cp.DisplayTitle = formatWorkerTitle(cp)
		workers = append(workers, cp)
	}
	s.Collab.mu.Unlock()

	// Also synthesize placeholder badges from recent RouteTrace calls if daemon just restarted
	// or an Agent ran commands before TouchWorker saw a session header.
	for _, rc := range s.Routes.Snapshot() {
		if rc.Actor == "" || rc.Actor == "local-admin" || seenActors[rc.Actor] {
			continue
		}
		if now-rc.Started > CollabActiveWindow.Milliseconds() {
			continue
		}
		if !viewer.Admin && rc.Actor != viewer.Name && !s.actorAllowsCollab(rc.Actor) {
			continue
		}
		seenActors[rc.Actor] = true
		wid := rc.Actor + "#1"
		lbl := s.clientLabel(rc.Actor)
		workers = append(workers, CollabWorker{
			ID:           wid,
			Actor:        rc.Actor,
			ActorLabel:   lbl,
			Slot:         1,
			Node:         rc.Node,
			State:        "active",
			LastTool:     rc.Tool,
			LastSeenAt:   rc.Started,
			QueuedCount:  queuedByWorker[wid] + queuedByActor[rc.Actor],
			DisplayTitle: wid,
		})
	}

	sort.Slice(workers, func(i, j int) bool {
		if workers[i].LastSeenAt != workers[j].LastSeenAt {
			return workers[i].LastSeenAt > workers[j].LastSeenAt
		}
		return workers[i].ID < workers[j].ID
	})

	var msgs []CollabMessage
	if msgLimit > 0 {
		limit := min(msgLimit, 50)
		var mRows *sql.Rows
		if viewer.Admin {
			mRows, err = s.DB.Query(`SELECT id, thread_id, hop, from_kind, from_actor, from_worker, from_role,
				to_actor, to_worker, to_cwd, kind, body, created_at, expires_at, state, inflight_worker, delivered_at
				FROM collab_messages ORDER BY created_at DESC, rowid DESC LIMIT ?`, limit)
		} else {
			mRows, err = s.DB.Query(`SELECT id, thread_id, hop, from_kind, from_actor, from_worker, from_role,
				to_actor, to_worker, to_cwd, kind, body, created_at, expires_at, state, inflight_worker, delivered_at
				FROM collab_messages WHERE from_actor=? OR to_actor=? OR to_actor='*' ORDER BY created_at DESC, rowid DESC LIMIT ?`,
				viewer.Name, viewer.Name, limit)
		}
		if err == nil {
			for mRows.Next() {
				var m CollabMessage
				if mRows.Scan(&m.ID, &m.ThreadID, &m.Hop, &m.FromKind, &m.FromActor, &m.FromWorker, &m.FromRole,
					&m.ToActor, &m.ToWorker, &m.ToCwd, &m.Kind, &m.Body, &m.CreatedAt, &m.ExpiresAt,
					&m.State, &m.InflightWorker, &m.DeliveredAt) == nil {
					msgs = append(msgs, m)
				}
			}
			mRows.Close()
		}
	}
	if msgs == nil {
		msgs = []CollabMessage{}
	}
	return CollabBoardSnapshot{Workers: workers, Messages: msgs}, nil
}

// BackdateWorkerSeenForTest moves a worker's LastSeenAt backward for deterministic idle-fold testing.
func (s *Store) BackdateWorkerSeenForTest(workerID string, age time.Duration) {
	s.Collab.mu.Lock()
	defer s.Collab.mu.Unlock()
	s.Collab.initLocked()
	if w, ok := s.Collab.workers[workerID]; ok {
		w.LastSeenAt = time.Now().Add(-age).UnixMilli()
		w.State = "active"
	}
}
