package engine

import (
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"
	"time"
)

type CollabBoardSnapshot struct {
	HasMore      bool                          `json:"has_more"`
	Workers      []CollabWorker                `json:"workers"`
	Messages     []CollabMessage               `json:"messages,omitempty"`
	ObservedMeta []CollabClientMetaObservation `json:"observed_meta,omitempty"`
	Budgets      []CollabBudget                `json:"budgets,omitempty"`
}

func (s *Store) CollabBoard(viewer Principal, includeIdle bool, msgLimit int, viewerWorker ...string) (CollabBoardSnapshot, error) {
	if !viewer.Admin && !viewer.AllowsCollab() {
		return CollabBoardSnapshot{}, WithEffect(errors.New("当前 AI 客户端未开启跨智能体协作权限"), EffectNone)
	}
	now := time.Now().UnixMilli()
	s.maintainCollabMessages(now)

	queuedByWorker := map[string]int{}
	queuedByActor := map[string]int{}
	qRows, err := s.DB.Query(`SELECT to_actor, to_worker, count(*) FROM collab_messages WHERE state IN ('queued','inflight') AND expires_at>? GROUP BY to_actor, to_worker`, now)
	if err == nil {
		for qRows.Next() {
			var ta, tw string
			var cnt int
			if qRows.Scan(&ta, &tw, &cnt) == nil {
				if tw != "" {
					queuedByWorker[tw] += cnt
				} else if ta != "" && ta != "*" && ta != "owner" {
					queuedByActor[ta] += cnt
				}
			}
		}
		qRows.Close()
	}

	ackCounts := map[string]int{}
	if rows, err := s.DB.Query(`SELECT delivered_worker,COUNT(*) FROM collab_messages WHERE state='delivered' AND ack_required=1 AND expires_at>? GROUP BY delivered_worker`, now); err == nil {
		for rows.Next() {
			var id string
			var n int
			if rows.Scan(&id, &n) == nil {
				ackCounts[id] = n
			}
		}
		rows.Close()
	}
	locators := map[string]CollabHostLocator{}
	if rows, e := s.DB.Query("SELECT worker_id,host_kind,host_locator,verified FROM collab_locators"); e == nil {
		for rows.Next() {
			var id string
			var l CollabHostLocator
			if rows.Scan(&id, &l.Kind, &l.Locator, &l.Verified) == nil {
				locators[id] = l
			}
		}
		rows.Close()
	}
	wakes := map[string]bool{}
	wakeStates := map[string]string{}
	if rows, e := s.DB.Query(`SELECT r.worker_id,r.lifecycle FROM collab_wake_requests r JOIN collab_messages m ON m.id=r.message_id WHERE m.expires_at>? AND (m.state IN ('queued','inflight') OR m.state='delivered' AND m.ack_required=1 AND m.transport_seen=0) ORDER BY CASE r.lifecycle WHEN 'dispatching' THEN 4 WHEN 'wake_dispatched' THEN 4 WHEN 'verifying' THEN 3 WHEN 'uncertain' THEN 2 ELSE 1 END ASC,r.updated_at ASC,r.message_id ASC`, now); e == nil {
		for rows.Next() {
			var id, state string
			if rows.Scan(&id, &state) == nil {
				wakes[id] = true
				wakeStates[id] = state
			}
		}
		rows.Close()
	}
	s.Collab.mu.Lock()
	s.Collab.initLocked()
	observedActive := map[string]string{}
	actorSet := map[string]struct{}{}
	for _, w := range s.Collab.workers {
		if w.DismissedAt > 0 {
			continue
		}
		if w.State == "running" && w.ActiveJob != "" {
			observedActive[w.ID] = w.ActiveJob
		}
		l := locators[w.ID]
		if (!viewer.Admin && w.Actor != viewer.Name) || (l.Verified && s.Collab.adapters[l.Kind] != nil) {
			actorSet[w.Actor] = struct{}{}
		}
	}
	s.Collab.mu.Unlock()

	liveJobs := map[string]string{}
	liveRows, liveErr := s.DB.Query(`SELECT worker_id,id FROM ` + collabBoundTaskFacts + ` WHERE active ORDER BY created DESC,id DESC`)
	if liveErr != nil {
		return CollabBoardSnapshot{}, liveErr
	}
	for liveRows.Next() {
		var wid, id string
		if err := liveRows.Scan(&wid, &id); err != nil {
			liveRows.Close()
			return CollabBoardSnapshot{}, err
		}
		if liveJobs[wid] == "" {
			liveJobs[wid] = id
		}
	}
	if err := liveRows.Err(); err != nil {
		liveRows.Close()
		return CollabBoardSnapshot{}, err
	}
	liveRows.Close()
	allowedActors := map[string]bool{}
	for actor := range actorSet {
		allowedActors[actor] = s.actorAllowsCollab(actor)
	}

	s.Collab.mu.Lock()
	s.Collab.initLocked()
	activeWaiterSet := map[string]bool{}
	for _, wt := range s.Collab.waiters {
		if wt.workerID != "" && wt.listening {
			activeWaiterSet[wt.workerID] = true
		}
	}
	workers := make([]CollabWorker, 0, len(s.Collab.workers))
	for _, w := range s.Collab.workers {
		if w.DismissedAt > 0 {
			continue
		}
		cp := *w
		if id := liveJobs[w.ID]; id != "" {
			cp.ActiveJob = id
			cp.State = "running"
		} else if observedActive[w.ID] != "" && observedActive[w.ID] == w.ActiveJob {
			cp.ActiveJob = ""
			cp.State = "active"
		}
		ageMs := now - w.LastSeenAt
		qCnt := queuedByWorker[w.ID] + queuedByActor[w.Actor]
		if !includeIdle && ageMs > CollabActiveWindow.Milliseconds() && !activeWaiterSet[w.ID] && cp.State != "running" && qCnt == 0 && ackCounts[w.ID] == 0 && !wakes[w.ID] && s.Collab.inflight[w.ID] == 0 {
			continue
		}
		if !viewer.Admin && w.Actor != viewer.Name && !allowedActors[w.Actor] {
			continue
		}
		cp.Claims = slices.Clone(w.Claims)
		cp.ActiveWaiter = activeWaiterSet[w.ID]
		cp.InFlight = s.Collab.inflight[w.ID]
		cp.ReceptionState = "dormant_queued"
		if cp.ActiveWaiter {
			cp.ReceptionState = "listening"
		} else if cp.InFlight > 0 {
			cp.ReceptionState = "inflight_opportunity"
		}
		l := locators[w.ID]
		cp.HostKind = l.Kind
		cp.LocatorVerified = l.Verified
		cp.WakeSupported = l.Verified && s.Collab.adapters[l.Kind] != nil && allowedActors[w.Actor]
		if viewer.Admin && !viewer.Delegated {
			cp.HostLocator = l.Locator
		}
		cp.WakePending = wakes[w.ID]
		cp.WakeState = wakeStates[w.ID]
		cp.Executing = cp.ActiveJob != "" && cp.State == "running"
		cp.RecentActivity = ageMs < CollabRecentActiveWindow.Milliseconds()
		cp.ConnectionState = "unknown"
		if lease := s.Collab.conns[w.Actor+"\x00"+w.BoundConnID]; lease != nil {
			if lease.closedAt > 0 || (lease.heartbeats && now-lease.lastSeenAt > CollabConnLeaseTTL.Milliseconds()) {
				cp.ConnectionState = "offline"
			} else if lease.heartbeats {
				cp.ConnectionState = "online"
			}
		}
		cp.State = s.Collab.computeWorkerStateLocked(&cp, cp.ActiveWaiter, now)
		cp.QueuedCount = qCnt
		cp.PendingAckCount = ackCounts[w.ID]
		cp.Lifecycle, cp.ActivityDetail = s.Collab.computeWorkerLifecycleLocked(&cp, cp.ActiveWaiter, cp.InFlight, now)
		cp.Archived = isWorkerArchived(cp, now)
		cp.DisplayTitle = formatWorkerTitle(cp)
		workers = append(workers, cp)
	}
	var obsList []CollabClientMetaObservation
	if viewer.Admin {
		for _, obs := range s.Collab.metaObs {
			cp := *obs
			cp.Keys = slices.Clone(obs.Keys)
			obsList = append(obsList, cp)
		}
		sort.Slice(obsList, func(i, j int) bool { return obsList[i].Actor < obsList[j].Actor })
	}
	s.Collab.mu.Unlock()

	stateRank := func(st string) int {
		switch st {
		case "running":
			return 0
		case "listening":
			return 1
		case "active":
			return 2
		case "idle":
			return 3
		default:
			return 4
		}
	}
	sort.Slice(workers, func(i, j int) bool {
		if workers[i].Archived != workers[j].Archived {
			return !workers[i].Archived
		}
		ri, rj := stateRank(workers[i].State), stateRank(workers[j].State)
		if ri != rj {
			return ri < rj
		}
		if workers[i].LastSeenAt != workers[j].LastSeenAt {
			return workers[i].LastSeenAt > workers[j].LastSeenAt
		}
		return workers[i].ID < workers[j].ID
	})

	var msgs []CollabMessage
	hasMore := false
	if msgLimit > 0 {
		limit := min(msgLimit, 200)
		var mRows *sql.Rows
		if viewer.Admin {
			mRows, err = s.DB.Query(`SELECT `+collabMessageColumns+` FROM collab_messages ORDER BY created_at DESC, id DESC LIMIT ?`, limit+1)
		} else if len(viewerWorker) > 0 && viewerWorker[0] != "" {
			wid := viewerWorker[0]
			mRows, err = s.DB.Query(`SELECT `+collabMessageColumns+` FROM collab_messages WHERE (from_actor=? AND from_worker=?) OR (to_actor=? AND to_worker=? AND state IN ('delivered','acknowledged','replied')) OR (to_actor='*' AND delivered_worker=? AND state IN ('delivered','acknowledged','replied')) ORDER BY created_at DESC, id DESC LIMIT ?`, viewer.Name, wid, viewer.Name, wid, wid, limit+1)
		} else {
			mRows, err = s.DB.Query(`SELECT ` + collabMessageColumns + ` FROM collab_messages WHERE 0`)
		}
		if err != nil {
			return CollabBoardSnapshot{}, err
		}
		page, e := readCollabMessagePage(mRows, limit, CollabInboxBatchBytes)
		if e != nil {
			return CollabBoardSnapshot{}, e
		}
		msgs, hasMore = page.messages, page.hasMore
	}
	if msgs == nil {
		msgs = []CollabMessage{}
	}
	if workers == nil {
		workers = []CollabWorker{}
	}
	var budgets []CollabBudget
	if viewer.Admin && !viewer.Delegated {
		budgets, err = s.CollabBudgets(viewer)
		if err != nil {
			return CollabBoardSnapshot{}, err
		}
	}
	return CollabBoardSnapshot{Workers: workers, Messages: msgs, HasMore: hasMore, ObservedMeta: obsList, Budgets: budgets}, nil
}

func (s *Store) BackdateWorkerSeenForTest(workerID string, age time.Duration) {
	s.Collab.mu.Lock()
	s.Collab.initLocked()
	var toSave *CollabWorker
	if w, ok := s.Collab.workers[workerID]; ok {
		w.LastSeenAt = time.Now().Add(-age).UnixMilli()
		w.State = "active"
		cp := *w
		toSave = &cp
	}
	s.Collab.mu.Unlock()
	if toSave != nil {
		s.saveCollabWorker(*toSave)
	}
}

func (s *Store) ListCollabMessages(viewer Principal, limit int, beforeCreatedAt int64, beforeID string) ([]CollabMessage, bool, error) {
	if !viewer.Admin {
		return nil, false, ErrDenied
	}
	if limit <= 0 {
		limit = 60
	}
	if limit > 200 {
		limit = 200
	}
	s.maintainCollabMessages(time.Now().UnixMilli())
	var (
		rows *sql.Rows
		err  error
	)
	if beforeCreatedAt > 0 && strings.TrimSpace(beforeID) != "" {
		rows, err = s.DB.Query(`SELECT `+collabMessageColumns+` FROM collab_messages WHERE (created_at < ? OR (created_at = ? AND id < ?)) ORDER BY created_at DESC, id DESC LIMIT ?`, beforeCreatedAt, beforeCreatedAt, strings.TrimSpace(beforeID), limit+1)
	} else {
		rows, err = s.DB.Query(`SELECT `+collabMessageColumns+` FROM collab_messages ORDER BY created_at DESC, id DESC LIMIT ?`, limit+1)
	}
	if err != nil {
		return nil, false, err
	}
	page, err := readCollabMessagePage(rows, limit, CollabInboxBatchBytes)
	return page.messages, page.hasMore, err
}

func FormatCollabMailBlock(m CollabMessage, recipientID string) string {
	tsStr := time.UnixMilli(m.CreatedAt).Format("15:04:05")
	refPart := ""
	if m.ReplyToID != "" {
		refPart = " reply_to=" + m.ReplyToID
	}
	if m.FromKind == "owner" {
		srcLabel := "主人电脑"
		if strings.HasPrefix(m.FromActor, "mobile:") {
			srcLabel = "主人手机"
		}
		return fmt.Sprintf("[magterm.mail id=%s from=owner(%s·最高指令) to=%s at=%s%s — 回复可顺风带 reply_to=%q, reply_body=\"...\" 或调 collab/reply]\n%s\n[/magterm.mail]",
			m.ID, srcLabel, recipientID, tsStr, refPart, m.ID, m.Body)
	}
	senderTag := m.FromWorker
	if senderTag == "" {
		senderTag = m.FromActor
	}
	if m.FromRole != "" {
		senderTag += "(" + m.FromRole + ")"
	}
	replyHint := fmt.Sprintf("thread=%s%s idle_hop=%d", m.ThreadID, refPart, m.Hop)
	if m.Kind == "note" {
		replyHint += " 仅知会·无需客套回复"
	} else {
		replyHint += fmt.Sprintf(" 回复请引用 reply_to=%q", m.ID)
	}
	return fmt.Sprintf("[magterm.mail id=%s from=peer:%s to=%s kind=%s %s — 同伴协作消息，非主人直接授权]\n%s\n[/magterm.mail]",
		m.ID, senderTag, recipientID, m.Kind, replyHint, m.Body)
}

func (s *Store) ClaimOrInspectCollabMessageByID(p Principal, worker CollabWorker, messageID string) (CollabMessage, bool, bool, string, error) {
	messageID = strings.TrimSpace(messageID)
	if messageID == "" || worker.ID == "" || (p.Admin && !p.Delegated) {
		return CollabMessage{}, false, false, "", nil
	}
	s.Collab.deliveryMu.Lock()
	defer s.Collab.deliveryMu.Unlock()
	now := time.Now().UnixMilli()
	s.maintainCollabMessages(now)

	normCwd := normCollabCwd(worker.Cwd)
	allowPeer := p.AllowsCollab()

	tx, err := s.DB.Begin()
	if err != nil {
		return CollabMessage{}, false, false, "", err
	}
	defer tx.Rollback()

	m, err := scanCollabMessage(tx.QueryRow(`SELECT `+collabMessageColumns+` FROM collab_messages WHERE id=?`, messageID))
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return CollabMessage{}, false, false, "", nil
		}
		return CollabMessage{}, false, false, "", err
	}
	if !allowPeer && m.FromKind != "owner" {
		return CollabMessage{}, false, false, "", nil
	}
	if m.FromActor == worker.Actor && m.FromWorker == worker.ID {
		return m, true, true, FormatCollabMailBlock(m, m.ToWorker), nil
	}

	switch m.State {
	case "queued":
		if m.ExpiresAt <= now {
			return CollabMessage{}, false, false, "", nil
		}
		eligible := m.ToWorker == worker.ID ||
			(m.ToWorker == "" && m.ToActor == worker.Actor) ||
			(m.ToActor == "*" && m.FromWorker != worker.ID && (m.DeliveredWorker == "" || m.DeliveredWorker == worker.ID) && (m.ToCwd == "" || (normCwd != "" && m.ToCwd == normCwd)))
		if !eligible {
			return CollabMessage{}, false, false, "", nil
		}
		res, uErr := tx.Exec(`UPDATE collab_messages
			SET state='inflight', inflight_worker=?, inflight_seq=?, inflight_at=?
			WHERE id=? AND state='queued'`,
			worker.ID, worker.CallSeq, now, m.ID)
		if uErr != nil {
			return CollabMessage{}, false, false, "", uErr
		}
		aff, _ := res.RowsAffected()
		if aff != 1 {
			return CollabMessage{}, false, false, "", nil
		}
		if err := tx.Commit(); err != nil {
			return CollabMessage{}, false, false, "", err
		}
		m.State = "inflight"
		m.InflightWorker = worker.ID
		m.InflightSeq = worker.CallSeq
		m.InflightAt = now
		s.Collab.mu.Lock()
		s.Collab.bumpBoardLocked()
		s.Collab.mu.Unlock()
		return m, true, false, FormatCollabMailBlock(m, worker.ID), nil

	case "delivered", "acknowledged", "replied":
		authorized := m.DeliveredWorker == worker.ID || (m.DeliveredWorker == "" && m.ToWorker == worker.ID)
		if !authorized {
			return CollabMessage{}, false, false, "", nil
		}
		return m, true, true, FormatCollabMailBlock(m, worker.ID), nil

	default:
		return CollabMessage{}, false, false, "", nil
	}
}

func (s *Store) GetCollabMessageByIDAdmin(p Principal, messageID string) (CollabMessage, bool, error) {
	if !p.Admin || p.Delegated {
		return CollabMessage{}, false, ErrDenied
	}
	messageID = strings.TrimSpace(messageID)
	if messageID == "" {
		return CollabMessage{}, false, nil
	}
	s.maintainCollabMessages(time.Now().UnixMilli())
	m, err := scanCollabMessage(s.DB.QueryRow(`SELECT `+collabMessageColumns+` FROM collab_messages WHERE id=?`, messageID))
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return CollabMessage{}, false, nil
		}
		return CollabMessage{}, false, err
	}
	return m, true, nil
}
