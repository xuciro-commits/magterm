package engine

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"
)

type OwnerInboxCounts struct {
	OwnerUnacked       int `json:"owner_unacked"`
	OwnerAwaitingReply int `json:"owner_awaiting_reply"`
	AgentUnackedOwner  int `json:"agent_unacked_owner"`
	AgentAwaitingReply int `json:"agent_awaiting_reply"`
}

type OwnerInboxFilter struct {
	// View selects: "unacked" | "awaiting_reply" | "agent_pending" | "acknowledged" | "replied" | "all" (default "unacked")
	View   string
	Worker string
	Limit  int
	Before string
}

type OwnerInboxSnapshot struct {
	View       string           `json:"view"`
	Counts     OwnerInboxCounts `json:"counts"`
	Messages   []CollabMessage  `json:"messages"`
	HasMore    bool             `json:"has_more,omitempty"`
	NextCursor string           `json:"next_cursor,omitempty"`
}

// AcknowledgeOwnerMessages explicitly confirms Owner read receipt on messages
// sent to 'owner' (transitioning state 'delivered' -> 'acknowledged', clearing
// ack_required while preserving business reply obligation for question/task/review
// until replied or dismissed). Idempotent on already-acknowledged/replied IDs.
func (s *Store) AcknowledgeOwnerMessages(p Principal, ids []string) ([]string, error) {
	if s == nil || s.DB == nil {
		return nil, WithEffect(errors.New("store unavailable"), EffectNone)
	}
	if !p.IsOwner() {
		return nil, WithEffect(ErrDenied, EffectNone)
	}
	var cleaned []string
	seen := make(map[string]struct{}, len(ids))
	for _, raw := range ids {
		id := strings.TrimSpace(raw)
		if id == "" {
			continue
		}
		if _, dup := seen[id]; dup {
			continue
		}
		seen[id] = struct{}{}
		cleaned = append(cleaned, id)
	}
	if len(cleaned) == 0 {
		return []string{}, nil
	}

	now := time.Now().UnixMilli()
	tx, err := s.DB.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()

	acked := make([]string, 0, len(cleaned))
	changed := false
	for _, id := range cleaned {
		var toActor, state string
		qErr := tx.QueryRow(`SELECT to_actor, state FROM collab_messages WHERE id = ?`, id).Scan(&toActor, &state)
		if errors.Is(qErr, sql.ErrNoRows) {
			return nil, WithEffect(fmt.Errorf("消息 %q 不存在", id), EffectNone)
		}
		if qErr != nil {
			return nil, qErr
		}
		if toActor != "owner" {
			return nil, WithEffect(fmt.Errorf("消息 %q 收件人不是 owner，不能由主人代签收", id), EffectNone)
		}
		switch state {
		case "delivered", "queued", "inflight":
			if _, err := tx.Exec(`UPDATE collab_messages
				SET state = 'acknowledged', acknowledged_at = ?, ack_required = 0,
					delivered_at = CASE WHEN delivered_at = 0 THEN ? ELSE delivered_at END
				WHERE id = ? AND to_actor = 'owner'`, now, now, id); err != nil {
				return nil, err
			}
			changed = true
			acked = append(acked, id)
		case "acknowledged", "replied":
			if _, err := tx.Exec(`UPDATE collab_messages SET ack_required = 0 WHERE id = ? AND to_actor = 'owner' AND ack_required <> 0`, id); err != nil {
				return nil, err
			}
			acked = append(acked, id)
		default:
			return nil, WithEffect(fmt.Errorf("消息 %q 当前状态为 %s，无法确认", id, state), EffectNone)
		}
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	if changed {
		s.Collab.mu.Lock()
		s.Collab.bumpBoardLocked()
		s.Collab.mu.Unlock()
		_ = s.Audit(p.Name, "collab.owner.ack", strings.Join(acked, ","))
	}
	return acked, nil
}

// DismissOwnerPendingReplies marks Agent -> Owner question/task/review items as
// resolved ('replied' with sentinel replied_by_id='owner:resolved') when the
// Owner handled them out-of-band without sending a formal text reply.
func (s *Store) DismissOwnerPendingReplies(p Principal, ids []string) ([]string, error) {
	if s == nil || s.DB == nil {
		return nil, WithEffect(errors.New("store unavailable"), EffectNone)
	}
	if !p.IsOwner() {
		return nil, WithEffect(ErrDenied, EffectNone)
	}
	var cleaned []string
	seen := make(map[string]struct{}, len(ids))
	for _, raw := range ids {
		id := strings.TrimSpace(raw)
		if id == "" {
			continue
		}
		if _, dup := seen[id]; dup {
			continue
		}
		seen[id] = struct{}{}
		cleaned = append(cleaned, id)
	}
	if len(cleaned) == 0 {
		return []string{}, nil
	}

	now := time.Now().UnixMilli()
	tx, err := s.DB.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()

	resolved := make([]string, 0, len(cleaned))
	changed := false
	for _, id := range cleaned {
		var toActor, state, repliedBy, kind string
		qErr := tx.QueryRow(`SELECT to_actor, state, replied_by_id, kind FROM collab_messages WHERE id = ?`, id).Scan(&toActor, &state, &repliedBy, &kind)
		if errors.Is(qErr, sql.ErrNoRows) {
			return nil, WithEffect(fmt.Errorf("消息 %q 不存在", id), EffectNone)
		}
		if qErr != nil {
			return nil, qErr
		}
		if toActor != "owner" {
			return nil, WithEffect(fmt.Errorf("消息 %q 收件人不是 owner", id), EffectNone)
		}
		if kind != "question" && kind != "task" && kind != "review" {
			return nil, WithEffect(fmt.Errorf("消息 %q 不需要业务回复", id), EffectNone)
		}
		if state == "replied" || repliedBy != "" {
			resolved = append(resolved, id)
			continue
		}
		if state != "delivered" && state != "acknowledged" {
			return nil, WithEffect(fmt.Errorf("消息 %q 当前状态为 %s，无法标记处理", id, state), EffectNone)
		}
		if _, err := tx.Exec(`UPDATE collab_messages
			SET state = 'replied', replied_by_id = 'owner:resolved', replied_at = ?, ack_required = 0,
				acknowledged_at = CASE WHEN acknowledged_at = 0 THEN ? ELSE acknowledged_at END,
				delivered_at = CASE WHEN delivered_at = 0 THEN ? ELSE delivered_at END
			WHERE id = ? AND to_actor = 'owner'`, now, now, now, id); err != nil {
			return nil, err
		}
		changed = true
		resolved = append(resolved, id)
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	if changed {
		s.Collab.mu.Lock()
		s.Collab.bumpBoardLocked()
		s.Collab.mu.Unlock()
		_ = s.Audit(p.Name, "collab.owner.resolve", strings.Join(resolved, ","))
	}
	return resolved, nil
}

// OwnerInboxCountsContext is the single aggregate used by the full view and
// by already-existing console refreshes; it never consumes messages.
func (s *Store) OwnerInboxCountsContext(ctx context.Context, p Principal) (OwnerInboxCounts, error) {
	if !p.IsOwner() {
		return OwnerInboxCounts{}, WithEffect(ErrDenied, EffectNone)
	}
	now := time.Now().UnixMilli()
	var counts OwnerInboxCounts
	if err := s.DB.QueryRowContext(ctx, `SELECT
		COALESCE(SUM(CASE WHEN to_actor = 'owner' AND state = 'delivered' AND replied_by_id = '' THEN 1 ELSE 0 END), 0),
		COALESCE(SUM(CASE WHEN to_actor = 'owner' AND state IN ('delivered', 'acknowledged') AND replied_by_id = '' AND kind IN ('question', 'task', 'review') THEN 1 ELSE 0 END), 0),
		COALESCE(SUM(CASE WHEN from_kind = 'owner' AND to_actor <> 'owner' AND expires_at > ? AND (state IN ('queued', 'inflight') OR (state = 'delivered' AND ack_required = 1 AND replied_by_id = '')) THEN 1 ELSE 0 END), 0),
		COALESCE(SUM(CASE WHEN from_kind = 'owner' AND to_actor <> 'owner' AND expires_at > ? AND replied_by_id = '' AND ((state IN ('queued', 'inflight') AND kind IN ('question', 'task', 'review')) OR (state IN ('delivered', 'acknowledged') AND kind IN ('question', 'task', 'review'))) THEN 1 ELSE 0 END), 0)
		FROM collab_messages`, now, now).Scan(
		&counts.OwnerUnacked,
		&counts.OwnerAwaitingReply,
		&counts.AgentUnackedOwner,
		&counts.AgentAwaitingReply,
	); err != nil {
		return OwnerInboxCounts{}, err
	}

	return counts, nil
}

// InspectOwnerInbox returns live counts and filtered message lists for Owner's
// receipt confirmation ("unacked") and pending reply ("awaiting_reply" / "agent_pending") views.
// Compatible with historical rows where to_actor='owner' had state='delivered' and ack_required=0.
func (s *Store) InspectOwnerInbox(p Principal, f OwnerInboxFilter) (OwnerInboxSnapshot, error) {
	return s.InspectOwnerInboxContext(context.Background(), p, f)
}

func (s *Store) InspectOwnerInboxContext(ctx context.Context, p Principal, f OwnerInboxFilter) (OwnerInboxSnapshot, error) {
	if s == nil || s.DB == nil {
		return OwnerInboxSnapshot{}, WithEffect(errors.New("store unavailable"), EffectNone)
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if !p.IsOwner() {
		return OwnerInboxSnapshot{}, WithEffect(ErrDenied, EffectNone)
	}

	view := strings.ToLower(strings.TrimSpace(f.View))
	if view == "" {
		view = "unacked"
	}
	switch view {
	case "unacked", "awaiting_reply", "agent_pending", "acknowledged", "replied", "all":
	default:
		return OwnerInboxSnapshot{}, WithEffect(fmt.Errorf("未知的视图筛选 %q（支持 unacked|awaiting_reply|agent_pending|acknowledged|replied|all）", f.View), EffectNone)
	}

	limit := f.Limit
	if limit <= 0 {
		limit = 30
	} else if limit > 100 {
		limit = 100
	}
	worker := strings.TrimSpace(f.Worker)
	now := time.Now().UnixMilli()

	counts, err := s.OwnerInboxCountsContext(ctx, p)
	if err != nil {
		return OwnerInboxSnapshot{}, err
	}

	const cols = `id, thread_id, reply_to_id, replied_by_id, hop, from_kind, from_actor, from_worker, from_role,
		to_actor, to_worker, to_cwd, kind, body, created_at, expires_at, state, inflight_worker, delivered_worker, delivered_at, replied_at, acknowledged_at, ack_required`

	var conds []string
	var args []any
	switch view {
	case "unacked":
		conds = append(conds, "to_actor = 'owner' AND state = 'delivered' AND replied_by_id = ''")
	case "awaiting_reply":
		conds = append(conds, "to_actor = 'owner' AND state IN ('delivered', 'acknowledged') AND replied_by_id = '' AND kind IN ('question', 'task', 'review')")
	case "agent_pending":
		conds = append(conds, "from_kind = 'owner' AND to_actor <> 'owner' AND expires_at > ? AND ((state IN ('queued', 'inflight')) OR (state = 'delivered' AND ack_required = 1 AND replied_by_id = '') OR (state IN ('delivered', 'acknowledged') AND replied_by_id = '' AND kind IN ('question', 'task', 'review')))")
		args = append(args, now)
	case "acknowledged":
		conds = append(conds, "to_actor = 'owner' AND state = 'acknowledged'")
	case "replied":
		conds = append(conds, "to_actor = 'owner' AND state = 'replied'")
	case "all":
		conds = append(conds, "(to_actor = 'owner' OR from_kind = 'owner')")
	}
	if worker != "" {
		conds = append(conds, "(from_worker = ? OR to_worker = ? OR delivered_worker = ?)")
		args = append(args, worker, worker, worker)
	}
	if f.Before != "" {
		at, id, ok := strings.Cut(f.Before, ":")
		ts, e := strconv.ParseInt(at, 10, 64)
		if !ok || e != nil || ts < 0 || len(id) == 0 || len(id) > 128 {
			return OwnerInboxSnapshot{}, WithEffect(errors.New("无效收件箱游标"), EffectNone)
		}
		conds = append(conds, "(created_at < ? OR (created_at = ? AND id < ?))")
		args = append(args, ts, ts, id)
	}
	args = append(args, limit+1)

	rows, err := s.DB.QueryContext(ctx, `SELECT `+cols+` FROM collab_messages WHERE `+strings.Join(conds, " AND ")+` ORDER BY created_at DESC, id DESC LIMIT ?`, args...)
	if err != nil {
		return OwnerInboxSnapshot{}, err
	}
	defer rows.Close()

	msgs := make([]CollabMessage, 0, min(limit, 32))
	hasMore := false
	for rows.Next() {
		var m CollabMessage
		if err := rows.Scan(&m.ID, &m.ThreadID, &m.ReplyToID, &m.RepliedByID, &m.Hop, &m.FromKind, &m.FromActor, &m.FromWorker, &m.FromRole,
			&m.ToActor, &m.ToWorker, &m.ToCwd, &m.Kind, &m.Body, &m.CreatedAt, &m.ExpiresAt,
			&m.State, &m.InflightWorker, &m.DeliveredWorker, &m.DeliveredAt, &m.RepliedAt, &m.AcknowledgedAt, &m.AckRequired); err != nil {
			return OwnerInboxSnapshot{}, err
		}
		if len(msgs) < limit {
			msgs = append(msgs, m)
		} else {
			hasMore = true
		}
	}
	if err := rows.Err(); err != nil {
		return OwnerInboxSnapshot{}, err
	}

	next := ""
	if hasMore && len(msgs) > 0 {
		last := msgs[len(msgs)-1]
		next = strconv.FormatInt(last.CreatedAt, 10) + ":" + last.ID
	}
	return OwnerInboxSnapshot{
		View:       view,
		Counts:     counts,
		Messages:   msgs,
		HasMore:    hasMore,
		NextCursor: next,
	}, nil
}
