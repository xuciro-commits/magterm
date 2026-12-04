package engine

import (
	"fmt"
	"slices"
	"strings"
	"time"
)

// CollabWorkerHUD is a pure, read-only projection of authoritative outstanding
// items belonging to a single logical conversation worker. It maintains no
// separate queue, database table, or background poller.
type CollabWorkerHUD struct {
	Unread              int    `json:"unread,omitempty"`
	FirstUnreadID       string `json:"first_unread_id,omitempty"`
	OwnerUnacked        int    `json:"owner_unacked,omitempty"`
	FirstOwnerUnackedID string `json:"first_owner_unacked_id,omitempty"`
	AwaitingReply       int    `json:"awaiting_reply,omitempty"`
	FirstReplyID        string `json:"first_reply_id,omitempty"`
	BgJobs              int    `json:"bg_jobs,omitempty"`
	FirstBgJobID        string `json:"first_bg_job_id,omitempty"`
}

func (h CollabWorkerHUD) Empty() bool {
	return h.Unread == 0 && h.OwnerUnacked == 0 && h.AwaitingReply == 0 && h.BgJobs == 0
}

// Format renders a compact, bounded level-triggered status signal
// without ever truncating a real message or job identifier into an invalid prefix.
// Returns "" (0 characters) whenever there are no outstanding items.
func (h CollabWorkerHUD) Format() string {
	if h.Empty() {
		return ""
	}
	var parts []string
	if h.Unread > 0 {
		parts = append(parts, fmt.Sprintf("unread=%d", h.Unread))
	}
	if h.OwnerUnacked > 0 {
		if h.OwnerUnacked == 1 && h.FirstOwnerUnackedID != "" {
			parts = append(parts, fmt.Sprintf("owner_unacked=1(%s)", h.FirstOwnerUnackedID))
		} else if h.FirstOwnerUnackedID != "" {
			parts = append(parts, fmt.Sprintf("owner_unacked=%d(%s+)", h.OwnerUnacked, h.FirstOwnerUnackedID))
		} else {
			parts = append(parts, fmt.Sprintf("owner_unacked=%d", h.OwnerUnacked))
		}
	}
	if h.AwaitingReply > 0 {
		sameSingle := h.OwnerUnacked == 1 && h.AwaitingReply == 1 && h.FirstReplyID != "" && h.FirstReplyID == h.FirstOwnerUnackedID
		if sameSingle {
			parts = append(parts, "awaiting_reply=1")
		} else if h.AwaitingReply == 1 && h.FirstReplyID != "" {
			parts = append(parts, fmt.Sprintf("awaiting_reply=1(%s)", h.FirstReplyID))
		} else if h.FirstReplyID != "" {
			parts = append(parts, fmt.Sprintf("awaiting_reply=%d(%s+)", h.AwaitingReply, h.FirstReplyID))
		} else {
			parts = append(parts, fmt.Sprintf("awaiting_reply=%d", h.AwaitingReply))
		}
	}
	if h.BgJobs > 0 {
		curLen := len("[ax.hud] ") + len(strings.Join(parts, " "))
		if h.BgJobs == 1 && h.FirstBgJobID != "" && curLen+len(" bg_jobs=1()")+len(h.FirstBgJobID) <= 72 {
			parts = append(parts, fmt.Sprintf("bg_jobs=1(%s)", h.FirstBgJobID))
		} else {
			parts = append(parts, fmt.Sprintf("bg_jobs=%d", h.BgJobs))
		}
	}
	return "[ax.hud] " + strings.Join(parts, " ")
}

// ComputeWorkerHUD projects authoritative outstanding items for worker.ID:
//   - Unread: queued, unexpired messages targeting this worker (excluding excludeMsgIDs).
//   - OwnerUnacked: owner messages delivered to THIS worker that have NOT yet been
//     explicitly acknowledged (collab/ack) or replied to (collab/reply). Implicit
//     next-call AutoAckPriorDelivered never clears OwnerUnacked; explicit collab/ack
//     confirms receipt and clears OwnerUnacked.
//   - AwaitingReply: delivered/acknowledged, unexpired, unreplied messages explicitly
//     requiring a business response (kind IN ('question','task','review')) delivered to
//     THIS exact worker.ID. Explicit collab/ack confirms receipt (clearing OwnerUnacked)
//     but NEVER clears AwaitingReply; only collab/reply clears AwaitingReply.
//   - BgJobs: active non-persistent jobs or RPC/human mcp_jobs bound to THIS worker.ID
//     (excluding excludeJobID already reported in the current response).
func (s *Store) ComputeWorkerHUD(p Principal, worker CollabWorker, excludeMsgIDs []string, excludeJobID string) CollabWorkerHUD {
	if s == nil || s.DB == nil || worker.ID == "" || (p.Admin && !p.Delegated) {
		return CollabWorkerHUD{}
	}
	now := time.Now().UnixMilli()
	s.maintainCollabMessages(now)

	normCwd := normCollabCwd(worker.Cwd)
	allowPeer := 0
	if p.AllowsCollab() {
		allowPeer = 1
	}
	allowBcast := 1
	if worker.DoneAt > 0 {
		allowBcast = 0
	}

	var hud CollabWorkerHUD

	// 1. Unread queued messages for this worker
	uRows, err := s.DB.Query(`SELECT id FROM collab_messages
		WHERE state='queued' AND expires_at>?
		AND (? = 1 OR from_kind = 'owner')
		AND (
			to_worker = ?
			OR (to_worker = '' AND to_actor = ?)
			OR (? = 1 AND to_actor = '*' AND from_worker <> ? AND (delivered_worker='' OR delivered_worker=?) AND (to_cwd = '' OR (? <> '' AND to_cwd = ?)))
		)
		ORDER BY (from_kind = 'owner') DESC, created_at ASC, rowid ASC`,
		now, allowPeer, worker.ID, worker.Actor, allowBcast, worker.ID, worker.ID, normCwd, normCwd,
	)
	if err == nil {
		for uRows.Next() {
			var id string
			if uRows.Scan(&id) == nil && !slices.Contains(excludeMsgIDs, id) {
				if hud.Unread == 0 {
					hud.FirstUnreadID = id
				}
				hud.Unread++
			}
		}
		uRows.Close()
	}

	// 2. Owner messages delivered to THIS worker awaiting explicit receipt confirmation (collab/ack or collab/reply)
	oRows, err := s.DB.Query(`SELECT id FROM collab_messages
		WHERE delivered_worker = ?
		AND from_kind = 'owner'
		AND state = 'delivered'
		AND ack_required = 1
		AND replied_by_id = ''
		AND expires_at > ?
		ORDER BY created_at ASC, rowid ASC`,
		worker.ID, now,
	)
	if err == nil {
		for oRows.Next() {
			var id string
			if oRows.Scan(&id) == nil && !slices.Contains(excludeMsgIDs, id) {
				if hud.OwnerUnacked == 0 {
					hud.FirstOwnerUnackedID = id
				}
				hud.OwnerUnacked++
			}
		}
		oRows.Close()
	}

	// 3. Delivered/acknowledged messages explicitly awaiting a business reply from THIS exact worker
	rRows, err := s.DB.Query(`SELECT id FROM collab_messages
		WHERE delivered_worker = ?
		AND state IN ('delivered', 'acknowledged')
		AND replied_by_id = ''
		AND expires_at > ?
		AND kind IN ('question', 'task', 'review')
		AND (? = 1 OR from_kind = 'owner')
		ORDER BY created_at ASC, rowid ASC`,
		worker.ID, now, allowPeer,
	)
	if err == nil {
		for rRows.Next() {
			var id string
			if rRows.Scan(&id) == nil && !slices.Contains(excludeMsgIDs, id) {
				if hud.AwaitingReply == 0 {
					hud.FirstReplyID = id
				}
				hud.AwaitingReply++
			}
		}
		rRows.Close()
	}

	// 4. Active background jobs/RPC tasks bound to THIS exact worker (excluding current response's job)
	excludeJobID = strings.TrimSpace(excludeJobID)
	jRows, err := s.DB.Query(`SELECT id FROM (
		SELECT j.id AS id, j.created AS created
		FROM collab_task_bindings b JOIN jobs j ON j.id = b.task_id
		WHERE b.worker_id = ? AND j.state IN ('starting', 'running', 'waiting_for_human') AND j.persistent = 0
		UNION ALL
		SELECT m.id AS id, m.created AS created
		FROM collab_task_bindings b JOIN mcp_jobs m ON m.id = b.task_id
		WHERE b.worker_id = ? AND m.state IN ('starting', 'running', 'waiting_for_human')
	) ORDER BY created ASC`, worker.ID, worker.ID)
	if err == nil {
		for jRows.Next() {
			var id string
			if jRows.Scan(&id) == nil && id != "" && id != excludeJobID {
				if hud.BgJobs == 0 {
					hud.FirstBgJobID = id
				}
				hud.BgJobs++
			}
		}
		jRows.Close()
	}

	return hud
}

// MarkAXJobEdgeOnce records a bounded in-memory edge marker for (workerID, jobID, kind)
// and returns true strictly on the first observation so job-yield / human-wait
// action templates are emitted once per transition rather than on every io poll.
func (s *Store) MarkAXJobEdgeOnce(workerID, jobID, kind string) bool {
	if s == nil || workerID == "" || jobID == "" || kind == "" {
		return false
	}
	key := workerID + "\x00" + jobID + "\x00" + kind
	now := time.Now().UnixMilli()
	s.Collab.mu.Lock()
	defer s.Collab.mu.Unlock()
	s.Collab.initLocked()
	if _, exists := s.Collab.axEdgeSent[key]; exists {
		return false
	}
	if len(s.Collab.axEdgeSent) >= 1024 {
		for k, ts := range s.Collab.axEdgeSent {
			if now-ts > (30 * time.Minute).Milliseconds() {
				delete(s.Collab.axEdgeSent, k)
			}
		}
		if len(s.Collab.axEdgeSent) >= 1024 {
			for k := range s.Collab.axEdgeSent {
				delete(s.Collab.axEdgeSent, k)
				break
			}
		}
	}
	s.Collab.axEdgeSent[key] = now
	return true
}
