package engine

import (
	"database/sql"
	"fmt"
	"strings"
	"sync"
	"time"
)

const DefaultOwnerReminderDelay = 5 * time.Minute

type OwnerReminderItem struct {
	Key       string `json:"key"`
	Kind      string `json:"kind"`
	TargetID  string `json:"target_id"`
	Actor     string `json:"actor"`
	Title     string `json:"title"`
	Body      string `json:"body"`
	CreatedAt int64  `json:"created_at"`
	DueAt     int64  `json:"due_at"`
}

type OwnerReminderDispatcher func(s *Store, items []OwnerReminderItem)

var (
	ownerReminderDispatchMu sync.RWMutex
	ownerReminderDispatchFn OwnerReminderDispatcher
)

func SetOwnerReminderDispatcher(fn OwnerReminderDispatcher) {
	ownerReminderDispatchMu.Lock()
	ownerReminderDispatchFn = fn
	ownerReminderDispatchMu.Unlock()
}

func getOwnerReminderDispatcher() OwnerReminderDispatcher {
	ownerReminderDispatchMu.RLock()
	fn := ownerReminderDispatchFn
	ownerReminderDispatchMu.RUnlock()
	return fn
}

type OwnerReminderScheduler struct {
	store   *Store
	mu      sync.Mutex
	delayMs int64
	closed  bool
	timer   *time.Timer
	nextDue int64
}

func NewOwnerReminderScheduler(s *Store, delay time.Duration) *OwnerReminderScheduler {
	if delay <= 0 {
		delay = DefaultOwnerReminderDelay
	}
	return &OwnerReminderScheduler{
		store:   s,
		delayMs: delay.Milliseconds(),
	}
}

func (r *OwnerReminderScheduler) ensureTable() error {
	if r == nil || r.store == nil || r.store.DB == nil {
		return nil
	}
	_, err := r.store.DB.Exec(`
CREATE TABLE IF NOT EXISTS owner_reminders (
  key TEXT PRIMARY KEY,
  kind TEXT NOT NULL,
  target_id TEXT NOT NULL,
  actor TEXT NOT NULL,
  title TEXT NOT NULL,
  body TEXT NOT NULL,
  created_at INTEGER NOT NULL,
  due_at INTEGER NOT NULL,
  fired_at INTEGER NOT NULL DEFAULT 0,
  cancelled_at INTEGER NOT NULL DEFAULT 0
);
CREATE INDEX IF NOT EXISTS idx_owner_reminders_pending ON owner_reminders(fired_at, cancelled_at, due_at);
`)
	return err
}

func (r *OwnerReminderScheduler) Start() error {
	if err := r.ensureTable(); err != nil {
		return err
	}
	r.rearm()
	return nil
}

func (r *OwnerReminderScheduler) SetDelayForTest(delay time.Duration) {
	if r == nil {
		return
	}
	r.mu.Lock()
	r.delayMs = max(int64(10), delay.Milliseconds())
	r.mu.Unlock()
	r.rearm()
}

func (r *OwnerReminderScheduler) DelayMs() int64 {
	if r == nil {
		return DefaultOwnerReminderDelay.Milliseconds()
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.delayMs
}

func (r *OwnerReminderScheduler) Close() {
	if r == nil {
		return
	}
	r.mu.Lock()
	r.closed = true
	if r.timer != nil {
		r.timer.Stop()
		r.timer = nil
	}
	r.nextDue = 0
	r.mu.Unlock()
}

func (r *OwnerReminderScheduler) rearm() {
	if r == nil || r.store == nil || r.store.DB == nil {
		return
	}
	r.mu.Lock()
	if r.closed {
		r.mu.Unlock()
		return
	}
	r.mu.Unlock()

	var minDue sql.NullInt64
	err := r.store.DB.QueryRow(`SELECT MIN(due_at) FROM owner_reminders WHERE fired_at=0 AND cancelled_at=0`).Scan(&minDue)
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed {
		return
	}
	if err != nil || !minDue.Valid || minDue.Int64 <= 0 {
		if r.timer != nil {
			r.timer.Stop()
			r.timer = nil
		}
		r.nextDue = 0
		return
	}
	due := minDue.Int64
	if r.timer != nil && r.nextDue > 0 && r.nextDue <= due {
		return
	}
	if r.timer != nil {
		r.timer.Stop()
	}
	wait := time.Duration(max(int64(5), due-time.Now().UnixMilli())) * time.Millisecond
	r.nextDue = due
	r.timer = time.AfterFunc(wait, func() {
		r.sweepDue()
	})
}

func (r *OwnerReminderScheduler) sweepDue() {
	if r == nil || r.store == nil || r.store.DB == nil {
		return
	}
	r.mu.Lock()
	if r.closed {
		r.mu.Unlock()
		return
	}
	r.nextDue = 0
	r.timer = nil
	r.mu.Unlock()

	now := time.Now().UnixMilli()
	// Coalesce any items due within the next 250ms into the same anti-storm sweep.
	horizon := now + 250
	rows, err := r.store.DB.Query(`
SELECT key, kind, target_id, actor, title, body, created_at, due_at
FROM owner_reminders
WHERE fired_at=0 AND cancelled_at=0 AND due_at<=?
ORDER BY due_at ASC LIMIT 64`, horizon)
	if err != nil {
		return
	}
	var dueItems []OwnerReminderItem
	for rows.Next() {
		var it OwnerReminderItem
		if rows.Scan(&it.Key, &it.Kind, &it.TargetID, &it.Actor, &it.Title, &it.Body, &it.CreatedAt, &it.DueAt) == nil {
			dueItems = append(dueItems, it)
		}
	}
	rows.Close()

	var toFire []OwnerReminderItem
	for _, it := range dueItems {
		if !r.isStillUnhandled(it, now) {
			_, _ = r.store.DB.Exec(`UPDATE owner_reminders SET cancelled_at=? WHERE key=? AND fired_at=0 AND cancelled_at=0`, now, it.Key)
			continue
		}
		res, uErr := r.store.DB.Exec(`UPDATE owner_reminders SET fired_at=? WHERE key=? AND fired_at=0 AND cancelled_at=0`, now, it.Key)
		if uErr != nil {
			continue
		}
		if n, _ := res.RowsAffected(); n == 1 {
			toFire = append(toFire, it)
		}
	}

	if len(toFire) > 0 {
		if fn := getOwnerReminderDispatcher(); fn != nil {
			fn(r.store, toFire)
		}
	}
	r.rearm()
}

func (r *OwnerReminderScheduler) isStillUnhandled(it OwnerReminderItem, now int64) bool {
	switch it.Kind {
	case "owner_note":
		var state string
		var ackReq int
		var expiresAt int64
		err := r.store.DB.QueryRow(`SELECT COALESCE(state,""), COALESCE(ack_required,0), COALESCE(expires_at,0) FROM collab_messages WHERE id=? AND to_actor="owner"`, it.TargetID).Scan(&state, &ackReq, &expiresAt)
		if err != nil {
			return false
		}
		if expiresAt > 0 && expiresAt <= now {
			return false
		}
		if ackReq == 0 || state == "acknowledged" || state == "replied" || state == "withdrawn" || state == "expired" {
			return false
		}
		return true
	case "owner_question":
		var state, repliedBy string
		var expiresAt int64
		err := r.store.DB.QueryRow(`SELECT COALESCE(state,""), COALESCE(replied_by_id,""), COALESCE(expires_at,0) FROM collab_messages WHERE id=? AND to_actor="owner"`, it.TargetID).Scan(&state, &repliedBy, &expiresAt)
		if err != nil {
			return false
		}
		if expiresAt > 0 && expiresAt <= now {
			return false
		}
		if repliedBy != "" || state == "replied" || state == "withdrawn" || state == "expired" {
			return false
		}
		return true
	case "human_ask":
		var jobState string
		var expiresAt, answeredAt int64
		err := r.store.DB.QueryRow(`
SELECT COALESCE(j.state,''), COALESCE(a.expires_at,0), COALESCE(a.answered_at,0)
FROM mcp_jobs j JOIN human_asks a ON a.job_id = j.id
WHERE j.id=?`, it.TargetID).Scan(&jobState, &expiresAt, &answeredAt)
		if err != nil {
			return false
		}
		if jobState != StateWaitingForHuman || answeredAt > 0 {
			return false
		}
		if expiresAt > 0 && expiresAt <= now {
			return false
		}
		return true
	default:
		return false
	}
}

func (s *Store) ScheduleCollabOwnerMessage(m CollabMessage) {
	if s == nil || s.OwnerReminders == nil || m.ToActor != "owner" || m.ID == "" {
		return
	}
	who := strings.TrimSpace(m.FromWorker)
	if who == "" {
		who = strings.TrimSpace(m.FromActor)
	}
	if who == "" {
		who = "AI"
	}
	remKind := "owner_note"
	title := fmt.Sprintf("Magterm · 「%s」的留言 5 分钟未签收", who)
	if m.Kind == "question" || m.Kind == "review" || m.Kind == "task" {
		remKind = "owner_question"
		title = fmt.Sprintf("Magterm · 「%s」的提问 5 分钟未回复", who)
	}
	now := m.CreatedAt
	if now <= 0 {
		now = time.Now().UnixMilli()
	}
	due := now + s.OwnerReminders.DelayMs()
	if m.ExpiresAt > 0 && due >= m.ExpiresAt {
		return
	}
	body := strings.TrimSpace(m.Body)
	if len([]rune(body)) > 240 {
		rs := []rune(body)
		body = string(rs[:240]) + "…"
	}
	_, _ = s.DB.Exec(`INSERT OR IGNORE INTO owner_reminders(key,kind,target_id,actor,title,body,created_at,due_at) VALUES(?,?,?,?,?,?,?,?)`,
		"msg:"+m.ID, remKind, m.ID, who, title, body, now, due)
	s.OwnerReminders.rearm()
}

func (s *Store) CancelOwnerMessageReminders(ids []string, onlyNote bool) {
	if s == nil || s.OwnerReminders == nil || len(ids) == 0 {
		return
	}
	now := time.Now().UnixMilli()
	for _, id := range ids {
		id = strings.TrimSpace(id)
		if id == "" {
			continue
		}
		if onlyNote {
			_, _ = s.DB.Exec(`UPDATE owner_reminders SET cancelled_at=? WHERE key=? AND kind="owner_note" AND fired_at=0 AND cancelled_at=0`, now, "msg:"+id)
		} else {
			_, _ = s.DB.Exec(`UPDATE owner_reminders SET cancelled_at=? WHERE key=? AND fired_at=0 AND cancelled_at=0`, now, "msg:"+id)
		}
	}
	s.OwnerReminders.rearm()
}

func (s *Store) ScheduleHumanAskReminder(rec HumanAskRecord) {
	if s == nil || s.OwnerReminders == nil || rec.JobID == "" {
		return
	}
	now := rec.CreatedAt
	if now <= 0 {
		now = time.Now().UnixMilli()
	}
	due := now + s.OwnerReminders.DelayMs()
	if rec.ExpiresAt > 0 && due >= rec.ExpiresAt {
		return
	}
	who := strings.TrimSpace(rec.Actor)
	if who == "" {
		who = "AI"
	}
	title := fmt.Sprintf("Magterm · 「%s」的阻塞协助已等待 5 分钟", who)
	body := strings.TrimSpace(rec.Prompt)
	if len([]rune(body)) > 240 {
		rs := []rune(body)
		body = string(rs[:240]) + "…"
	}
	_, _ = s.DB.Exec(`INSERT OR IGNORE INTO owner_reminders(key,kind,target_id,actor,title,body,created_at,due_at) VALUES(?,?,?,?,?,?,?,?)`,
		"ask:"+rec.JobID, "human_ask", rec.JobID, who, title, body, now, due)
	s.OwnerReminders.rearm()
}

func (s *Store) CancelHumanAskReminders(jobIDs []string) {
	if s == nil || s.OwnerReminders == nil || len(jobIDs) == 0 {
		return
	}
	now := time.Now().UnixMilli()
	for _, id := range jobIDs {
		id = strings.TrimSpace(id)
		if id == "" {
			continue
		}
		_, _ = s.DB.Exec(`UPDATE owner_reminders SET cancelled_at=? WHERE key=? AND fired_at=0 AND cancelled_at=0`, now, "ask:"+id)
	}
	s.OwnerReminders.rearm()
}
