package engine

import (
	"context"
	"database/sql"
	"errors"
	"slices"
	"strings"
	"time"
)

type CollabReadOnlyIdentityInput struct {
	SessionKey     string
	CallMeta       map[string]any
	ConvHandle     string
	ExplicitWorker string
}

type CollabResolvedIdentity struct {
	State        string       `json:"identity_state"` // "resolved" | "unresolved"
	Actor        string       `json:"actor"`
	Worker       CollabWorker `json:"-"`
	Confirmed    bool         `json:"confirmed"`
	ExposeHandle bool         `json:"-"`
}

type SelfJobSummary struct {
	ID           string `json:"id"`
	Kind         string `json:"kind"` // "exec" | "rpc"
	Node         string `json:"node"`
	State        string `json:"state"`
	ResumeCursor int64  `json:"resume_cursor"`
	HasCursor    bool   `json:"has_cursor"`
	CreatedAt    int64  `json:"created_at"`
}

// SelfTerminalReceipt is evidence of a recorded execution outcome, not proof
// that a requested external effect (e.g. a release) actually happened.
type SelfTerminalReceipt struct {
	ID        string `json:"id"`
	Kind      string `json:"kind"`
	Node      string `json:"node"`
	State     string `json:"state"`
	ExitCode  *int64 `json:"exit_code,omitempty"`
	UpdatedAt int64  `json:"updated_at"`
}

type SelfSessionSummary struct {
	ID        string `json:"id"`
	Node      string `json:"node"`
	Mode      string `json:"mode"`
	Cwd       string `json:"cwd,omitempty"`
	CmdSeq    int64  `json:"cmd_seq"`
	CreatedAt int64  `json:"created_at"`
}

type SelfPendingReplySummary struct {
	ID        string `json:"id"`
	From      string `json:"from"`
	Kind      string `json:"kind"`
	Preview   string `json:"preview,omitempty"`
	CreatedAt int64  `json:"created_at"`
}

type CollabSelfSnapshot struct {
	ContinuityLinked     bool                      `json:"continuity_linked,omitempty"`
	IdentityState        string                    `json:"identity_state"` // "resolved" | "unresolved"
	Actor                string                    `json:"actor"`
	WorkerID             string                    `json:"worker_id,omitempty"`
	IdentityKind         string                    `json:"identity_kind,omitempty"`
	Handle               string                    `json:"handle,omitempty"`
	Lifecycle            string                    `json:"lifecycle,omitempty"`
	ActivityDetail       string                    `json:"activity_detail,omitempty"`
	Role                 string                    `json:"role,omitempty"`
	Summary              string                    `json:"summary,omitempty"`
	ExplicitCwd          string                    `json:"cwd,omitempty"`
	Claims               []string                  `json:"claims,omitempty"`
	TotalClaims          int                       `json:"total_claims,omitempty"`
	ActiveJobs           []SelfJobSummary          `json:"active_jobs,omitempty"`
	TotalActiveJobs      int                       `json:"total_active_jobs,omitempty"`
	RecentTerminal       []SelfTerminalReceipt     `json:"recent_terminal,omitempty"`
	MoreTerminal         bool                      `json:"more_terminal,omitempty"`
	DoneAt               int64                     `json:"done_at,omitempty"`
	DoneSummary          string                    `json:"done_summary,omitempty"`
	OpenSessions         []SelfSessionSummary      `json:"open_sessions,omitempty"`
	TotalOpenSessions    int                       `json:"total_open_sessions,omitempty"`
	UnreadCount          int                       `json:"unread_count,omitempty"`
	OwnerUnacked         []SelfPendingReplySummary `json:"owner_unacked,omitempty"`
	TotalOwnerUnacked    int                       `json:"total_owner_unacked,omitempty"`
	AwaitingReplies      []SelfPendingReplySummary `json:"awaiting_replies,omitempty"`
	TotalAwaitingReplies int                       `json:"total_awaiting_replies,omitempty"`
}

// ResolveCollabIdentityReadOnly resolves the caller's logical conversation worker
// WITHOUT allocating badges, advancing CallSeq/LastSeenAt, claiming mail, or
// inheriting identity from arbitrary job/task IDs. Shared 'mux_' bridges without
// a native session ID or valid handle strictly return State="unresolved".
func (s *Store) ResolveCollabIdentityReadOnly(p Principal, in CollabReadOnlyIdentityInput) (CollabResolvedIdentity, error) {
	return s.ResolveCollabIdentityReadOnlyContext(context.Background(), p, in)
}

func (s *Store) ResolveCollabIdentityReadOnlyContext(ctx context.Context, p Principal, in CollabReadOnlyIdentityInput) (CollabResolvedIdentity, error) {
	if s == nil || s.DB == nil || p.Delegated || p.Admin {
		return CollabResolvedIdentity{}, WithEffect(ErrDenied, EffectNone)
	}
	fresh, err := s.CurrentPrincipalContext(ctx, p)
	if err != nil {
		return CollabResolvedIdentity{}, WithEffect(err, EffectNone)
	}
	return s.resolveCollabIdentityWithFresh(fresh, in)
}

func (s *Store) resolveCollabIdentityWithFresh(fresh Principal, in CollabReadOnlyIdentityInput) (CollabResolvedIdentity, error) {
	actor := strings.TrimSpace(fresh.Name)
	if actor == "" {
		return CollabResolvedIdentity{}, WithEffect(ErrDenied, EffectNone)
	}

	now := time.Now().UnixMilli()
	connID := sanitizeSessionKey(in.SessionKey)
	convHandle := sanitizeConvHandle(in.ConvHandle)
	explicit := strings.TrimSpace(in.ExplicitWorker)
	_, nativeID, _ := extractNativeConversationID(actor, in.CallMeta)

	s.Collab.mu.Lock()
	s.Collab.initLocked()

	var resolved *CollabWorker
	confirmed := false
	exposeHandle := false

	// Priority 1: Verified host-native conversation ID
	if nativeID != "" {
		if wid, ok := s.Collab.byNative[actor+"\x00"+nativeID]; ok {
			if cand := s.Collab.workers[wid]; cand != nil && cand.Actor == actor && cand.DismissedAt == 0 {
				resolved = cand
				confirmed = true
				exposeHandle = false
			}
		}
	}

	// Priority 2: Valid conversation capability handle
	if resolved == nil && convHandle != "" {
		if wid, ok := s.Collab.byHandle[convHandle]; ok {
			if cand := s.Collab.workers[wid]; cand != nil && cand.Actor == actor && cand.DismissedAt == 0 {
				resolved = cand
				confirmed = true
				exposeHandle = true
			}
		}
	}

	// Priority 3: Dedicated non-multiplexed connection lease (NEVER 'mux_')
	if resolved == nil && connID != "" && !strings.HasPrefix(connID, "mux_") {
		if wid, ok := s.Collab.byConn[actor+"\x00"+connID]; ok {
			if cand := s.Collab.workers[wid]; cand != nil && cand.Actor == actor && cand.DismissedAt == 0 &&
				cand.NativeConvID == "" && !cand.HandleConfirmed &&
				s.Collab.isConnOnlineLocked(actor, connID, cand.LastSeenAt, now) {
				resolved = cand
				confirmed = false
				exposeHandle = true
			}
		}
	}

	if explicit != "" {
		if resolved == nil || resolved.ID != explicit {
			s.Collab.mu.Unlock()
			return CollabResolvedIdentity{}, WithEffect(ErrDenied, EffectNone)
		}
	}
	if resolved == nil {
		s.Collab.mu.Unlock()
		return CollabResolvedIdentity{
			State: "unresolved",
			Actor: actor,
		}, nil
	}

	cp := *resolved
	cp.Claims = slices.Clone(resolved.Claims)
	activeWaiter := false
	for _, wt := range s.Collab.waiters {
		if wt.workerID == cp.ID && wt.listening {
			activeWaiter = true
			break
		}
	}
	inflight := s.Collab.inflight[cp.ID]
	cp.Lifecycle, cp.ActivityDetail = s.Collab.computeWorkerLifecycleLocked(&cp, activeWaiter, inflight, now)
	s.Collab.mu.Unlock()

	return CollabResolvedIdentity{
		State:        "resolved",
		Actor:        actor,
		Worker:       cp,
		Confirmed:    confirmed,
		ExposeHandle: exposeHandle,
	}, nil
}

// InspectSelfContext returns a pure read-only continuity snapshot for the caller's
// resolved conversation worker. It performs zero state writes, re-verifies current
// Principal grants per bound object, fails closed on SQL errors, and reports
// ResumeCursor=0 for safe reread rather than guessing host receipt offsets.
func (s *Store) InspectSelfContext(p Principal, in CollabReadOnlyIdentityInput) (CollabSelfSnapshot, error) {
	if s == nil || s.DB == nil {
		return CollabSelfSnapshot{}, WithEffect(errors.New("store unavailable"), EffectNone)
	}
	fresh, err := s.CurrentPrincipal(p)
	if err != nil {
		return CollabSelfSnapshot{}, WithEffect(err, EffectNone)
	}
	res, err := s.ResolveCollabIdentityReadOnly(fresh, in)
	if err != nil {
		return CollabSelfSnapshot{}, err
	}
	if res.State != "resolved" {
		return CollabSelfSnapshot{
			IdentityState: "unresolved",
			Actor:         res.Actor,
		}, nil
	}

	w := res.Worker
	now := time.Now().UnixMilli()
	out := CollabSelfSnapshot{
		IdentityState: "resolved",
		Actor:         res.Actor,
		WorkerID:      w.ID,
		IdentityKind:  w.IdentityKind,
		Role:          firstRoleOrAlias(w),
		Summary:       w.Summary,
		DoneAt:        w.DoneAt,
		DoneSummary:   truncateCollabLine(w.DoneSummary, 320),
		TotalClaims:   len(w.Claims),
	}
	if _, linked, err := s.GetCollabContinuityLink(w.ID); err != nil {
		return CollabSelfSnapshot{}, err
	} else {
		out.ContinuityLinked = linked
	}
	if res.ExposeHandle && w.IdentityKind != "native" && w.ConvHandle != "" {
		out.Handle = w.ConvHandle
	}
	if w.ExplicitCwd {
		out.ExplicitCwd = w.Cwd
	}
	if len(w.Claims) > 0 {
		limitClaims := min(len(w.Claims), 12)
		out.Claims = slices.Clone(w.Claims[:limitClaims])
	}

	// 1. Bound active non-persistent jobs + active RPC/human mcp_jobs (re-verifying current Principal grants)
	jRows, err := s.DB.Query(`SELECT id, kind, actor, node, workspace, state, created FROM (
		SELECT j.id AS id, 'exec' AS kind, j.actor AS actor, j.node AS node, j.workspace AS workspace, j.state AS state, j.created AS created
		FROM collab_task_bindings b JOIN jobs j ON j.id = b.task_id
		WHERE b.worker_id = ? AND j.persistent = 0 AND j.state IN ('starting', 'running', 'waiting_for_human')
		UNION ALL
		SELECT m.id AS id, 'rpc' AS kind, m.actor AS actor, m.node AS node, '' AS workspace, m.state AS state, m.created AS created
		FROM collab_task_bindings b JOIN mcp_jobs m ON m.id = b.task_id
		WHERE b.worker_id = ? AND m.state IN ('starting', 'running', 'waiting_for_human')
	) ORDER BY created DESC`, w.ID, w.ID)
	if err != nil {
		return CollabSelfSnapshot{}, err
	}
	var allJobs []SelfJobSummary
	for jRows.Next() {
		var id, kind, jActor, jNode, jWs, jState string
		var created int64
		if sErr := jRows.Scan(&id, &kind, &jActor, &jNode, &jWs, &jState, &created); sErr != nil {
			jRows.Close()
			return CollabSelfSnapshot{}, sErr
		}
		if jActor != fresh.Name || !fresh.AllowsNode(jNode) {
			continue
		}
		if kind == "exec" && jWs != "" && fresh.Workspace != "" && jWs != fresh.Workspace {
			continue
		}
		allJobs = append(allJobs, SelfJobSummary{
			ID:           id,
			Kind:         kind,
			Node:         jNode,
			State:        jState,
			ResumeCursor: 0,
			HasCursor:    kind == "exec",
			CreatedAt:    created,
		})
	}
	if rErr := jRows.Err(); rErr != nil {
		jRows.Close()
		return CollabSelfSnapshot{}, rErr
	}
	jRows.Close()
	out.TotalActiveJobs = len(allJobs)
	if len(allJobs) > 10 {
		out.ActiveJobs = allJobs[:10]
	} else {
		out.ActiveJobs = allJobs
	}

	// Terminal evidence survives a host context rollback; only own bound
	// records with current grants are shown. No stdout, command or RPC payload.
	terminal, more, err := s.selfTerminalReceipts(fresh, w.ID)
	if err != nil {
		return CollabSelfSnapshot{}, err
	}
	out.RecentTerminal, out.MoreTerminal = terminal, more

	// Reconcile read-only lifecycle against live verified active jobs without mutating w
	s.Collab.mu.Lock()
	activeWaiter := false
	for _, wt := range s.Collab.waiters {
		if wt.workerID == w.ID && wt.listening {
			activeWaiter = true
			break
		}
	}
	inflight := s.Collab.inflight[w.ID]
	if len(allJobs) > 0 {
		w.ActiveJob = allJobs[0].ID
		w.State = "running"
	} else {
		w.ActiveJob = ""
		if w.State == "running" {
			w.State = "active"
		}
	}
	out.Lifecycle, out.ActivityDetail = s.Collab.computeWorkerLifecycleLocked(&w, activeWaiter, inflight, now)
	s.Collab.mu.Unlock()

	// 2. Bound open persistent PTY/stream sessions (re-verifying current Principal node & PTY grants)
	sRows, err := s.DB.Query(`SELECT j.id, j.actor, j.node, j.workspace, j.mode, j.cwd, j.cmd_seq, j.created
		FROM collab_task_bindings b JOIN jobs j ON j.id = b.task_id
		WHERE b.worker_id = ? AND j.persistent = 1 AND j.cancel_requested = 0 AND j.state IN ('starting', 'running')
		ORDER BY j.created DESC`, w.ID)
	if err != nil {
		return CollabSelfSnapshot{}, err
	}
	var allSessions []SelfSessionSummary
	for sRows.Next() {
		var id, jActor, jNode, jWs, jMode, jCwd string
		var cmdSeq, created int64
		if sErr := sRows.Scan(&id, &jActor, &jNode, &jWs, &jMode, &jCwd, &cmdSeq, &created); sErr != nil {
			sRows.Close()
			return CollabSelfSnapshot{}, sErr
		}
		if jActor != fresh.Name || !fresh.AllowsNode(jNode) {
			continue
		}
		if jWs != "" && fresh.Workspace != "" && jWs != fresh.Workspace {
			continue
		}
		if jMode == "pty" && !fresh.Grants.AllowPTY {
			continue
		}
		allSessions = append(allSessions, SelfSessionSummary{
			ID:        id,
			Node:      jNode,
			Mode:      jMode,
			Cwd:       jCwd,
			CmdSeq:    cmdSeq,
			CreatedAt: created,
		})
	}
	if rErr := sRows.Err(); rErr != nil {
		sRows.Close()
		return CollabSelfSnapshot{}, rErr
	}
	sRows.Close()
	out.TotalOpenSessions = len(allSessions)
	if len(allSessions) > 5 {
		out.OpenSessions = allSessions[:5]
	} else {
		out.OpenSessions = allSessions
	}

	// 3. Pure read-only unread count & awaiting_reply items (NO maintainCollabMessages write!)
	allowPeer := 0
	if fresh.AllowsCollab() {
		allowPeer = 1
	}
	allowBcast := 1
	if w.DoneAt > 0 {
		allowBcast = 0
	}
	normCwd := normCollabCwd(w.Cwd)
	if err := s.DB.QueryRow(`SELECT COUNT(1) FROM collab_messages
		WHERE state = 'queued' AND expires_at > ?
		AND (? = 1 OR from_kind = 'owner')
		AND (
			to_worker = ?
			OR (to_worker = '' AND to_actor = ?)
			OR (? = 1 AND to_actor = '*' AND from_worker <> ? AND (delivered_worker = '' OR delivered_worker = ?) AND (to_cwd = '' OR (? <> '' AND to_cwd = ?)))
		)`,
		now, allowPeer, w.ID, w.Actor, allowBcast, w.ID, w.ID, normCwd, normCwd,
	).Scan(&out.UnreadCount); err != nil {
		return CollabSelfSnapshot{}, err
	}

	// 3b. Unacknowledged owner messages (receipt NOT yet confirmed via collab/ack or collab/reply)
	oRows, err := s.DB.Query(`SELECT id, 'owner', kind, body, created_at
		FROM collab_messages
		WHERE delivered_worker = ?
		AND from_kind = 'owner'
		AND state = 'delivered'
		AND ack_required = 1
		AND replied_by_id = ''
		AND expires_at > ?
		ORDER BY created_at ASC, rowid ASC`,
		w.ID, now,
	)
	if err != nil {
		return CollabSelfSnapshot{}, err
	}
	var allOwnerUnacked []SelfPendingReplySummary
	for oRows.Next() {
		var item SelfPendingReplySummary
		var body string
		if sErr := oRows.Scan(&item.ID, &item.From, &item.Kind, &body, &item.CreatedAt); sErr != nil {
			oRows.Close()
			return CollabSelfSnapshot{}, sErr
		}
		item.Preview = truncateCollabLine(body, 160)
		allOwnerUnacked = append(allOwnerUnacked, item)
	}
	if rErr := oRows.Err(); rErr != nil {
		oRows.Close()
		return CollabSelfSnapshot{}, rErr
	}
	oRows.Close()
	out.TotalOwnerUnacked = len(allOwnerUnacked)
	if len(allOwnerUnacked) > 5 {
		out.OwnerUnacked = allOwnerUnacked[:5]
	} else {
		out.OwnerUnacked = allOwnerUnacked
	}

	// 3c. Messages awaiting a business reply (question/task/review; ordinary ack does NOT clear these)
	mRows, err := s.DB.Query(`SELECT id,
		CASE WHEN from_kind = 'owner' THEN 'owner' WHEN from_worker <> '' THEN from_worker ELSE from_actor END,
		kind, body, created_at
		FROM collab_messages
		WHERE delivered_worker = ?
		AND state IN ('delivered', 'acknowledged')
		AND replied_by_id = ''
		AND expires_at > ?
		AND kind IN ('question', 'task', 'review')
		AND (? = 1 OR from_kind = 'owner')
		ORDER BY created_at ASC, rowid ASC`,
		w.ID, now, allowPeer,
	)
	if err != nil {
		return CollabSelfSnapshot{}, err
	}
	var allReplies []SelfPendingReplySummary
	for mRows.Next() {
		var item SelfPendingReplySummary
		var body string
		if sErr := mRows.Scan(&item.ID, &item.From, &item.Kind, &body, &item.CreatedAt); sErr != nil {
			mRows.Close()
			return CollabSelfSnapshot{}, sErr
		}
		item.Preview = truncateCollabLine(body, 160)
		allReplies = append(allReplies, item)
	}
	if rErr := mRows.Err(); rErr != nil {
		mRows.Close()
		return CollabSelfSnapshot{}, rErr
	}
	mRows.Close()
	out.TotalAwaitingReplies = len(allReplies)
	if len(allReplies) > 5 {
		out.AwaitingReplies = allReplies[:5]
	} else {
		out.AwaitingReplies = allReplies
	}
	return out, nil
}

// selfTerminalReceipts intentionally reuses the durable jobs/bindings ledger.
// Filter before applying the visible bound; never infer a task's business success.
func (s *Store) selfTerminalReceipts(p Principal, workerID string) ([]SelfTerminalReceipt, bool, error) {
	const limit = 5
	rows, e := s.DB.Query(`SELECT id,kind,node,workspace,state,exit_code,updated FROM (
 SELECT j.id AS id,'exec' AS kind,j.node AS node,j.workspace AS workspace,j.state AS state,j.exit_code AS exit_code,j.updated AS updated
 FROM collab_task_bindings b JOIN jobs j ON j.id=b.task_id WHERE b.worker_id=? AND j.actor=? AND j.persistent=0
 UNION ALL
 SELECT m.id AS id,'rpc' AS kind,m.node AS node,'' AS workspace,m.state AS state,NULL AS exit_code,m.updated AS updated
 FROM collab_task_bindings b JOIN mcp_jobs m ON m.id=b.task_id WHERE b.worker_id=? AND m.actor=?
 ) WHERE state IN ('succeeded','failed','cancelled','timed_out','lost','interrupted') ORDER BY updated DESC,id DESC`, workerID, p.Name, workerID, p.Name)
	if e != nil {
		return nil, false, e
	}
	defer rows.Close()
	var out []SelfTerminalReceipt
	for rows.Next() {
		var r SelfTerminalReceipt
		var ws string
		var exit sql.NullInt64
		if e = rows.Scan(&r.ID, &r.Kind, &r.Node, &ws, &r.State, &exit, &r.UpdatedAt); e != nil {
			return nil, false, e
		}
		if !p.AllowsNode(r.Node) || r.Kind == "exec" && ws != "" && !p.Allows(ws) {
			continue
		}
		if len(out) == limit {
			return out, true, nil
		}
		if r.Node == "" {
			r.Node = "local"
		}
		if exit.Valid {
			v := exit.Int64
			r.ExitCode = &v
		}
		out = append(out, r)
	}
	if e = rows.Err(); e != nil {
		return nil, false, e
	}
	return out, false, nil
}
