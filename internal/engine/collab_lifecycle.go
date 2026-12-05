package engine

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"
)

type CollabBudget struct {
	A            string `json:"a"`
	B            string `json:"b"`
	Rounds       int    `json:"rounds"`
	MessagesUsed int    `json:"messages_used"`
	WakesUsed    int    `json:"wakes_used"`
	ExpiresAt    int64  `json:"expires_at"`
	Generation   int64  `json:"generation"`
	TTLS         int    `json:"ttl_s"`
}

func collabPair(a, b string) (string, string) {
	if a > b {
		return b, a
	}
	return a, b
}

const collabBudgetColumns = "a,b,rounds,messages_used,wakes_used,expires_at,generation,ttl_s"

func scanCollabBudget(row interface{ Scan(...any) error }) (CollabBudget, error) {
	var b CollabBudget
	e := row.Scan(&b.A, &b.B, &b.Rounds, &b.MessagesUsed, &b.WakesUsed, &b.ExpiresAt, &b.Generation, &b.TTLS)
	return b, e
}
func (s *Store) SetCollabBudget(p Principal, a, b string, rounds, ttlS int) (CollabBudget, error) {
	if !p.Admin || p.Delegated {
		return CollabBudget{}, ErrDenied
	}
	a, b = collabPair(strings.TrimSpace(a), strings.TrimSpace(b))
	if a == "" || a == b || rounds < 0 || rounds > 100 || ttlS < 0 || ttlS > 86400 {
		return CollabBudget{}, WithEffect(errors.New("需要两个不同会话、0–100 轮、最多 24 小时"), EffectNone)
	}
	if ttlS == 0 {
		ttlS = 8 * 3600
	}
	s.Collab.sendMu.Lock()
	defer s.Collab.sendMu.Unlock()
	s.Collab.mu.Lock()
	valid := true
	for _, id := range []string{a, b} {
		w := s.Collab.workers[id]
		if w == nil || w.DismissedAt > 0 || w.IdentityKind == "connection" && !w.HandleConfirmed {
			valid = false
		}
	}
	s.Collab.mu.Unlock()
	if !valid {
		return CollabBudget{}, WithEffect(errors.New("协作额度需要已确认身份的工牌"), EffectNone)
	}
	now := time.Now().UnixMilli()
	tx, e := s.DB.Begin()
	if e != nil {
		return CollabBudget{}, e
	}
	defer tx.Rollback()
	prev, e := scanCollabBudget(tx.QueryRow("SELECT "+collabBudgetColumns+" FROM collab_budgets WHERE a=? AND b=?", a, b))
	if e != nil && !errors.Is(e, sql.ErrNoRows) {
		return CollabBudget{}, e
	}
	if e == nil && prev.Rounds == rounds && prev.TTLS == ttlS {
		return prev, nil
	}
	_, e = tx.Exec(`INSERT INTO collab_budgets(a,b,rounds,messages_used,wakes_used,expires_at,generation,ttl_s) VALUES(?,?,?,0,0,?,1,?)
 ON CONFLICT(a,b) DO UPDATE SET rounds=excluded.rounds,messages_used=0,wakes_used=0,expires_at=excluded.expires_at,ttl_s=excluded.ttl_s,generation=collab_budgets.generation+1`, a, b, rounds, now+int64(ttlS)*1000, ttlS)
	if e != nil {
		return CollabBudget{}, e
	}
	out, e := scanCollabBudget(tx.QueryRow("SELECT "+collabBudgetColumns+" FROM collab_budgets WHERE a=? AND b=?", a, b))
	if e != nil {
		return out, e
	}
	if e = tx.Commit(); e != nil {
		return out, e
	}
	s.collabLifecycleChanged()
	_ = s.Audit(p.Name, "collab.budget.set", a+" "+b)
	return out, nil
}

func (s *Store) RenewCollabBudget(p Principal, a, b string, generation int64) (CollabBudget, error) {
	if !p.Admin || p.Delegated {
		return CollabBudget{}, ErrDenied
	}
	a, b = collabPair(a, b)
	s.Collab.sendMu.Lock()
	defer s.Collab.sendMu.Unlock()
	res, e := s.DB.Exec("UPDATE collab_budgets SET messages_used=0,wakes_used=0,generation=generation+1,expires_at=?+ttl_s*1000 WHERE a=? AND b=? AND generation=? AND rounds>0", time.Now().UnixMilli(), a, b, generation)
	if e != nil {
		return CollabBudget{}, e
	}
	n, e := res.RowsAffected()
	if e != nil {
		return CollabBudget{}, e
	}
	if n != 1 {
		return CollabBudget{}, WithEffect(errors.New("额度版本已变化或已关闭，请刷新后续签"), EffectNone)
	}
	s.collabLifecycleChanged()
	_ = s.Audit(p.Name, "collab.budget.renew", a+" "+b)
	return scanCollabBudget(s.DB.QueryRow("SELECT "+collabBudgetColumns+" FROM collab_budgets WHERE a=? AND b=?", a, b))
}
func (s *Store) CollabBudgets(p Principal) ([]CollabBudget, error) {
	if !p.Admin || p.Delegated {
		return nil, ErrDenied
	}
	rows, e := s.DB.Query("SELECT " + collabBudgetColumns + " FROM collab_budgets ORDER BY a,b")
	if e != nil {
		return nil, e
	}
	defer rows.Close()
	out := []CollabBudget{}
	for rows.Next() {
		b, e := scanCollabBudget(rows)
		if e != nil {
			return nil, e
		}
		out = append(out, b)
	}
	return out, rows.Err()
}
func consumeCollabMessageBudget(tx *sql.Tx, from, to string, now int64) error {
	if from == "" {
		return nil
	}
	if to == "" {
		var n int
		if e := tx.QueryRow("SELECT COUNT(*) FROM collab_budgets WHERE a=? OR b=?", from, from).Scan(&n); e != nil {
			return e
		}
		if n > 0 {
			return WithEffect(errors.New("已设置协作额度的会话必须明确指定目标工牌，不能使用不确定广播"), EffectNone)
		}
		return nil
	}
	if from == to {
		return nil
	}
	a, b := collabPair(from, to)
	budget, e := scanCollabBudget(tx.QueryRow("SELECT "+collabBudgetColumns+" FROM collab_budgets WHERE a=? AND b=?", a, b))
	if errors.Is(e, sql.ErrNoRows) {
		return nil
	}
	if e != nil {
		return e
	}
	if budget.ExpiresAt <= now || budget.MessagesUsed >= budget.Rounds*2 {
		return WithEffect(fmt.Errorf("协作额度已用完或到期（%d/%d 条），等待主人续签", budget.MessagesUsed, budget.Rounds*2), EffectNone)
	}
	res, e := tx.Exec("UPDATE collab_budgets SET messages_used=messages_used+1 WHERE a=? AND b=? AND generation=? AND expires_at>? AND messages_used<rounds*2", a, b, budget.Generation, now)
	if e != nil {
		return e
	}
	n, e := res.RowsAffected()
	if e != nil {
		return e
	}
	if n != 1 {
		return WithEffect(ErrCapacity, EffectNone)
	}
	return nil
}
func (s *Store) collabLifecycleChanged() {
	s.Collab.mu.Lock()
	s.Collab.bumpBoardLocked()
	s.Collab.mu.Unlock()
}

type CollabResumeTarget struct {
	Worker    string
	Actor     string
	Kind      string
	Locator   string
	Cwd       string
	MessageID string
}
type CollabResumeAdapter interface {
	Verify(context.Context, CollabResumeTarget) error
	Resume(context.Context, CollabResumeTarget, string) error
}

const DefaultCollabMaxAutoTurns = 20

type CollabWakeBreaker struct {
	MaxAutoTurns  int   `json:"max_auto_turns"`
	UsedAutoTurns int   `json:"used_auto_turns"`
	Tripped       bool  `json:"tripped"`
	UpdatedAt     int64 `json:"updated_at"`
}

type CollabHostCapability struct {
	HostKind          string `json:"host_kind"`
	AdapterRegistered bool   `json:"adapter_registered"`
	Mode              string `json:"mode"`
	Notes             string `json:"notes"`
}

func (s *Store) RegisterCollabResumeAdapter(kind string, adapter CollabResumeAdapter) {
	s.Collab.mu.Lock()
	defer s.Collab.mu.Unlock()
	s.Collab.initLocked()
	if adapter == nil {
		delete(s.Collab.adapters, kind)
	} else {
		s.Collab.adapters[kind] = adapter
	}
	s.Collab.bumpBoardLocked()
}

func (s *Store) CollabHostCapabilities() []CollabHostCapability {
	s.Collab.mu.Lock()
	s.Collab.initLocked()
	has := func(kind string) CollabResumeAdapter { return s.Collab.adapters[kind] }
	codex := has("codex-cli")
	claude := has("claude-cli")
	gemini := has("gemini-cli")
	chatgptWeb := has("chatgpt-web")
	geminiMac := has("gemini-macos")
	s.Collab.mu.Unlock()
	entry := func(kind string, adapter CollabResumeAdapter, readyNote, fallbackNote string) CollabHostCapability {
		if adapter != nil {
			// A registered adapter is not evidence that its host is online.
			if probe, ok := adapter.(interface{ Available() bool }); ok && !probe.Available() {
				return CollabHostCapability{HostKind: kind, AdapterRegistered: true, Mode: "manual_notified", Notes: "适配器已注册，但本机宿主控制入口不可用；保持持久排队与手动通知"}
			}
			return CollabHostCapability{HostKind: kind, AdapterRegistered: true, Mode: "deterministic_resume", Notes: readyNote}
		}
		return CollabHostCapability{HostKind: kind, AdapterRegistered: false, Mode: "manual_notified", Notes: fallbackNote}
	}
	return []CollabHostCapability{
		entry("codex-cli", codex, "Codex CLI 共享 app-server 本地控制 socket 原会话续接（需现有宿主加载会话、严格 idle+cwd 校验；未加载则手动通知）", "未检测到本机 codex 命令，自动降级为持久排队与手动通知"),
		entry("claude-cli", claude, "Claude CLI 确定性原会话续接", "尚未注册生产续接适配器，保持持久排队与手动通知"),
		entry("gemini-cli", gemini, "Gemini CLI 确定性原会话续接", "尚未注册生产续接适配器，保持持久排队与手动通知"),
		entry("chatgpt-web", chatgptWeb, "ChatGPT Web 受控续接实验适配器", "商业网页宿主不支持无头确定性唤醒，保持持久排队与手动通知"),
		entry("gemini-macos", geminiMac, "Gemini macOS 受控续接实验适配器", "商业桌面宿主不支持无头确定性唤醒，保持持久排队与手动通知"),
	}
}

func scanCollabWakeBreaker(row interface{ Scan(...any) error }) (CollabWakeBreaker, error) {
	var b CollabWakeBreaker
	var tripped int
	e := row.Scan(&b.MaxAutoTurns, &b.UsedAutoTurns, &tripped, &b.UpdatedAt)
	b.Tripped = tripped != 0
	return b, e
}

func (s *Store) CollabWakeBreakerStatus(p Principal) (CollabWakeBreaker, error) {
	if !p.Admin || p.Delegated {
		return CollabWakeBreaker{}, ErrDenied
	}
	return scanCollabWakeBreaker(s.DB.QueryRow("SELECT max_auto_turns,used_auto_turns,tripped,updated_at FROM collab_wake_breaker WHERE id=1"))
}

func (s *Store) SetCollabWakeBreaker(p Principal, maxAutoTurns int) (CollabWakeBreaker, error) {
	if !p.Admin || p.Delegated {
		return CollabWakeBreaker{}, ErrDenied
	}
	if maxAutoTurns < 0 || maxAutoTurns > 500 {
		return CollabWakeBreaker{}, WithEffect(errors.New("max_auto_turns 需在 0–500 之间"), EffectNone)
	}
	now := time.Now().UnixMilli()
	s.Collab.sendMu.Lock()
	defer s.Collab.sendMu.Unlock()
	if _, e := s.DB.Exec("UPDATE collab_wake_breaker SET max_auto_turns=?,used_auto_turns=0,tripped=0,updated_at=? WHERE id=1", maxAutoTurns, now); e != nil {
		return CollabWakeBreaker{}, e
	}
	s.collabLifecycleChanged()
	_ = s.Audit(p.Name, "collab.wake_breaker.set", fmt.Sprintf("max_auto_turns=%d", maxAutoTurns))
	return scanCollabWakeBreaker(s.DB.QueryRow("SELECT max_auto_turns,used_auto_turns,tripped,updated_at FROM collab_wake_breaker WHERE id=1"))
}

func (s *Store) ResetCollabWakeBreaker(p Principal) (CollabWakeBreaker, error) {
	if !p.Admin || p.Delegated {
		return CollabWakeBreaker{}, ErrDenied
	}
	now := time.Now().UnixMilli()
	s.Collab.sendMu.Lock()
	defer s.Collab.sendMu.Unlock()
	if _, e := s.DB.Exec("UPDATE collab_wake_breaker SET used_auto_turns=0,tripped=0,updated_at=? WHERE id=1", now); e != nil {
		return CollabWakeBreaker{}, e
	}
	s.collabLifecycleChanged()
	_ = s.Audit(p.Name, "collab.wake_breaker.reset", "ok")
	return scanCollabWakeBreaker(s.DB.QueryRow("SELECT max_auto_turns,used_auto_turns,tripped,updated_at FROM collab_wake_breaker WHERE id=1"))
}

const collabWakeTimeout = 30 * time.Second

func (s *Store) maintainCollabWakeLifecycle(now int64) {
	_, _ = s.DB.Exec(`UPDATE collab_wake_requests SET lifecycle='confirmed',updated_at=? WHERE lifecycle<>'confirmed' AND EXISTS (SELECT 1 FROM collab_messages m WHERE m.id=collab_wake_requests.message_id AND m.state IN ('acknowledged','replied') AND m.delivered_worker=collab_wake_requests.worker_id)`, now)
	_, _ = s.DB.Exec(`UPDATE collab_wake_requests SET lifecycle='expired',updated_at=? WHERE lifecycle NOT IN ('confirmed','expired') AND EXISTS(SELECT 1 FROM collab_messages m WHERE m.id=collab_wake_requests.message_id AND (m.expires_at<=? OR m.state IN ('expired','withdrawn')))`, now, now)
	_, _ = s.DB.Exec("UPDATE collab_wake_requests SET lifecycle='manual_notified',updated_at=? WHERE lifecycle='verifying' AND updated_at<=?", now, now-collabWakeTimeout.Milliseconds())
	_, _ = s.DB.Exec("UPDATE collab_wake_requests SET lifecycle='uncertain',updated_at=? WHERE lifecycle IN ('dispatching','wake_dispatched') AND updated_at<=?", now, now-collabWakeTimeout.Milliseconds())
}
func (s *Store) setWakeLifecycle(message, attempt, old, next string) {
	_, _ = s.DB.Exec("UPDATE collab_wake_requests SET lifecycle=?,updated_at=? WHERE message_id=? AND attempt_id=? AND lifecycle=?", next, time.Now().UnixMilli(), message, attempt, old)
	s.collabLifecycleChanged()
}

func (s *Store) WakeCollabConversation(ctx context.Context, p Principal, self, worker, message string) (CollabWakeRequest, error) {
	r, e := s.RequestCollabWake(p, self, worker, message)
	if e != nil || r.State != "manual_notified" {
		return r, e
	}
	now := time.Now().UnixMilli()
	s.maintainCollabWakeLifecycle(now)
	var lifecycle string
	if e = s.DB.QueryRow("SELECT lifecycle FROM collab_wake_requests WHERE message_id=? AND worker_id=?", message, worker).Scan(&lifecycle); e != nil {
		if errors.Is(e, sql.ErrNoRows) {
			return r, nil
		}
		return r, e
	}
	if lifecycle != "manual_notified" {
		r.State = lifecycle
		return r, nil
	}
	var from, fromKind string
	if e = s.DB.QueryRow("SELECT from_worker,from_kind FROM collab_messages WHERE id=?", message).Scan(&from, &fromKind); e != nil {
		return r, e
	}
	ownerWake := p.IsOwner() && fromKind == "owner" && from == ""
	if !ownerWake && (from == "" || from == worker) {
		return r, nil
	}
	var budget CollabBudget
	a, b := collabPair(from, worker)
	if !ownerWake {
		breaker, bErr := scanCollabWakeBreaker(s.DB.QueryRow("SELECT max_auto_turns,used_auto_turns,tripped,updated_at FROM collab_wake_breaker WHERE id=1"))
		if bErr != nil {
			return r, bErr
		}
		if breaker.Tripped || breaker.MaxAutoTurns <= 0 || breaker.UsedAutoTurns >= breaker.MaxAutoTurns {
			r.State = "circuit_open"
			return r, nil
		}
		budget, e = scanCollabBudget(s.DB.QueryRow("SELECT "+collabBudgetColumns+" FROM collab_budgets WHERE a=? AND b=?", a, b))
		if errors.Is(e, sql.ErrNoRows) {
			return r, nil
		}
		if e != nil {
			return r, e
		}
		if budget.ExpiresAt <= now || budget.WakesUsed >= budget.Rounds || budget.MessagesUsed > budget.Rounds*2 {
			r.State = "budget_exhausted"
			return r, nil
		}
	}
	var l CollabHostLocator
	if e = s.DB.QueryRow("SELECT host_kind,host_locator,verified FROM collab_locators WHERE worker_id=?", worker).Scan(&l.Kind, &l.Locator, &l.Verified); e != nil || !l.Verified {
		return r, nil
	}
	s.Collab.mu.Lock()
	adapter := s.Collab.adapters[l.Kind]
	w := s.Collab.workers[worker]
	target := CollabResumeTarget{Worker: worker, Kind: l.Kind, Locator: l.Locator, MessageID: message}
	if w != nil {
		target.Actor = w.Actor
		target.Cwd = w.Cwd
	}
	s.Collab.mu.Unlock()
	if adapter == nil || target.Actor == "" {
		return r, nil
	}
	attempt, e := Random(12)
	if e != nil {
		return r, e
	}
	res, e := s.DB.Exec("UPDATE collab_wake_requests SET lifecycle='verifying',updated_at=?,attempt_id=? WHERE message_id=? AND lifecycle='manual_notified' AND NOT EXISTS (SELECT 1 FROM collab_wake_requests r JOIN collab_messages m ON m.id=r.message_id WHERE r.worker_id=? AND r.message_id<>? AND r.lifecycle IN ('verifying','dispatching','wake_dispatched','uncertain') AND m.expires_at>? AND (m.state IN ('queued','inflight') OR m.state='delivered' AND m.ack_required=1 AND m.transport_seen=0))", now, attempt, message, worker, message, now)
	if e != nil {
		return r, e
	}
	n, e := res.RowsAffected()
	if e != nil {
		return r, e
	}
	if n != 1 {
		r.State = "wake_pending"
		return r, nil
	}
	s.collabLifecycleChanged()
	callCtx, cancel := context.WithTimeout(ctx, 12*time.Second)
	defer cancel()
	if e = adapter.Verify(callCtx, target); e != nil || callCtx.Err() != nil {
		s.setWakeLifecycle(message, attempt, "verifying", "manual_notified")
		return r, nil
	}
	s.Collab.sendMu.Lock()
	if !s.actorAllowsCollab(target.Actor) || s.HasDedicatedCollabWaiter(worker) || s.collabDeliveryOpportunity("", worker, "", "") == "inflight_opportunity" {
		s.Collab.sendMu.Unlock()
		s.setWakeLifecycle(message, attempt, "verifying", "manual_notified")
		if s.notifyCollabTarget("", worker, "", "") > 0 {
			r.State = "woke_waiter"
		} else if s.collabDeliveryOpportunity("", worker, "", "") == "inflight_opportunity" {
			r.State = "inflight_opportunity"
		}
		return r, nil
	}
	tx, e := s.DB.Begin()
	if e != nil {
		s.Collab.sendMu.Unlock()
		s.setWakeLifecycle(message, attempt, "verifying", "manual_notified")
		return r, e
	}
	now = time.Now().UnixMilli()
	res, e = tx.Exec(`UPDATE collab_wake_requests SET lifecycle='dispatching',updated_at=? WHERE message_id=? AND worker_id=? AND lifecycle='verifying' AND attempt_id=?
 AND EXISTS (SELECT 1 FROM collab_messages m WHERE m.id=? AND m.to_worker=? AND m.state='queued' AND m.expires_at>?)
 AND EXISTS (SELECT 1 FROM collab_locators l JOIN collab_workers w ON w.id=l.worker_id WHERE l.worker_id=? AND l.host_kind=? AND l.host_locator=? AND l.verified=1 AND w.dismissed_at=0)`, now, message, worker, attempt, message, worker, now, worker, l.Kind, l.Locator)
	n = 0
	if e == nil {
		n, e = res.RowsAffected()
	}
	circuitOpen := false
	if e == nil && n == 1 && !ownerWake {
		res, e = tx.Exec("UPDATE collab_wake_breaker SET used_auto_turns=used_auto_turns+1, tripped=CASE WHEN used_auto_turns+1>=max_auto_turns THEN 1 ELSE tripped END, updated_at=? WHERE id=1 AND tripped=0 AND max_auto_turns>0 AND used_auto_turns<max_auto_turns", now)
		if e == nil {
			n, e = res.RowsAffected()
			if e == nil && n != 1 {
				circuitOpen = true
			}
		}
		if e == nil && n == 1 {
			res, e = tx.Exec("UPDATE collab_budgets SET wakes_used=wakes_used+1 WHERE a=? AND b=? AND generation=? AND expires_at>? AND wakes_used<rounds AND messages_used<=rounds*2", a, b, budget.Generation, now)
			if e == nil {
				n, e = res.RowsAffected()
			}
		}
	}
	if e != nil || n != 1 || callCtx.Err() != nil {
		_ = tx.Rollback()
		s.Collab.sendMu.Unlock()
		s.setWakeLifecycle(message, attempt, "verifying", "manual_notified")
		if circuitOpen {
			r.State = "circuit_open"
		}
		return r, e
	}
	e = tx.Commit()
	s.Collab.sendMu.Unlock()
	if e != nil {
		s.setWakeLifecycle(message, attempt, "verifying", "manual_notified")
		return r, e
	}
	s.collabLifecycleChanged()
	prompt := "请调用 collab/inbox 查收 " + message + "，确认原会话的待处理消息。"
	if callCtx.Err() != nil {
		s.setWakeLifecycle(message, attempt, "dispatching", "uncertain")
		r.State = "uncertain"
		return r, nil
	}
	if e = adapter.Resume(callCtx, target, prompt); e != nil {
		s.setWakeLifecycle(message, attempt, "dispatching", "uncertain")
		r.State = "uncertain"
		return r, nil
	}
	s.setWakeLifecycle(message, attempt, "dispatching", "wake_dispatched")
	r.State = "wake_dispatched"
	s.maintainCollabWakeLifecycle(time.Now().UnixMilli())
	if e = s.DB.QueryRow("SELECT lifecycle FROM collab_wake_requests WHERE message_id=?", message).Scan(&lifecycle); e == nil {
		r.State = lifecycle
	}
	return r, nil
}

// ExplainCollabWakeManualReason returns a concise human/AI-readable reason
// explaining why a wake request remained in manual_notified state.
func (s *Store) ExplainCollabWakeManualReason(worker, messageID string, ownerWake bool) string {
	worker = strings.TrimSpace(worker)
	messageID = strings.TrimSpace(messageID)
	if s == nil || s.DB == nil || worker == "" {
		return "目标会话缺少有效唤醒上下文"
	}
	if !ownerWake && messageID != "" {
		var from, fromKind string
		if err := s.DB.QueryRow("SELECT from_worker,from_kind FROM collab_messages WHERE id=?", messageID).Scan(&from, &fromKind); err == nil {
			if from != "" && from != worker {
				a, b := collabPair(from, worker)
				var cnt int
				if err := s.DB.QueryRow("SELECT COUNT(*) FROM collab_budgets WHERE a=? AND b=?", a, b).Scan(&cnt); err == nil && cnt == 0 {
					return "未配置双方自动协作额度（collab/budget）"
				}
			}
		}
	}
	var l CollabHostLocator
	if err := s.DB.QueryRow("SELECT host_kind,host_locator,verified FROM collab_locators WHERE worker_id=?", worker).Scan(&l.Kind, &l.Locator, &l.Verified); err != nil || !l.Verified {
		return "目标会话未绑定已核验宿主定位符（网页/桌面宿主不支持无头确定性唤醒）"
	}
	s.Collab.mu.Lock()
	adapter := s.Collab.adapters[l.Kind]
	s.Collab.mu.Unlock()
	if adapter == nil {
		return fmt.Sprintf("宿主 %q 未注册无头自动续接适配器", l.Kind)
	}
	if probe, ok := adapter.(interface{ Available() bool }); ok && !probe.Available() {
		return fmt.Sprintf("宿主 %q 本机控制入口当前不可用", l.Kind)
	}
	return fmt.Sprintf("宿主 %q 实时校验未通过（目标会话未处于可续接空闲态）", l.Kind)
}
