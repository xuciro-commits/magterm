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
func (s *Store) CompleteWorkerTask(p Principal, workerID, summary string) (CollabWorker, error) {
	workerID = strings.TrimSpace(workerID)
	if workerID == "" {
		return CollabWorker{}, ErrNotFound
	}
	now := time.Now().UnixMilli()
	sum := truncateCollabLine(summary, 80)
	if sum == "" {
		sum = "已完成当前任务"
	}

	s.SetCollabListenIntent(workerID, false)

	s.Collab.mu.Lock()
	s.Collab.initLocked()
	w, ok := s.Collab.workers[workerID]
	if !ok || w.DismissedAt > 0 {
		s.Collab.mu.Unlock()
		return CollabWorker{}, ErrNotFound
	}
	if !p.Admin && (p.Delegated || w.Actor != p.Name) {
		s.Collab.mu.Unlock()
		return CollabWorker{}, ErrDenied
	}
	w.DoneAt = now
	w.DoneSummary = sum
	w.Claims = nil
	w.OnboardReminds = 0
	if w.ActiveJob == "" {
		w.State = "idle"
	}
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

// CheckUnonboardedGate enforces deterministic post-3-reminder boundaries:
// (1) proactive peer collab/send (to != owner) requires task/checkin first;
// (2) touching explicitly claimed peer paths (Claims) after ignoring 3 reminders
//
//	requires task/checkin first, without heuristically blocking ordinary solo shell work.
func (s *Store) CheckUnonboardedGate(worker CollabWorker, isPeerSend bool, command string) error {
	if s == nil || worker.ID == "" {
		return nil
	}
	now := time.Now().UnixMilli()
	s.Collab.mu.Lock()
	s.Collab.initLocked()
	w := s.Collab.workers[worker.ID]
	if w == nil || w.DismissedAt > 0 || isWorkerOnboarded(w) || w.OnboardReminds < CollabMaxOnboardReminders {
		s.Collab.mu.Unlock()
		return nil
	}
	h := w.ConvHandle
	idKind := w.IdentityKind
	if isPeerSend {
		s.Collab.mu.Unlock()
		if idKind != "native" && h != "" {
			return WithEffect(fmt.Errorf(`硬门禁拦截：你已连续 %d 次未登记任务身份，禁止向同伴发起跨会话消息；请先调用 exec(capability="collab", operation="checkin", arguments={"handle":%q, "role":"一句话说明你在干什么"}) 或在 exec 中传 task="..." 完成入职`, CollabMaxOnboardReminders, h), EffectNone)
		}
		return WithEffect(fmt.Errorf(`硬门禁拦截：你已连续 %d 次未登记任务身份，禁止向同伴发起跨会话消息；请先调用 exec(capability="collab", operation="checkin", arguments={"role":"一句话说明你在干什么"}) 或在 exec 中传 task="..." 完成入职`, CollabMaxOnboardReminders), EffectNone)
	}
	cmd := strings.TrimSpace(command)
	if cmd == "" {
		s.Collab.mu.Unlock()
		return nil
	}
	var hitPeer, hitClaim string
	for _, other := range s.Collab.workers {
		if other.ID == w.ID || other.DismissedAt > 0 || other.DoneAt > 0 || !isWorkerOnboarded(other) {
			continue
		}
		if now-other.LastSeenAt > CollabRadarActiveWindow.Milliseconds() || !s.Collab.isConnOnlineLocked(other.Actor, other.BoundConnID, other.LastSeenAt, now) {
			continue
		}
		for _, cl := range other.Claims {
			if cl != "" && strings.Contains(cmd, cl) {
				hitPeer = other.ID
				if r := firstRoleOrAlias(*other); r != "" {
					hitPeer += "(" + r + ")"
				}
				hitClaim = cl
				break
			}
		}
		if hitClaim != "" {
			break
		}
	}
	s.Collab.mu.Unlock()
	if hitClaim == "" {
		return nil
	}
	if idKind != "native" && h != "" {
		return WithEffect(fmt.Errorf(`硬门禁拦截：命令涉及在岗同伴 %s 声明负责的路径 %q，且你已连续 %d 次未登记任务；请在本条 exec 补传 {"task":"一句话说明你在干什么","handle":%q}（或先调 collab/checkin）后再操作`, hitPeer, hitClaim, CollabMaxOnboardReminders, h), EffectNone)
	}
	return WithEffect(fmt.Errorf(`硬门禁拦截：命令涉及在岗同伴 %s 声明负责的路径 %q，且你已连续 %d 次未登记任务；请在本条 exec 补传 task="一句话说明你在干什么"（或先调 collab/checkin）后再操作`, hitPeer, hitClaim, CollabMaxOnboardReminders), EffectNone)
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
