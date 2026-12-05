package engine

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"slices"
	"sort"
	"strings"
	"time"
)

type CompletedJobHUD struct {
	ID       string `json:"id"`
	State    string `json:"state"`
	ExitCode *int   `json:"exit_code,omitempty"`
}

type CollabWorkerHUD struct {
	Unread              int               `json:"unread,omitempty"`
	FirstUnreadID       string            `json:"first_unread_id,omitempty"`
	OwnerUnacked        int               `json:"owner_unacked,omitempty"`
	FirstOwnerUnackedID string            `json:"first_owner_unacked_id,omitempty"`
	OwnerAckIDs         []string          `json:"owner_ack_ids,omitempty"`
	AwaitingReply       int               `json:"awaiting_reply,omitempty"`
	FirstReplyID        string            `json:"first_reply_id,omitempty"`
	BgJobs              int               `json:"bg_jobs,omitempty"`
	FirstBgJobID        string            `json:"first_bg_job_id,omitempty"`
	CompletedJobs       []CompletedJobHUD `json:"completed_jobs,omitempty"`
	AssignedIssues      []int64           `json:"assigned_issues,omitempty"`
}

func (h CollabWorkerHUD) Empty() bool {
	return h.Unread == 0 && h.OwnerUnacked == 0 && h.AwaitingReply == 0 && h.BgJobs == 0 && len(h.CompletedJobs) == 0 && len(h.AssignedIssues) == 0
}

func formatCompletedJobRef(j CompletedJobHUD) string {
	if j.ExitCode != nil {
		return fmt.Sprintf("%s,exit=%d", j.ID, *j.ExitCode)
	}
	if j.State != "" {
		return fmt.Sprintf("%s,%s", j.ID, j.State)
	}
	return j.ID
}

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
	if len(h.OwnerAckIDs) > 0 {
		raw, _ := json.Marshal(h.OwnerAckIDs)
		parts = append(parts, "next_call_ack_ids="+string(raw))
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
	if len(h.CompletedJobs) == 1 {
		parts = append(parts, fmt.Sprintf("completed=1(%s)", formatCompletedJobRef(h.CompletedJobs[0])))
	} else if len(h.CompletedJobs) > 1 {
		parts = append(parts, fmt.Sprintf("completed=%d(%s+)", len(h.CompletedJobs), formatCompletedJobRef(h.CompletedJobs[0])))
	}
	if len(h.AssignedIssues) > 0 {
		refs := make([]string, 0, min(len(h.AssignedIssues), 3))
		for i, seq := range h.AssignedIssues {
			if i >= 3 {
				break
			}
			refs = append(refs, fmt.Sprintf("#%d", seq))
		}
		suffix := ""
		if len(h.AssignedIssues) > 3 {
			suffix = "+"
		}
		parts = append(parts, "issues="+strings.Join(refs, ",")+suffix)
	}
	return "[ax.hud] " + strings.Join(parts, " ")
}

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
	var firstUnreadOwnerID, firstUnreadPeerID string

	mRows, err := s.DB.Query(`SELECT id, state, from_kind, ack_required, kind, replied_by_id
		FROM collab_messages
		WHERE expires_at > ?
		AND (? = 1 OR from_kind = 'owner')
		AND (
			(state = 'queued' AND (
				to_worker = ?
				OR (to_worker = '' AND to_actor = ?)
				OR (? = 1 AND to_actor = '*' AND from_worker <> ? AND (delivered_worker='' OR delivered_worker=?) AND (to_cwd = '' OR (? <> '' AND to_cwd = ?)))
			))
			OR (delivered_worker = ? AND replied_by_id = '' AND (
				(from_kind = 'owner' AND state = 'delivered' AND ack_required = 1)
				OR (state IN ('delivered', 'acknowledged') AND kind IN ('question', 'task', 'review'))
			))
		)
		ORDER BY created_at ASC, rowid ASC`,
		now, allowPeer,
		worker.ID, worker.Actor, allowBcast, worker.ID, worker.ID, normCwd, normCwd,
		worker.ID,
	)
	if err == nil {
		for mRows.Next() {
			var id, state, fromKind, kind, repliedByID string
			var ackRequired int
			if mRows.Scan(&id, &state, &fromKind, &ackRequired, &kind, &repliedByID) != nil || slices.Contains(excludeMsgIDs, id) {
				continue
			}
			if state == "queued" {
				if fromKind == "owner" {
					if firstUnreadOwnerID == "" {
						firstUnreadOwnerID = id
					}
				} else if firstUnreadPeerID == "" {
					firstUnreadPeerID = id
				}
				hud.Unread++
				continue
			}
			if repliedByID != "" {
				continue
			}
			if fromKind == "owner" && state == "delivered" && ackRequired == 1 {
				if hud.OwnerUnacked == 0 {
					hud.FirstOwnerUnackedID = id
				}
				hud.OwnerUnacked++
				if len(hud.OwnerAckIDs) < 5 {
					hud.OwnerAckIDs = append(hud.OwnerAckIDs, id)
				}
			}
			if (state == "delivered" || state == "acknowledged") && (kind == "question" || kind == "task" || kind == "review") {
				if hud.AwaitingReply == 0 {
					hud.FirstReplyID = id
				}
				hud.AwaitingReply++
			}
		}
		mRows.Close()
	}
	if firstUnreadOwnerID != "" {
		hud.FirstUnreadID = firstUnreadOwnerID
	} else {
		hud.FirstUnreadID = firstUnreadPeerID
	}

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

	fresh, freshErr := s.CurrentPrincipalContext(context.Background(), p)

	// One-shot completion glint for previously yielded background jobs:
	// batched SQL (<=2 queries), live grant filtering, and atomic in-lock pop.
	var trackedIDs []string
	s.Collab.mu.Lock()
	if tracked := s.Collab.bgTracked[worker.ID]; len(tracked) > 0 {
		trackedIDs = make([]string, 0, len(tracked))
		for id := range tracked {
			if id != "" && id != excludeJobID {
				trackedIDs = append(trackedIDs, id)
			}
		}
	}
	s.Collab.mu.Unlock()
	if len(trackedIDs) > 0 {
		sort.Strings(trackedIDs)
		placeholders := strings.Repeat("?,", len(trackedIDs))
		placeholders = placeholders[:len(placeholders)-1]
		args := make([]any, len(trackedIDs))
		for i, id := range trackedIDs {
			args[i] = id
		}

		type jobSnap struct {
			found     bool
			active    bool
			allowed   bool
			completed CompletedJobHUD
		}
		snaps := make(map[string]jobSnap, len(trackedIDs))

		if rows, qErr := s.DB.Query(`SELECT id, state, exit_code, node, workspace FROM jobs WHERE persistent = 0 AND id IN (`+placeholders+`)`, args...); qErr == nil {
			for rows.Next() {
				var id, state, node, ws string
				var exitCode sql.NullInt64
				if rows.Scan(&id, &state, &exitCode, &node, &ws) != nil {
					continue
				}
				active := state == "starting" || state == "running" || state == "waiting_for_human"
				allowed := freshErr == nil && (node == "" || fresh.AllowsNode(node)) && (ws == "" || fresh.Workspace == "" || ws == fresh.Workspace)
				item := CompletedJobHUD{ID: id, State: state}
				if exitCode.Valid {
					v := int(exitCode.Int64)
					item.ExitCode = &v
				}
				snaps[id] = jobSnap{found: true, active: active, allowed: allowed, completed: item}
			}
			rows.Close()
		}

		var mcpMissing []any
		for _, id := range trackedIDs {
			if !snaps[id].found {
				mcpMissing = append(mcpMissing, id)
			}
		}
		if len(mcpMissing) > 0 {
			mp := strings.Repeat("?,", len(mcpMissing))
			mp = mp[:len(mp)-1]
			if mRows, mErr := s.DB.Query(`SELECT id, state, node FROM mcp_jobs WHERE id IN (`+mp+`)`, mcpMissing...); mErr == nil {
				for mRows.Next() {
					var id, state, node string
					if mRows.Scan(&id, &state, &node) != nil {
						continue
					}
					active := state == "starting" || state == "running" || state == "waiting_for_human"
					allowed := freshErr == nil && (node == "" || fresh.AllowsNode(node))
					snaps[id] = jobSnap{found: true, active: active, allowed: allowed, completed: CompletedJobHUD{ID: id, State: state}}
				}
				mRows.Close()
			}
		}

		// Atomic check-and-delete under Collab.mu so concurrent calls never double-consume.
		s.Collab.mu.Lock()
		if tracked := s.Collab.bgTracked[worker.ID]; tracked != nil {
			for _, id := range trackedIDs {
				snap, ok := snaps[id]
				if !ok || !snap.found {
					delete(tracked, id)
					continue
				}
				if snap.active {
					continue
				}
				if _, stillTracked := tracked[id]; !stillTracked {
					continue
				}
				delete(tracked, id)
				if snap.allowed {
					hud.CompletedJobs = append(hud.CompletedJobs, snap.completed)
				}
			}
			if len(tracked) == 0 {
				delete(s.Collab.bgTracked, worker.ID)
			}
		}
		s.Collab.mu.Unlock()
	}

	// Only expose assigned issue numbers within the current grants. Use the
	// partial index so a normal tool call does not scan all historical Issues.
	if freshErr == nil {
		iRows, err := s.DB.Query(`SELECT seq,workspace,node,author_actor FROM memos
    WHERE status IN ('open','triaged')
    AND json_extract(issue_meta,'$.assignee')=?
    AND COALESCE(json_extract(issue_meta,'$.fix_commit'),'')=''
    ORDER BY seq ASC`, worker.ID)
		if err == nil {
			for iRows.Next() {
				var m Memo
				if iRows.Scan(&m.Seq, &m.Workspace, &m.Node, &m.AuthorActor) == nil && m.Seq > 0 && memoCanAccess(fresh, m) {
					hud.AssignedIssues = append(hud.AssignedIssues, m.Seq)
					if len(hud.AssignedIssues) == 4 {
						break
					}
				}
			}
			iRows.Close()
		}
	}

	return hud
}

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

// FilterWorkerHUDText suppresses duplicate unchanged HUD text while preserving
// explicit recovery pointers whenever unacked owner mail or unread mail exists.
func (s *Store) FilterWorkerHUDText(workerID string, hud CollabWorkerHUD) string {
	full := hud.Format()
	if s == nil || workerID == "" {
		return full
	}
	s.Collab.mu.Lock()
	defer s.Collab.mu.Unlock()
	s.Collab.initLocked()
	if full == "" {
		delete(s.Collab.lastHUD, workerID)
		return ""
	}
	prev := s.Collab.lastHUD[workerID]
	if len(s.Collab.lastHUD) >= 1024 {
		for k := range s.Collab.lastHUD {
			delete(s.Collab.lastHUD, k)
			break
		}
	}
	s.Collab.lastHUD[workerID] = full
	if full != prev || len(hud.CompletedJobs) > 0 {
		return full
	}
	if hud.OwnerUnacked > 0 || hud.Unread > 0 {
		recovery := CollabWorkerHUD{
			Unread:              hud.Unread,
			FirstUnreadID:       hud.FirstUnreadID,
			OwnerUnacked:        hud.OwnerUnacked,
			FirstOwnerUnackedID: hud.FirstOwnerUnackedID,
			OwnerAckIDs:         hud.OwnerAckIDs,
		}
		return recovery.Format()
	}
	return ""
}
