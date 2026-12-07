package engine

import (
	"database/sql"
	"errors"
	"slices"
	"strconv"
	"strings"
	"time"
)

const (
	collabTaskCacheCap     = 2048
	collabWorkerBgTrackCap = 64
)

// BindTaskWorker records initial task ownership for a conversation worker and
// updates in-memory execution state. Existing bindings owned by another worker
// are never overwritten.
func (s *Store) BindTaskWorker(taskID, workerID string, running bool, cwd string) {
	_ = s.BindTaskWorkerErr(taskID, workerID, running, cwd)
}

// RefreshTaskWorker updates execution state for an already-bound task without
// creating a new binding or adopting historical unbound tasks.
func (s *Store) RefreshTaskWorker(taskID, workerID string, running bool, cwd string) {
	_ = s.RefreshTaskWorkerErr(taskID, workerID, running, cwd)
}

func (s *Store) BindTaskWorkerErr(taskID, workerID string, running bool, cwd string) error {
	taskID = strings.TrimSpace(taskID)
	workerID = strings.TrimSpace(workerID)
	if s == nil || s.DB == nil || workerID == "" || taskID == "" {
		return nil
	}
	s.Collab.taskMu.Lock()
	defer s.Collab.taskMu.Unlock()

	if _, err := s.DB.Exec(
		`INSERT OR IGNORE INTO collab_task_bindings(task_id,worker_id,created_at) VALUES(?,?,?)`,
		taskID, workerID, time.Now().UnixMilli(),
	); err != nil {
		return err
	}
	return s.verifyAndApplyTaskStateLocked(taskID, workerID, running, cwd)
}

func (s *Store) RefreshTaskWorkerErr(taskID, workerID string, running bool, cwd string) error {
	taskID = strings.TrimSpace(taskID)
	workerID = strings.TrimSpace(workerID)
	if s == nil || s.DB == nil || workerID == "" || taskID == "" {
		return nil
	}
	s.Collab.taskMu.Lock()
	defer s.Collab.taskMu.Unlock()

	return s.verifyAndApplyTaskStateLocked(taskID, workerID, running, cwd)
}

func (s *Store) verifyAndApplyTaskStateLocked(taskID, workerID string, running bool, cwd string) error {
	var bound string
	err := s.DB.QueryRow(`SELECT worker_id FROM collab_task_bindings WHERE task_id=?`, taskID).Scan(&bound)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if bound != workerID {
		return nil
	}

	var toSave *CollabWorker
	s.Collab.mu.Lock()
	s.Collab.initLocked()
	s.Collab.rememberTaskBindingLocked(taskID, workerID)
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
			s.Collab.rememberBgTrackedLocked(workerID, taskID)
		} else {
			s.Collab.removeBgTrackedLocked(workerID, taskID)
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
	return nil
}

// rememberTaskBindingLocked maintains a deterministic FIFO bounded map of
// taskID -> workerID without random Go map eviction.
func (r *CollabRuntime) rememberTaskBindingLocked(taskID, workerID string) {
	if taskID == "" {
		return
	}
	if _, exists := r.byTask[taskID]; !exists {
		for len(r.byTask) >= collabTaskCacheCap && len(r.taskOrder) > 0 {
			oldest := r.taskOrder[0]
			r.taskOrder = r.taskOrder[1:]
			delete(r.byTask, oldest)
		}
		r.taskOrder = append(r.taskOrder, taskID)
	}
	r.byTask[taskID] = workerID
}

// rememberBgTrackedLocked maintains a deterministic FIFO bounded set of
// active background jobs per worker without random Go map eviction.
func (r *CollabRuntime) rememberBgTrackedLocked(workerID, taskID string) {
	tracked := r.bgTracked[workerID]
	if tracked == nil {
		tracked = map[string]struct{}{}
		r.bgTracked[workerID] = tracked
	}
	if _, exists := tracked[taskID]; exists {
		return
	}
	order := r.bgOrder[workerID]
	for len(tracked) >= collabWorkerBgTrackCap && len(order) > 0 {
		oldest := order[0]
		order = order[1:]
		delete(tracked, oldest)
	}
	tracked[taskID] = struct{}{}
	r.bgOrder[workerID] = append(order, taskID)
}

func (r *CollabRuntime) removeBgTrackedLocked(workerID, taskID string) {
	tracked := r.bgTracked[workerID]
	if tracked == nil {
		return
	}
	delete(tracked, taskID)
	if order := r.bgOrder[workerID]; len(order) > 0 {
		r.bgOrder[workerID] = slices.DeleteFunc(order, func(id string) bool { return id == taskID })
	}
	if len(tracked) == 0 {
		delete(r.bgTracked, workerID)
		delete(r.bgOrder, workerID)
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
	s.Collab.removeBgTrackedLocked(workerID, taskID)
}

// TaskWorkers resolves durable worker ownership (worker_id) for a batch of task IDs.
func (s *Store) TaskWorkers(taskIDs []string) map[string]string {
	out := make(map[string]string, len(taskIDs))
	if s == nil || len(taskIDs) == 0 {
		return out
	}
	var missing []string
	s.Collab.mu.Lock()
	for _, raw := range taskIDs {
		id := strings.TrimSpace(raw)
		if id == "" {
			continue
		}
		if _, seen := out[id]; seen {
			continue
		}
		if wid := s.Collab.byTask[id]; wid != "" {
			out[id] = wid
		} else {
			out[id] = ""
			missing = append(missing, id)
		}
	}
	s.Collab.mu.Unlock()
	for k, v := range out {
		if v == "" {
			delete(out, k)
		}
	}
	if s.DB == nil || len(missing) == 0 {
		return out
	}
	for start := 0; start < len(missing); start += 100 {
		chunk := missing[start:min(start+100, len(missing))]
		placeholders := strings.TrimSuffix(strings.Repeat("?,", len(chunk)), ",")
		args := make([]any, len(chunk))
		for i, id := range chunk {
			args[i] = id
		}
		rows, err := s.DB.Query(`SELECT task_id, worker_id FROM collab_task_bindings WHERE task_id IN (`+placeholders+`)`, args...)
		if err != nil {
			continue
		}
		for rows.Next() {
			var tid, wid string
			if rows.Scan(&tid, &wid) == nil && wid != "" {
				out[tid] = wid
			}
		}
		rows.Close()
	}
	return out
}

// WorkerPlayerLabels maps each known worker_id to its human-facing badge title.
func (s *Store) WorkerPlayerLabels() map[string]string {
	out := map[string]string{}
	if s == nil {
		return out
	}
	s.Collab.mu.Lock()
	s.Collab.initLocked()
	for id, w := range s.Collab.workers {
		if w == nil {
			continue
		}
		client := strings.TrimSpace(w.ActorLabel)
		if client == "" {
			client = w.Actor
		}
		badge := id
		if client != "" && w.Slot > 0 {
			badge = client + " #" + strconv.Itoa(w.Slot)
		}
		eng := strings.TrimSpace(w.EngineerName)
		alias := strings.TrimSpace(w.OwnerAlias)
		switch {
		case eng != "" && alias != "" && !strings.EqualFold(eng, alias):
			out[id] = eng + " · " + alias + " (" + badge + ")"
		case eng != "":
			out[id] = eng + " · " + badge
		case alias != "":
			out[id] = alias + " (" + badge + ")"
		default:
			out[id] = badge
		}
	}
	s.Collab.mu.Unlock()
	return out
}

// RecordTaskCallMeta persists optional caller-supplied task title, completion
// criteria and wait budget alongside an already-bound task so worker call cards
// retain full parameter headers across gateway restarts without altering Spec
// idempotency fingerprints.
func (s *Store) RecordTaskCallMeta(taskID, workerID, taskTitle, doneCriteria string, yieldMs *int) {
	taskID = strings.TrimSpace(taskID)
	workerID = strings.TrimSpace(workerID)
	if s == nil || s.DB == nil || taskID == "" || workerID == "" {
		return
	}
	taskTitle, _ = tracePreview(strings.TrimSpace(taskTitle), 2048)
	doneCriteria, _ = tracePreview(strings.TrimSpace(doneCriteria), 2048)
	var ym int64
	if yieldMs != nil && *yieldMs > 0 {
		ym = int64(*yieldMs)
	}
	if taskTitle == "" && doneCriteria == "" && ym == 0 {
		return
	}
	s.Collab.taskMu.Lock()
	defer s.Collab.taskMu.Unlock()
	_, _ = s.DB.Exec(
		`UPDATE collab_task_bindings
		 SET task_title = CASE WHEN ? <> '' THEN ? ELSE task_title END,
		     done_criteria = CASE WHEN ? <> '' THEN ? ELSE done_criteria END,
		     yield_ms = CASE WHEN ? > 0 THEN ? ELSE yield_ms END
		 WHERE task_id = ? AND worker_id = ?`,
		taskTitle, taskTitle, doneCriteria, doneCriteria, ym, ym, taskID, workerID,
	)
}
