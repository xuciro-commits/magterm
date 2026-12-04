package engine

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
)

const (
	continuityMaxClaims    = 12
	continuityMaxJobs      = 5
	continuityMaxTerminal  = 5
	continuityMaxSessions  = 5
	continuityMaxPending   = 5
	continuityMaxOutbound  = 5
	continuityMaxChainHops = 16
)

type CollabContinuityBindSpec struct {
	Predecessor string `json:"predecessor"`
	Successor   string `json:"successor"`
	Note        string `json:"note,omitempty"`
}

type CollabContinuityLink struct {
	Predecessor string `json:"predecessor"`
	Successor   string `json:"successor"`
	Note        string `json:"note,omitempty"`
	CreatedAt   int64  `json:"created_at"`
	UpdatedAt   int64  `json:"updated_at"`
}

type CollabContinuityQuery struct {
	Identity    CollabReadOnlyIdentityInput
	Successor   string
	Predecessor string
}

type ContinuityWorkerAnchor struct {
	WorkerID    string   `json:"worker_id"`
	Actor       string   `json:"actor"`
	Lifecycle   string   `json:"lifecycle,omitempty"`
	Role        string   `json:"role,omitempty"`
	Summary     string   `json:"summary,omitempty"`
	DoneAt      int64    `json:"done_at,omitempty"`
	DoneSummary string   `json:"done_summary,omitempty"`
	Node        string   `json:"node,omitempty"`
	Cwd         string   `json:"cwd,omitempty"`
	Claims      []string `json:"claims,omitempty"`
	TotalClaims int      `json:"total_claims,omitempty"`
	LastSeenAt  int64    `json:"last_seen_at,omitempty"`
}

type ContinuityJobRef struct {
	ID        string `json:"id"`
	Kind      string `json:"kind"` // "exec" | "rpc"
	Node      string `json:"node"`
	State     string `json:"state"`
	CreatedAt int64  `json:"created_at"`
}

// ContinuityTerminalRef records bounded terminal execution metadata without
// exposing raw CLI arguments, stdout/stdin, environment variables, or RPC blobs.
type ContinuityTerminalRef struct {
	ID        string `json:"id"`
	Kind      string `json:"kind"` // "exec" | "rpc"
	Node      string `json:"node"`
	State     string `json:"state"`
	ExitCode  *int64 `json:"exit_code,omitempty"`
	Effect    Effect `json:"effect,omitempty"`
	UpdatedAt int64  `json:"updated_at"`
}

type ContinuitySessionRef struct {
	ID        string `json:"id"`
	Node      string `json:"node"`
	Mode      string `json:"mode"`
	Cwd       string `json:"cwd,omitempty"`
	CmdSeq    int64  `json:"cmd_seq"`
	CreatedAt int64  `json:"created_at"`
}

type ContinuityMessageRef struct {
	ID        string `json:"id"`
	ThreadID  string `json:"thread_id,omitempty"`
	ReplyToID string `json:"reply_to_id,omitempty"`
	From      string `json:"from,omitempty"`
	To        string `json:"to,omitempty"`
	Kind      string `json:"kind"`
	State     string `json:"state"`
	Preview   string `json:"preview,omitempty"`
	CreatedAt int64  `json:"created_at"`
}

type CollabContinuitySnapshot struct {
	IdentityState        string                  `json:"identity_state"` // "resolved" | "unresolved" | "owner"
	Actor                string                  `json:"actor,omitempty"`
	SuccessorWorker      string                  `json:"successor_worker,omitempty"`
	Linked               bool                    `json:"linked"`
	Link                 *CollabContinuityLink   `json:"link,omitempty"`
	Predecessor          *ContinuityWorkerAnchor `json:"predecessor,omitempty"`
	ActiveJobs           []ContinuityJobRef      `json:"active_jobs,omitempty"`
	MoreActiveJobs       bool                    `json:"more_active_jobs,omitempty"`
	RecentTerminal       []ContinuityTerminalRef `json:"recent_terminal,omitempty"`
	MoreTerminal         bool                    `json:"more_terminal,omitempty"`
	OpenSessions         []ContinuitySessionRef  `json:"open_sessions,omitempty"`
	MoreOpenSessions     bool                    `json:"more_open_sessions,omitempty"`
	QueuedMessages       []ContinuityMessageRef  `json:"queued_messages,omitempty"`
	TotalQueuedMessages  int                     `json:"total_queued_messages,omitempty"`
	OwnerUnacked         []ContinuityMessageRef  `json:"owner_unacked,omitempty"`
	TotalOwnerUnacked    int                     `json:"total_owner_unacked,omitempty"`
	AwaitingReplies      []ContinuityMessageRef  `json:"awaiting_replies,omitempty"`
	TotalAwaitingReplies int                     `json:"total_awaiting_replies,omitempty"`
	RecentOutbound       []ContinuityMessageRef  `json:"recent_outbound,omitempty"`
	TotalRecentOutbound  int                     `json:"total_recent_outbound,omitempty"`
}

func (s *Store) ensureCollabContinuityTable() error {
	_, err := s.DB.Exec(`CREATE TABLE IF NOT EXISTS collab_continuity_links (
		successor_worker TEXT PRIMARY KEY,
		predecessor_worker TEXT NOT NULL,
		note TEXT NOT NULL DEFAULT '',
		created_at INTEGER NOT NULL,
		updated_at INTEGER NOT NULL
	);
	CREATE INDEX IF NOT EXISTS collab_continuity_pred ON collab_continuity_links(predecessor_worker, updated_at DESC);`)
	return err
}

// BindCollabContinuity records an owner-explicit predecessor -> successor task
// succession link. It never merges identities, mutates capability handles,
// transfers mailbox ownership, or copies claims/grants onto the successor.
func (s *Store) BindCollabContinuity(p Principal, spec CollabContinuityBindSpec) (CollabContinuityLink, error) {
	if s == nil || s.DB == nil {
		return CollabContinuityLink{}, WithEffect(errors.New("store unavailable"), EffectNone)
	}
	if !p.IsOwner() {
		return CollabContinuityLink{}, WithEffect(ErrDenied, EffectNone)
	}
	predID := strings.TrimSpace(spec.Predecessor)
	succID := strings.TrimSpace(spec.Successor)
	note := truncateCollabLine(spec.Note, 240)
	if predID == "" || succID == "" {
		return CollabContinuityLink{}, WithEffect(errors.New("predecessor 与 successor 工位 ID 不能为空"), EffectNone)
	}
	if predID == succID {
		return CollabContinuityLink{}, WithEffect(errors.New("predecessor 与 successor 不能是同一个工位"), EffectNone)
	}

	s.Collab.mu.Lock()
	s.Collab.initLocked()
	predW := s.Collab.workers[predID]
	succW := s.Collab.workers[succID]
	predOK := predW != nil && predW.DismissedAt == 0
	succOK := succW != nil && succW.DismissedAt == 0
	s.Collab.mu.Unlock()

	if !predOK {
		return CollabContinuityLink{}, WithEffect(fmt.Errorf("前任工位「%s」不存在或已被下线移除", predID), EffectNone)
	}
	if !succOK {
		return CollabContinuityLink{}, WithEffect(fmt.Errorf("继任工位「%s」不存在或已被下线移除", succID), EffectNone)
	}

	tx, err := s.DB.Begin()
	if err != nil {
		return CollabContinuityLink{}, err
	}
	defer tx.Rollback()

	// Guard against predecessor -> successor cycles across existing links.
	cur := predID
	for hop := 0; hop < continuityMaxChainHops; hop++ {
		var prev string
		qErr := tx.QueryRow(`SELECT predecessor_worker FROM collab_continuity_links WHERE successor_worker = ?`, cur).Scan(&prev)
		if errors.Is(qErr, sql.ErrNoRows) {
			break
		}
		if qErr != nil {
			return CollabContinuityLink{}, qErr
		}
		if prev == succID {
			return CollabContinuityLink{}, WithEffect(fmt.Errorf("接续链路存在循环引用（%s -> %s）", predID, succID), EffectNone)
		}
		cur = prev
		if hop == continuityMaxChainHops-1 {
			return CollabContinuityLink{}, WithEffect(errors.New("接续链路超过最大允许深度"), EffectNone)
		}
	}

	now := time.Now().UnixMilli()
	createdAt := now
	var existingCreated int64
	if err := tx.QueryRow(`SELECT created_at FROM collab_continuity_links WHERE successor_worker = ?`, succID).Scan(&existingCreated); err == nil && existingCreated > 0 {
		createdAt = existingCreated
	}
	if _, err := tx.Exec(`INSERT INTO collab_continuity_links(successor_worker, predecessor_worker, note, created_at, updated_at)
		VALUES(?, ?, ?, ?, ?)
		ON CONFLICT(successor_worker) DO UPDATE SET
			predecessor_worker = excluded.predecessor_worker,
			note = excluded.note,
			updated_at = excluded.updated_at`,
		succID, predID, note, createdAt, now,
	); err != nil {
		return CollabContinuityLink{}, err
	}
	if err := tx.Commit(); err != nil {
		return CollabContinuityLink{}, err
	}

	s.Collab.mu.Lock()
	s.Collab.bumpBoardLocked()
	s.Collab.mu.Unlock()
	_ = s.Audit(p.Name, "collab.continuity.bind", predID+"->"+succID)

	return CollabContinuityLink{
		Predecessor: predID,
		Successor:   succID,
		Note:        note,
		CreatedAt:   createdAt,
		UpdatedAt:   now,
	}, nil
}

// UnbindCollabContinuity removes an explicit continuity link for successor.
func (s *Store) UnbindCollabContinuity(p Principal, successor string) (bool, error) {
	if s == nil || s.DB == nil {
		return false, WithEffect(errors.New("store unavailable"), EffectNone)
	}
	if !p.IsOwner() {
		return false, WithEffect(ErrDenied, EffectNone)
	}
	succID := strings.TrimSpace(successor)
	if succID == "" {
		return false, WithEffect(errors.New("successor 工位 ID 不能为空"), EffectNone)
	}
	res, err := s.DB.Exec(`DELETE FROM collab_continuity_links WHERE successor_worker = ?`, succID)
	if err != nil {
		return false, err
	}
	aff, _ := res.RowsAffected()
	if aff > 0 {
		s.Collab.mu.Lock()
		s.Collab.bumpBoardLocked()
		s.Collab.mu.Unlock()
		_ = s.Audit(p.Name, "collab.continuity.unbind", succID)
	}
	return aff > 0, nil
}

func (s *Store) GetCollabContinuityLink(successor string) (CollabContinuityLink, bool, error) {
	if s == nil || s.DB == nil {
		return CollabContinuityLink{}, false, WithEffect(errors.New("store unavailable"), EffectNone)
	}
	succID := strings.TrimSpace(successor)
	if succID == "" {
		return CollabContinuityLink{}, false, nil
	}
	var l CollabContinuityLink
	err := s.DB.QueryRow(`SELECT predecessor_worker, successor_worker, note, created_at, updated_at
		FROM collab_continuity_links WHERE successor_worker = ?`, succID).
		Scan(&l.Predecessor, &l.Successor, &l.Note, &l.CreatedAt, &l.UpdatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return CollabContinuityLink{}, false, nil
	}
	if err != nil {
		return CollabContinuityLink{}, false, err
	}
	return l, true, nil
}

func (s *Store) ListCollabContinuityLinks() ([]CollabContinuityLink, error) {
	if s == nil || s.DB == nil {
		return nil, WithEffect(errors.New("store unavailable"), EffectNone)
	}
	rows, err := s.DB.Query(`SELECT predecessor_worker, successor_worker, note, created_at, updated_at
		FROM collab_continuity_links ORDER BY updated_at DESC, successor_worker ASC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []CollabContinuityLink
	for rows.Next() {
		var l CollabContinuityLink
		if err := rows.Scan(&l.Predecessor, &l.Successor, &l.Note, &l.CreatedAt, &l.UpdatedAt); err != nil {
			return nil, err
		}
		out = append(out, l)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

// InspectCollabContinuity returns a pure read-only snapshot of an owner-bound
// predecessor's work anchor, execution evidence, and pending obligations,
// strictly filtered through the successor conversation's current Principal grants.
func (s *Store) InspectCollabContinuity(p Principal, in CollabContinuityQuery) (CollabContinuitySnapshot, error) {
	return s.InspectCollabContinuityContext(context.Background(), p, in)
}

func (s *Store) InspectCollabContinuityContext(ctx context.Context, p Principal, in CollabContinuityQuery) (CollabContinuitySnapshot, error) {
	if s == nil || s.DB == nil {
		return CollabContinuitySnapshot{}, WithEffect(errors.New("store unavailable"), EffectNone)
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if p.Delegated {
		return CollabContinuitySnapshot{}, WithEffect(ErrDenied, EffectNone)
	}

	var succWorker CollabWorker
	var succPrincipal Principal
	var idState, callerActor string

	if p.IsOwner() {
		idState = "owner"
		callerActor = p.Name
		succID := strings.TrimSpace(in.Successor)
		if succID == "" {
			succID = strings.TrimSpace(in.Identity.ExplicitWorker)
		}
		if succID == "" {
			return CollabContinuitySnapshot{}, WithEffect(errors.New("owner 查询需指定 successor 工位 ID"), EffectNone)
		}
		s.Collab.mu.Lock()
		s.Collab.initLocked()
		w := s.Collab.workers[succID]
		if w != nil && w.DismissedAt == 0 {
			succWorker = *w
		}
		s.Collab.mu.Unlock()
		if succWorker.ID == "" {
			return CollabContinuitySnapshot{}, WithEffect(fmt.Errorf("继任工位「%s」不存在或已被下线移除", succID), EffectNone)
		}
		sp, err := s.CurrentPrincipalContext(ctx, Principal{Name: succWorker.Actor})
		if err != nil {
			return CollabContinuitySnapshot{}, WithEffect(err, EffectNone)
		}
		succPrincipal = sp
	} else {
		fresh, err := s.CurrentPrincipalContext(ctx, p)
		if err != nil {
			return CollabContinuitySnapshot{}, WithEffect(err, EffectNone)
		}
		res, err := s.ResolveCollabIdentityReadOnlyContext(ctx, fresh, in.Identity)
		if err != nil {
			return CollabContinuitySnapshot{}, err
		}
		if res.State != "resolved" {
			if strings.TrimSpace(in.Predecessor) != "" || strings.TrimSpace(in.Successor) != "" {
				return CollabContinuitySnapshot{}, WithEffect(ErrDenied, EffectNone)
			}
			return CollabContinuitySnapshot{
				IdentityState: "unresolved",
				Actor:         res.Actor,
			}, nil
		}
		if reqSucc := strings.TrimSpace(in.Successor); reqSucc != "" && reqSucc != res.Worker.ID {
			return CollabContinuitySnapshot{}, WithEffect(ErrDenied, EffectNone)
		}
		idState = "resolved"
		callerActor = res.Actor
		succWorker = res.Worker
		succPrincipal = fresh
	}

	link, ok, err := s.GetCollabContinuityLink(succWorker.ID)
	if err != nil {
		return CollabContinuitySnapshot{}, err
	}
	if !ok {
		if strings.TrimSpace(in.Predecessor) != "" {
			return CollabContinuitySnapshot{}, WithEffect(ErrDenied, EffectNone)
		}
		return CollabContinuitySnapshot{
			IdentityState:   idState,
			Actor:           callerActor,
			SuccessorWorker: succWorker.ID,
			Linked:          false,
		}, nil
	}
	if reqPred := strings.TrimSpace(in.Predecessor); reqPred != "" && reqPred != link.Predecessor {
		return CollabContinuitySnapshot{}, WithEffect(ErrDenied, EffectNone)
	}

	now := time.Now().UnixMilli()
	s.Collab.mu.Lock()
	s.Collab.initLocked()
	var predPtr *CollabWorker
	if pw := s.Collab.workers[link.Predecessor]; pw != nil && pw.DismissedAt == 0 {
		cp := *pw
		cp.Claims = slices.Clone(pw.Claims)
		activeWaiter := false
		for _, wt := range s.Collab.waiters {
			if wt.workerID == cp.ID && wt.listening {
				activeWaiter = true
				break
			}
		}
		inflight := s.Collab.inflight[cp.ID]
		cp.Lifecycle, _ = s.Collab.computeWorkerLifecycleLocked(&cp, activeWaiter, inflight, now)
		predPtr = &cp
	}
	s.Collab.mu.Unlock()

	linkCopy := link
	out := CollabContinuitySnapshot{
		IdentityState:   idState,
		Actor:           callerActor,
		SuccessorWorker: succWorker.ID,
		Linked:          true,
		Link:            &linkCopy,
	}
	if predPtr == nil {
		return out, nil
	}
	pred := *predPtr

	// Cross-actor succession requires collab permission on the successor client
	// before exposing predecessor conversation metadata or mailbox references.
	crossActor := pred.Actor != succPrincipal.Name
	if crossActor && !succPrincipal.AllowsCollab() && !p.IsOwner() {
		return CollabContinuitySnapshot{}, WithEffect(ErrDenied, EffectNone)
	}
	canReadCollab := !crossActor || succPrincipal.AllowsCollab()

	// 1. Predecessor work anchor (strictly excluding handle, native ID, conn ID, locator, and raw command)
	if canReadCollab {
		anchor := &ContinuityWorkerAnchor{
			WorkerID:    pred.ID,
			Actor:       pred.Actor,
			Lifecycle:   pred.Lifecycle,
			Role:        firstRoleOrAlias(pred),
			Summary:     pred.Summary,
			DoneAt:      pred.DoneAt,
			DoneSummary: truncateCollabLine(pred.DoneSummary, 320),
			LastSeenAt:  pred.LastSeenAt,
		}
		predNode := strings.TrimSpace(pred.Node)
		if predNode == "" {
			predNode = "local"
		}
		if succPrincipal.AllowsNode(predNode) {
			anchor.Node = predNode
			if pred.ExplicitCwd {
				anchor.Cwd = pred.Cwd
			}
		}
		anchor.TotalClaims = len(pred.Claims)
		if len(pred.Claims) > 0 {
			lim := min(len(pred.Claims), continuityMaxClaims)
			anchor.Claims = slices.Clone(pred.Claims[:lim])
		}
		out.Predecessor = anchor
	}

	// 2a. Active bound jobs (process jobs authorized by successor Workspace+Node; RPC jobs by Actor+Node)
	activeJobs, moreActive, err := s.continuityActiveJobs(ctx, succPrincipal, pred.ID)
	if err != nil {
		return CollabContinuitySnapshot{}, err
	}
	out.ActiveJobs = activeJobs
	out.MoreActiveJobs = moreActive
	if out.Predecessor != nil && len(activeJobs) > 0 {
		out.Predecessor.Lifecycle = "working"
	}

	// 2b. Recent terminal execution receipts (max 5, zero raw command/stdout/RPC payload)
	termJobs, moreTerm, err := s.continuityTerminalReceipts(ctx, succPrincipal, pred.ID)
	if err != nil {
		return CollabContinuitySnapshot{}, err
	}
	out.RecentTerminal = termJobs
	out.MoreTerminal = moreTerm

	// 2c. Open persistent sessions (re-verifying successor Workspace, Node, and AllowPTY grants)
	openSess, moreSess, err := s.continuityOpenSessions(ctx, succPrincipal, pred.ID)
	if err != nil {
		return CollabContinuitySnapshot{}, err
	}
	out.OpenSessions = openSess
	out.MoreOpenSessions = moreSess

	// 3. Bounded read-only pending obligations & recent outbound references on predecessor
	if canReadCollab {
		allowPeer := 0
		if succPrincipal.AllowsCollab() {
			allowPeer = 1
		}

		partyFrom := "CASE WHEN from_kind = 'owner' THEN 'owner' WHEN from_worker <> '' THEN from_worker ELSE from_actor END"
		partyTo := "CASE WHEN to_actor = 'owner' THEN 'owner' WHEN to_worker <> '' THEN to_worker ELSE to_actor END"
		if out.QueuedMessages, out.TotalQueuedMessages, err = s.queryContinuityMessages(ctx, continuityMaxPending, false,
			`SELECT id, thread_id, reply_to_id, `+partyFrom+`, kind, state, body, created_at FROM collab_messages
			 WHERE to_worker = ? AND state IN ('queued', 'inflight') AND expires_at > ? AND (? = 1 OR from_kind = 'owner')
			 ORDER BY (from_kind = 'owner') DESC, created_at ASC, rowid ASC`, pred.ID, now, allowPeer); err != nil {
			return CollabContinuitySnapshot{}, err
		}
		if out.OwnerUnacked, out.TotalOwnerUnacked, err = s.queryContinuityMessages(ctx, continuityMaxPending, false,
			`SELECT id, thread_id, reply_to_id, 'owner', kind, state, body, created_at FROM collab_messages
			 WHERE delivered_worker = ? AND from_kind = 'owner' AND state = 'delivered' AND ack_required = 1 AND replied_by_id = '' AND expires_at > ?
			 ORDER BY created_at ASC, rowid ASC`, pred.ID, now); err != nil {
			return CollabContinuitySnapshot{}, err
		}
		if out.AwaitingReplies, out.TotalAwaitingReplies, err = s.queryContinuityMessages(ctx, continuityMaxPending, false,
			`SELECT id, thread_id, reply_to_id, `+partyFrom+`, kind, state, body, created_at FROM collab_messages
			 WHERE delivered_worker = ? AND state IN ('delivered', 'acknowledged') AND replied_by_id = '' AND expires_at > ?
			 AND kind IN ('question', 'task', 'review') AND (? = 1 OR from_kind = 'owner')
			 ORDER BY created_at ASC, rowid ASC`, pred.ID, now, allowPeer); err != nil {
			return CollabContinuitySnapshot{}, err
		}
		if out.RecentOutbound, out.TotalRecentOutbound, err = s.queryContinuityMessages(ctx, continuityMaxOutbound, true,
			`SELECT id, thread_id, reply_to_id, `+partyTo+`, kind, state, body, created_at FROM collab_messages
			 WHERE from_worker = ? AND (? = 1 OR to_actor = 'owner')
			 ORDER BY created_at DESC, rowid DESC`, pred.ID, allowPeer); err != nil {
			return CollabContinuitySnapshot{}, err
		}
	}

	return out, nil
}

func (s *Store) continuityActiveJobs(ctx context.Context, succ Principal, predWorkerID string) ([]ContinuityJobRef, bool, error) {
	rows, err := s.DB.QueryContext(ctx, `SELECT id, kind, actor, node, workspace, state, created FROM (
		SELECT j.id AS id, 'exec' AS kind, j.actor AS actor, j.node AS node, j.workspace AS workspace, j.state AS state, j.created AS created
		FROM collab_task_bindings b JOIN jobs j ON j.id = b.task_id
		WHERE b.worker_id = ? AND j.persistent = 0 AND j.state IN ('starting', 'running', 'waiting_for_human')
		UNION ALL
		SELECT m.id AS id, 'rpc' AS kind, m.actor AS actor, m.node AS node, '' AS workspace, m.state AS state, m.created AS created
		FROM collab_task_bindings b JOIN mcp_jobs m ON m.id = b.task_id
		WHERE b.worker_id = ? AND m.state IN ('starting', 'running', 'waiting_for_human')
	) ORDER BY created DESC, id DESC`, predWorkerID, predWorkerID)
	if err != nil {
		return nil, false, err
	}
	defer rows.Close()

	var out []ContinuityJobRef
	for rows.Next() {
		var r ContinuityJobRef
		var actor, ws string
		if err := rows.Scan(&r.ID, &r.Kind, &actor, &r.Node, &ws, &r.State, &r.CreatedAt); err != nil {
			return nil, false, err
		}
		if r.Node == "" {
			r.Node = "local"
		}
		if !succ.AllowsNode(r.Node) {
			continue
		}
		if r.Kind == "exec" {
			if ws != "" && !succ.Allows(ws) {
				continue
			}
		} else if actor != succ.Name {
			continue
		}
		if len(out) == continuityMaxJobs {
			return out, true, nil
		}
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		return nil, false, err
	}
	return out, false, nil
}

func (s *Store) continuityTerminalReceipts(ctx context.Context, succ Principal, predWorkerID string) ([]ContinuityTerminalRef, bool, error) {
	rows, err := s.DB.QueryContext(ctx, `SELECT id, kind, actor, node, workspace, state, exit_code, effect, updated FROM (
		SELECT j.id AS id, 'exec' AS kind, j.actor AS actor, j.node AS node, j.workspace AS workspace, j.state AS state, j.exit_code AS exit_code, j.effect AS effect, j.updated AS updated
		FROM collab_task_bindings b JOIN jobs j ON j.id = b.task_id
		WHERE b.worker_id = ? AND j.persistent = 0
		UNION ALL
		SELECT m.id AS id, 'rpc' AS kind, m.actor AS actor, m.node AS node, '' AS workspace, m.state AS state, NULL AS exit_code, '' AS effect, m.updated AS updated
		FROM collab_task_bindings b JOIN mcp_jobs m ON m.id = b.task_id
		WHERE b.worker_id = ?
	) WHERE state IN ('succeeded', 'failed', 'cancelled', 'timed_out', 'lost', 'interrupted')
	ORDER BY updated DESC, id DESC`, predWorkerID, predWorkerID)
	if err != nil {
		return nil, false, err
	}
	defer rows.Close()

	var out []ContinuityTerminalRef
	for rows.Next() {
		var r ContinuityTerminalRef
		var actor, ws, eff string
		var exit sql.NullInt64
		if err := rows.Scan(&r.ID, &r.Kind, &actor, &r.Node, &ws, &r.State, &exit, &eff, &r.UpdatedAt); err != nil {
			return nil, false, err
		}
		if r.Node == "" {
			r.Node = "local"
		}
		if !succ.AllowsNode(r.Node) {
			continue
		}
		if r.Kind == "exec" {
			if ws != "" && !succ.Allows(ws) {
				continue
			}
		} else if actor != succ.Name {
			continue
		}
		if len(out) == continuityMaxTerminal {
			return out, true, nil
		}
		if exit.Valid {
			v := exit.Int64
			r.ExitCode = &v
		}
		if eff != "" {
			r.Effect = Effect(eff)
		}
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		return nil, false, err
	}
	return out, false, nil
}

func (s *Store) continuityOpenSessions(ctx context.Context, succ Principal, predWorkerID string) ([]ContinuitySessionRef, bool, error) {
	rows, err := s.DB.QueryContext(ctx, `SELECT j.id, j.node, j.workspace, j.mode, j.cwd, j.cmd_seq, j.created
		FROM collab_task_bindings b JOIN jobs j ON j.id = b.task_id
		WHERE b.worker_id = ? AND j.persistent = 1 AND j.cancel_requested = 0 AND j.state IN ('starting', 'running')
		ORDER BY j.created DESC, j.id DESC`, predWorkerID)
	if err != nil {
		return nil, false, err
	}
	defer rows.Close()

	var out []ContinuitySessionRef
	for rows.Next() {
		var r ContinuitySessionRef
		var ws string
		if err := rows.Scan(&r.ID, &r.Node, &ws, &r.Mode, &r.Cwd, &r.CmdSeq, &r.CreatedAt); err != nil {
			return nil, false, err
		}
		if r.Node == "" {
			r.Node = "local"
		}
		if !succ.AllowsNode(r.Node) {
			continue
		}
		if ws != "" && !succ.Allows(ws) {
			continue
		}
		if r.Mode == "pty" && !succ.Grants.AllowPTY {
			continue
		}
		if len(out) == continuityMaxSessions {
			return out, true, nil
		}
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		return nil, false, err
	}
	return out, false, nil
}

func (s *Store) queryContinuityMessages(ctx context.Context, limit int, partyIsTo bool, query string, args ...any) ([]ContinuityMessageRef, int, error) {
	rows, err := s.DB.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()
	var out []ContinuityMessageRef
	total := 0
	for rows.Next() {
		var r ContinuityMessageRef
		var party, body string
		if err := rows.Scan(&r.ID, &r.ThreadID, &r.ReplyToID, &party, &r.Kind, &r.State, &body, &r.CreatedAt); err != nil {
			return nil, 0, err
		}
		total++
		if len(out) < limit {
			if partyIsTo {
				r.To = party
			} else {
				r.From = party
			}
			r.Preview = truncateCollabLine(body, 160)
			out = append(out, r)
		}
	}
	if err := rows.Err(); err != nil {
		return nil, 0, err
	}
	return out, total, nil
}
