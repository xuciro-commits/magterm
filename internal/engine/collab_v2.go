package engine

import (
	"errors"
	"fmt"
	"regexp"
	"strings"
	"sync"
	"time"
)

// Transport availability is not model liveness. No polling or fake work is
// needed to keep a conversation in the room.
func (s *Store) BeginCollabInvocation(id string) func() {
	if id == "" {
		return func() {}
	}
	s.Collab.mu.Lock()
	s.Collab.initLocked()
	s.Collab.inflight[id]++
	s.Collab.bumpBoardLocked()
	s.Collab.mu.Unlock()
	var once sync.Once
	return func() {
		once.Do(func() {
			s.Collab.mu.Lock()
			defer s.Collab.mu.Unlock()
			if s.Collab.inflight[id] > 1 {
				s.Collab.inflight[id]--
			} else {
				delete(s.Collab.inflight, id)
			}
			s.Collab.bumpBoardLocked()
		})
	}
}

func (s *Store) collabDeliveryOpportunity(actor, worker, cwd, exclude string) string {
	s.Collab.mu.Lock()
	defer s.Collab.mu.Unlock()
	for _, w := range s.Collab.workers {
		if w.DismissedAt > 0 || w.ID == exclude {
			continue
		}
		matches := worker != "" && w.ID == worker || worker == "" && actor != "*" && w.Actor == actor || worker == "" && actor == "*" && (cwd == "" || cwd == w.Cwd)
		if matches && s.Collab.inflight[w.ID] > 0 {
			return "inflight_opportunity"
		}
	}
	return "dormant_queued"
}

// Progress uses durable execution evidence, not a model-supplied boolean.
// A distinct terminal job, advancing session command sequence, or new stream
// cursor can count once. Replayed polls cannot manufacture progress.
func (s *Store) RecordCollabProgress(p Principal, worker, task string, cursor int64, terminal bool) {
	if worker == "" || task == "" || p.Admin || p.Delegated {
		return
	}
	j, err := s.Job(p, task)
	if err != nil {
		return
	}
	var bound string
	if s.DB.QueryRow("SELECT worker_id FROM collab_task_bindings WHERE task_id=?", task).Scan(&bound) != nil || bound != worker {
		return
	}
	// Observable execution progress is not semantic proof of business progress.
	// Ignore obvious no-op commands. Do not use tool timestamps or poll frequency.
	if !j.Persistent && len(j.Spec.Argv) == 0 {
		cmd := strings.TrimSpace(j.Spec.Command)
		if cmd == "true" || cmd == ":" || cmd == "exit 0" {
			return
		}
	}
	tx, err := s.DB.Begin()
	if err != nil {
		return
	}
	defer tx.Rollback()
	changed := false
	advance := func(kind string, value int64) error {
		if value <= 0 {
			return nil
		}
		res, err := tx.Exec(`INSERT INTO collab_progress(worker_id,task_id,kind,value) VALUES(?,?,?,?)
  ON CONFLICT(worker_id,task_id,kind) DO UPDATE SET value=excluded.value WHERE excluded.value>collab_progress.value`, worker, task, kind, value)
		if err != nil {
			return err
		}
		n, err := res.RowsAffected()
		if n > 0 {
			changed = true
		}
		return err
	}
	if !j.Persistent && !j.Active() {
		// A completed job has one terminal evidence event. Reading its old output later does not count again.
		cursor = 0
		if j.State != "succeeded" {
			return
		}
		if advance("terminal", 1) != nil {
			return
		}
	}
	if j.Persistent && j.CmdSeq > 0 && terminal {
		if advance("command", j.CmdSeq) != nil {
			return
		}
	}
	if advance("cursor", cursor) != nil || !changed {
		return
	}
	if _, err = tx.Exec("UPDATE collab_progress_clock SET epoch=epoch+1 WHERE id=1"); err != nil {
		return
	}
	if _, err = tx.Exec(`INSERT INTO collab_progress_epochs(worker_id,epoch) SELECT ?,epoch FROM collab_progress_clock WHERE id=1
 ON CONFLICT(worker_id) DO UPDATE SET epoch=excluded.epoch`, worker); err != nil {
		return
	}
	_ = tx.Commit()

}

type CollabHostLocator struct {
	Kind     string `json:"host_kind"`
	Locator  string `json:"host_locator,omitempty"`
	Verified bool   `json:"locator_verified"`
}

var chatGPTLocator = regexp.MustCompile(`^https://chatgpt\.com/c/[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)
var cliSessionLocator = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)
var geminiAXLocator = regexp.MustCompile(`^sidebar\.conversation\.c_[0-9a-fA-F]{16}$`)

func validHostLocator(kind, locator string) bool {
	switch kind {
	case "chatgpt-web":
		return chatGPTLocator.MatchString(locator)
	case "gemini-macos":
		return geminiAXLocator.MatchString(locator)
	case "codex-cli", "claude-cli", "gemini-cli":
		return cliSessionLocator.MatchString(locator)
	default:
		return false
	}
}

// A self-declared locator is just a proposal. Only an owner-confirmed binding
// can become verified; renaming or reconnecting never grants authority.
func (s *Store) SetCollabLocator(p Principal, worker, kind, locator string, verify bool) (CollabHostLocator, error) {
	kind, locator = strings.TrimSpace(kind), strings.TrimSpace(locator)
	if !validHostLocator(kind, locator) {
		return CollabHostLocator{}, WithEffect(errors.New("不支持或无效的宿主会话定位符"), EffectNone)
	}
	s.Collab.sendMu.Lock()
	defer s.Collab.sendMu.Unlock()
	s.Collab.mu.Lock()
	w := s.Collab.workers[worker]
	validIdentity := w != nil && (w.IdentityKind != "connection" || w.HandleConfirmed)
	validOwner := w != nil && w.DismissedAt == 0 && !p.Delegated && (p.Admin || w.Actor == p.Name && p.AllowsCollab())
	s.Collab.mu.Unlock()
	if !validOwner {
		return CollabHostLocator{}, ErrDenied
	}
	if verify && (!p.Admin || p.Delegated) {
		return CollabHostLocator{}, ErrDenied
	}
	if !validIdentity {
		return CollabHostLocator{}, WithEffect(errors.New("需先确认逻辑会话身份，不能将定位符绑定到临时连接"), EffectNone)
	}
	// Serialize against a duplicate verified locator; one binding per live worker.
	var other string
	err := s.DB.QueryRow("SELECT l.worker_id FROM collab_locators l JOIN collab_workers w ON w.id=l.worker_id WHERE l.host_kind=? AND l.host_locator=? AND l.verified=1 AND l.worker_id<>?", kind, locator, worker).Scan(&other)
	if err == nil {
		return CollabHostLocator{}, WithEffect(fmt.Errorf("定位符已绑定工位 %s", other), EffectNone)
	}
	// A peer may not replace an owner-verified locator.
	res, err := s.DB.Exec(`INSERT INTO collab_locators(worker_id,host_kind,host_locator,verified) VALUES(?,?,?,?)
 ON CONFLICT(worker_id) DO UPDATE SET host_kind=excluded.host_kind,host_locator=excluded.host_locator,verified=excluded.verified WHERE collab_locators.verified=0 OR ?=1`, worker, kind, locator, verify, p.Admin && !p.Delegated)
	if err != nil {
		return CollabHostLocator{}, err
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		var prior CollabHostLocator
		err = s.DB.QueryRow("SELECT host_kind,host_locator,verified FROM collab_locators WHERE worker_id=?", worker).Scan(&prior.Kind, &prior.Locator, &prior.Verified)
		if err != nil {
			return prior, err
		}
		if prior.Kind == kind && prior.Locator == locator {
			return prior, nil
		}
		return CollabHostLocator{}, WithEffect(errors.New("已确认定位符只能由主人修改"), EffectNone)
	}
	s.collabLifecycleChanged()
	return CollabHostLocator{kind, locator, verify}, nil
}

type CollabWakeRequest struct {
	MessageID string `json:"message_id"`
	Worker    string `json:"worker"`
	State     string `json:"state"`
	New       bool   `json:"new_request"`
}

// A wake is a bounded, deduplicated request for an existing pending message.
// It never claims the message, starts an unrelated chat or grants a model
// permission to inject arbitrary text into another host. Without an installed
// verified/authorized host adapter, notify the owner instead.
func (s *Store) RequestCollabWake(p Principal, self, worker, message string) (CollabWakeRequest, error) {
	if worker == "" || message == "" || p.Delegated || (!p.Admin && !p.AllowsCollab()) {
		return CollabWakeRequest{}, ErrDenied
	}
	s.Collab.sendMu.Lock()
	defer s.Collab.sendMu.Unlock()
	now := time.Now().UnixMilli()
	var fromActor, fromWorker, toWorker, state string
	var exp int64
	var needsAck bool
	if err := s.DB.QueryRow("SELECT from_actor,from_worker,to_worker,state,expires_at,ack_required FROM collab_messages WHERE id=?", message).Scan(&fromActor, &fromWorker, &toWorker, &state, &exp, &needsAck); err != nil {
		return CollabWakeRequest{}, ErrNotFound
	}
	if toWorker != worker || (!p.Admin && (self == "" || self != fromWorker || p.Name != fromActor)) {
		return CollabWakeRequest{}, ErrDenied
	}
	if exp <= now || state == "expired" || state == "acknowledged" || state == "replied" || state == "delivered" && !needsAck {
		return CollabWakeRequest{MessageID: message, Worker: worker, State: "not_pending"}, nil
	}
	s.Collab.mu.Lock()
	w := s.Collab.workers[worker]
	valid := w != nil && w.DismissedAt == 0
	targetActor := ""
	if valid {
		targetActor = w.Actor
	}
	s.Collab.mu.Unlock()
	if !valid {
		return CollabWakeRequest{}, ErrNotFound
	}
	if !p.Admin && !s.actorAllowsCollab(targetActor) {
		return CollabWakeRequest{}, ErrDenied
	}
	if state == "queued" && s.notifyCollabTarget("", worker, "", "") > 0 {
		return CollabWakeRequest{MessageID: message, Worker: worker, State: "woke_waiter"}, nil
	}
	if s.collabDeliveryOpportunity("", worker, "", "") == "inflight_opportunity" {
		return CollabWakeRequest{MessageID: message, Worker: worker, State: "inflight_opportunity"}, nil
	}
	// Persist every requested message independently. A previous manual
	// notification suppresses duplicate notices, never creation of a new row.
	var outstanding int
	if err := s.DB.QueryRow(`SELECT COUNT(*) FROM collab_wake_requests r JOIN collab_messages m ON m.id=r.message_id WHERE r.worker_id=? AND m.expires_at>? AND (m.state IN ('queued','inflight') OR m.state='delivered' AND m.ack_required=1)`, worker, now).Scan(&outstanding); err != nil {
		return CollabWakeRequest{}, err
	}
	res, err := s.DB.Exec("INSERT OR IGNORE INTO collab_wake_requests(message_id,worker_id,requested_at,updated_at) VALUES(?,?,?,?)", message, worker, now, now)
	if err != nil {
		return CollabWakeRequest{}, err
	}
	n, _ := res.RowsAffected()

	s.Collab.mu.Lock()
	s.Collab.bumpBoardLocked()
	s.Collab.mu.Unlock()
	return CollabWakeRequest{MessageID: message, Worker: worker, State: "manual_notified", New: n > 0 && outstanding == 0}, nil
}
