package engine

import (
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"
)

const (
	CollabWorkingWindow       = 90 * time.Second
	CollabDoneArchiveWindow   = 10 * time.Minute
	CollabMaxOnboardReminders = 3
)

func (s *Store) NextCollabCausalSeq() uint64 {
	if s == nil {
		return 0
	}
	return s.Collab.causalSeq.Add(1)
}

func isWorkerOnboarded(w *CollabWorker) bool {
	if w == nil {
		return false
	}
	return strings.TrimSpace(w.Role) != "" || strings.TrimSpace(w.OwnerAlias) != ""
}

func (r *CollabRuntime) computeWorkerLifecycleLocked(w *CollabWorker, activeWaiter bool, inflight int, now int64) (string, string) {
	executing := w.State == "running" && w.ActiveJob != ""
	connOnline := r.isConnOnlineLocked(w.Actor, w.BoundConnID, w.LastSeenAt, now)
	if !connOnline && !executing && !activeWaiter && inflight == 0 {
		return "disconnected", "连接已断开"
	}
	if w.DoneAt > 0 && !executing && !activeWaiter && inflight == 0 {
		if strings.TrimSpace(w.DoneSummary) != "" {
			return "done", "已交班：" + w.DoneSummary
		}
		return "done", "已完成当前任务"
	}
	if !isWorkerOnboarded(w) {
		if w.OnboardReminds >= CollabMaxOnboardReminders {
			return "onboarding", "独行未登记（已提醒 3/3）"
		}
		return "onboarding", fmt.Sprintf("待登记任务（已提醒 %d/%d）", w.OnboardReminds, CollabMaxOnboardReminders)
	}
	if executing || activeWaiter || inflight > 0 || now-w.LastSeenAt < CollabWorkingWindow.Milliseconds() {
		switch {
		case executing && activeWaiter:
			return "working", "正在执行命令并监听回信"
		case executing:
			if strings.TrimSpace(w.LastCommand) != "" {
				return "working", "正在执行：" + truncateCollabLine(w.LastCommand, 36)
			}
			return "working", "正在执行命令"
		case activeWaiter:
			return "working", "监听等待回信"
		case inflight > 0:
			return "working", "工具调用中"
		default:
			return "working", "刚刚活跃"
		}
	}
	return "standby", "在岗待命"
}

func isWorkerArchived(w CollabWorker, now int64) bool {
	if w.QueuedCount > 0 || w.PendingAckCount > 0 || w.WakePending || w.Executing || w.ActiveWaiter || w.InFlight > 0 {
		return false
	}
	if w.Lifecycle == "disconnected" {
		return true
	}
	if w.Lifecycle == "done" && w.DoneAt > 0 && now-w.DoneAt >= CollabDoneArchiveWindow.Milliseconds() {
		return true
	}
	return false
}

// AutoAckPriorDelivered records causal transport receipt (clearing ack_required
// while keeping state='delivered' distinct from explicit 'acknowledged') for
// messages whose delivery finished strictly before this tool call started
// (delivered_seq < callStartSeq). Parallel calls started before delivery
// completed never satisfy delivered_seq < callStartSeq.
func (s *Store) AutoAckPriorDelivered(worker CollabWorker, callStartSeq uint64) int {
	if s == nil || s.DB == nil || worker.ID == "" || callStartSeq == 0 {
		return 0
	}
	now := time.Now().UnixMilli()
	res, err := s.DB.Exec(`UPDATE collab_messages
		SET ack_required=0
		WHERE delivered_worker=? AND state='delivered' AND ack_required=1
		AND delivered_seq > 0 AND delivered_seq < ? AND expires_at > ?`,
		worker.ID, callStartSeq, now)
	if err != nil {
		return 0
	}
	n, _ := res.RowsAffected()
	if n > 0 {
		s.Collab.mu.Lock()
		s.Collab.bumpBoardLocked()
		s.Collab.mu.Unlock()
	}
	return int(n)
}

// CompleteWorkerTask transitions a worker into the 'done' lifecycle state,
// records its handoff summary, releases file claims, and stops listen intent.
// It verifies caller authorization BEFORE any listener side effect, and refuses
// premature handoff while a non-persistent background job is still running.
func (s *Store) CompleteWorkerTask(p Principal, workerID, summary string) (CollabWorker, error) {
	workerID = strings.TrimSpace(workerID)
	if workerID == "" {
		return CollabWorker{}, ErrNotFound
	}
	if p.Delegated {
		return CollabWorker{}, ErrDenied
	}

	s.Collab.mu.Lock()
	s.Collab.initLocked()
	wCheck, ok := s.Collab.workers[workerID]
	if !ok || wCheck.DismissedAt > 0 {
		s.Collab.mu.Unlock()
		return CollabWorker{}, ErrNotFound
	}
	if !p.Admin && wCheck.Actor != p.Name {
		s.Collab.mu.Unlock()
		return CollabWorker{}, ErrDenied
	}
	s.Collab.mu.Unlock()

	if s.DB != nil {
		var runningJob string
		err := s.DB.QueryRow(`SELECT j.id FROM collab_task_bindings b JOIN jobs j ON j.id=b.task_id WHERE b.worker_id=? AND j.state IN ('starting','running') AND j.persistent=0 ORDER BY j.created DESC LIMIT 1`, workerID).Scan(&runningJob)
		if err == nil && runningJob != "" {
			return CollabWorker{}, WithEffect(fmt.Errorf("当前会话仍有运行中的后台任务 %s，请等待其完成或停止后再标记已完工（以免提前释放文件声明）", runningJob), EffectNone)
		}
	}

	// Stop dedicated listener only AFTER ownership and active-job checks pass.
	s.SetCollabListenIntent(workerID, false)

	now := time.Now().UnixMilli()
	sum := truncateCollabLine(summary, 80)
	if sum == "" {
		sum = "已完成当前任务"
	}

	s.Collab.mu.Lock()
	s.Collab.initLocked()
	w, ok := s.Collab.workers[workerID]
	if !ok || w.DismissedAt > 0 {
		s.Collab.mu.Unlock()
		return CollabWorker{}, ErrNotFound
	}
	if !p.Admin && w.Actor != p.Name {
		s.Collab.mu.Unlock()
		return CollabWorker{}, ErrDenied
	}
	w.DoneAt = now
	w.DoneSummary = sum
	w.Claims = nil
	w.ActiveJob = ""
	w.OnboardReminds = 0
	w.State = "idle"
	w.DisplayTitle = formatWorkerTitle(*w)
	w.Lifecycle, w.ActivityDetail = s.Collab.computeWorkerLifecycleLocked(w, false, s.Collab.inflight[w.ID], now)
	cp := *w
	s.Collab.bumpBoardLocked()
	s.Collab.mu.Unlock()

	s.saveCollabWorker(cp)
	_ = s.Audit(p.Name, "collab.worker.done", workerID)
	return cp, nil
}

// WithdrawCollabMessage recalls an undelivered ('queued') message sent by the
// caller (or by the owner), preventing misrouted messages from lingering as 待领取.
func (s *Store) WithdrawCollabMessage(p Principal, selfWorker, messageID string) (CollabMessage, error) {
	messageID = strings.TrimSpace(messageID)
	if messageID == "" {
		return CollabMessage{}, WithEffect(errors.New("请提供要撤回的 message_id（如 cm_...）"), EffectNone)
	}
	if p.Delegated {
		return CollabMessage{}, ErrDenied
	}
	isOwner := p.Admin && !p.Delegated
	s.Collab.sendMu.Lock()
	defer s.Collab.sendMu.Unlock()

	const cols = `id, thread_id, reply_to_id, replied_by_id, hop, from_kind, from_actor, from_worker, from_role,
		to_actor, to_worker, to_cwd, kind, body, created_at, expires_at, state, inflight_worker, delivered_worker, delivered_at, replied_at, acknowledged_at, ack_required`
	var m CollabMessage
	err := s.DB.QueryRow(`SELECT `+cols+` FROM collab_messages WHERE id=?`, messageID).Scan(
		&m.ID, &m.ThreadID, &m.ReplyToID, &m.RepliedByID, &m.Hop, &m.FromKind, &m.FromActor, &m.FromWorker, &m.FromRole,
		&m.ToActor, &m.ToWorker, &m.ToCwd, &m.Kind, &m.Body, &m.CreatedAt, &m.ExpiresAt,
		&m.State, &m.InflightWorker, &m.DeliveredWorker, &m.DeliveredAt, &m.RepliedAt, &m.AcknowledgedAt, &m.AckRequired,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return CollabMessage{}, ErrNotFound
	}
	if err != nil {
		return CollabMessage{}, err
	}
	if !isOwner {
		if m.FromKind != "peer" || m.FromActor != p.Name || (m.FromWorker != "" && m.FromWorker != strings.TrimSpace(selfWorker)) {
			return CollabMessage{}, WithEffect(errors.New("只能撤回当前会话自己发送的消息"), EffectNone)
		}
	}
	switch m.State {
	case "withdrawn":
		return m, nil
	case "inflight":
		return CollabMessage{}, WithEffect(errors.New("消息正在投递途中，暂无法撤回"), EffectNone)
	case "delivered", "acknowledged", "replied":
		return CollabMessage{}, WithEffect(errors.New("消息已投递给接收方，无法撤回"), EffectNone)
	case "expired":
		return CollabMessage{}, WithEffect(errors.New("消息已过期，无需撤回"), EffectNone)
	}
	now := time.Now().UnixMilli()
	res, err := s.DB.Exec(`UPDATE collab_messages SET state='withdrawn', ack_required=0 WHERE id=? AND state='queued'`, messageID)
	if err != nil {
		return CollabMessage{}, err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return CollabMessage{}, WithEffect(errors.New("消息状态已变化，无法撤回"), EffectNone)
	}
	_, _ = s.DB.Exec(`UPDATE collab_wake_requests SET lifecycle='expired', updated_at=? WHERE message_id=? AND lifecycle<>'confirmed'`, now, messageID)
	m.State = "withdrawn"
	m.AckRequired = false
	s.Collab.mu.Lock()
	s.Collab.bumpBoardLocked()
	s.Collab.mu.Unlock()
	_ = s.Audit(p.Name, "collab.withdraw", messageID)
	return m, nil
}

// NextOnboardingPrompt emits up to 3 concise fill-in-the-blank reminders for an
// un-onboarded worker, always including both top-level task=... and the
// schema-cache-proof capability="collab" checkin fallback.
func (s *Store) NextOnboardingPrompt(workerID string) (int, string) {
	if s == nil || workerID == "" {
		return 0, ""
	}
	var toSave *CollabWorker
	var n int
	var handle, identityKind string
	s.Collab.mu.Lock()
	s.Collab.initLocked()
	if w := s.Collab.workers[workerID]; w != nil && w.DismissedAt == 0 && !isWorkerOnboarded(w) && w.DoneAt == 0 && w.OnboardReminds < CollabMaxOnboardReminders {
		w.OnboardReminds++
		n = w.OnboardReminds
		handle = w.ConvHandle
		identityKind = w.IdentityKind
		cp := *w
		toSave = &cp
		s.Collab.bumpBoardLocked()
	}
	s.Collab.mu.Unlock()
	if toSave == nil {
		return 0, ""
	}
	s.saveCollabWorker(*toSave)
	if identityKind != "native" && handle != "" {
		return n, fmt.Sprintf(`入职提醒(%d/%d): 请在下一条 exec 补传 {"task":"一句话说明你在干什么","handle":%q}（或调 exec(capability="collab", operation="checkin", arguments={"handle":%q,"role":"你在干什么"})；收工传 {"done":"交班小结"}）`,
			n, CollabMaxOnboardReminders, handle, handle)
	}
	return n, fmt.Sprintf(`入职提醒(%d/%d): 请在下一条 exec 补传 {"task":"一句话说明你在干什么"}（或调 exec(capability="collab", operation="checkin", arguments={"role":"你在干什么"})；收工传 {"done":"交班小结"}）`,
		n, CollabMaxOnboardReminders)
}

func firstRoleOrAlias(w CollabWorker) string {
	if strings.TrimSpace(w.OwnerAlias) != "" {
		return strings.TrimSpace(w.OwnerAlias)
	}
	return strings.TrimSpace(w.Role)
}

// BackdateWorkerDoneForTest adjusts DoneAt for deterministic auto-archive folding tests.
func (s *Store) BackdateWorkerDoneForTest(workerID string, age time.Duration) {
	s.Collab.mu.Lock()
	s.Collab.initLocked()
	var toSave *CollabWorker
	if w, ok := s.Collab.workers[workerID]; ok {
		w.DoneAt = time.Now().Add(-age).UnixMilli()
		cp := *w
		toSave = &cp
	}
	s.Collab.mu.Unlock()
	if toSave != nil {
		s.saveCollabWorker(*toSave)
	}
}
