package engine

import (
	"database/sql"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"
)

func (s *Store) RegisterCollabWaiter(actor, workerID, cwd string, listening bool) (<-chan struct{}, func(), <-chan struct{}) {
	ch := make(chan struct{})
	stop := make(chan struct{})
	if actor == "" {
		return ch, func() {}, stop
	}
	normCwd := normCollabCwd(cwd)
	s.Collab.deliveryMu.Lock()
	defer s.Collab.deliveryMu.Unlock()
	s.Collab.mu.Lock()
	s.Collab.initLocked()
	s.Collab.nextWaiterSeq++
	seq := s.Collab.nextWaiterSeq
	s.Collab.waiters[seq] = &collabWaiter{
		actor:     actor,
		workerID:  workerID,
		cwd:       normCwd,
		listening: listening,
		stop:      stop,
		ch:        ch,
	}
	if listening && workerID != "" {
		s.Collab.bumpBoardLocked()
	}
	s.Collab.mu.Unlock()

	var once sync.Once
	cleanup := func() {
		once.Do(func() {
			s.Collab.deliveryMu.Lock()
			s.Collab.mu.Lock()
			delete(s.Collab.waiters, seq)
			if listening && workerID != "" {
				s.Collab.bumpBoardLocked()
			}
			s.Collab.mu.Unlock()
			s.Collab.deliveryMu.Unlock()
			if listening && workerID != "" && !s.HasDedicatedCollabWaiter(workerID) {
				var pending int
				_ = s.DB.QueryRow(`SELECT COUNT(*) FROM collab_messages WHERE state='queued' AND expires_at>? AND (to_worker=? OR (to_worker='' AND to_actor=?))`, time.Now().UnixMilli(), workerID, actor).Scan(&pending)
				if pending > 0 {
					s.notifyCollabTarget(actor, workerID, "", "")
				}
			}
		})
	}
	return ch, cleanup, stop
}

func (s *Store) notifyCollabTarget(toActor, toWorker, toCwd, excludeWorker string) int {
	normCwd := normCollabCwd(toCwd)
	s.Collab.deliveryMu.Lock()
	defer s.Collab.deliveryMu.Unlock()
	s.Collab.mu.Lock()
	defer s.Collab.mu.Unlock()
	s.Collab.initLocked()
	matched := func(w *collabWaiter) bool {
		if excludeWorker != "" && w.workerID == excludeWorker {
			return false
		}
		switch {
		case toWorker != "":
			return w.workerID == toWorker
		case toActor == "*":
			return normCwd == "" || (w.cwd != "" && w.cwd == normCwd)
		default:
			return toActor != "" && toActor != "owner" && w.actor == toActor
		}
	}
	preferred := map[string]bool{}
	for _, w := range s.Collab.waiters {
		if w.listening && matched(w) {
			preferred[w.workerID] = true
		}
	}
	woke := 0
	for _, w := range s.Collab.waiters {
		if !matched(w) || (!w.listening && preferred[w.workerID]) {
			continue
		}
		if !w.notified {
			close(w.ch)
			w.notified = true
		}
		woke++
	}
	s.Collab.bumpBoardLocked()
	return woke
}

func (s *Store) SetCollabListenIntent(id string, want bool) {
	if id == "" {
		return
	}
	s.Collab.deliveryMu.Lock()
	defer s.Collab.deliveryMu.Unlock()
	s.Collab.mu.Lock()
	defer s.Collab.mu.Unlock()
	s.Collab.initLocked()
	if want {
		s.Collab.listenIntent[id] = time.Now().Add(2 * time.Minute).UnixMilli()
		return
	}
	delete(s.Collab.listenIntent, id)
	for k, wt := range s.Collab.waiters {
		if wt.workerID == id && wt.listening {
			close(wt.stop)
			delete(s.Collab.waiters, k)
		}
	}
	s.Collab.bumpBoardLocked()
}

func (s *Store) CollabControlHint(w CollabWorker, allowPeer bool) string {
	if w.ID == "" {
		return ""
	}
	s.Collab.mu.Lock()
	defer s.Collab.mu.Unlock()
	s.Collab.initLocked()
	now := time.Now().UnixMilli()
	var hints []string
	for _, wt := range s.Collab.waiters {
		if wt.workerID == w.ID && wt.listening {
			delete(s.Collab.controlSent, w.ID+"/wait")
			return ""
		}
	}
	if w.IdentityKind == "connection" && !w.HandleConfirmed && w.ConvHandle != "" {
		key := w.ID + "/identity"
		if now-s.Collab.controlSent[key] >= 60000 {
			s.Collab.controlSent[key] = now
			hints = append(hints, "identity=connection_only action=echo_current_handle_on_next_call")
		}
	}
	if allowPeer && s.Collab.listenIntent[w.ID] > now {
		key := w.ID + "/wait"
		if now-s.Collab.controlSent[key] >= 60000 {
			s.Collab.controlSent[key] = now
			hints = append(hints, "listener=offline action=resume_wait_while_working_if_host_supports_parallel_results")
		}
	}
	if len(hints) == 0 {
		return ""
	}
	return "[magterm.control] " + strings.Join(hints, "; ")
}

func (s *Store) HasOrdinaryCollabWaiter(workerID string) bool {
	s.Collab.mu.Lock()
	defer s.Collab.mu.Unlock()
	for _, w := range s.Collab.waiters {
		if w.workerID == workerID && !w.listening && !w.notified {
			return true
		}
	}
	return false
}

func (s *Store) HasDedicatedCollabWaiter(workerID string) bool {
	s.Collab.mu.Lock()
	defer s.Collab.mu.Unlock()
	for _, w := range s.Collab.waiters {
		if w.workerID == workerID && w.listening {
			return true
		}
	}
	return false
}

func (s *Store) HasPendingCollabMail(p Principal, worker CollabWorker) bool {
	if worker.Actor == "" || (p.Admin && !p.Delegated) || s.HasDedicatedCollabWaiter(worker.ID) {
		return false
	}
	now := time.Now().UnixMilli()
	s.maintainCollabMessages(now)
	normCwd := normCollabCwd(worker.Cwd)
	peerAllowed := p.AllowsCollab()
	var cnt int
	q := `SELECT count(*) FROM collab_messages
		WHERE state='queued' AND expires_at>?
		AND (? = 1 OR from_kind = 'owner')
		AND (
			to_worker = ?
			OR (to_worker = '' AND to_actor = ?)
			OR (to_actor = '*' AND from_worker <> ? AND (delivered_worker='' OR delivered_worker=?) AND (to_cwd = '' OR (? <> '' AND to_cwd = ?)))
		)`
	allowInt := 0
	if peerAllowed {
		allowInt = 1
	}
	_ = s.DB.QueryRow(q, now, allowInt, worker.ID, worker.Actor, worker.ID, worker.ID, normCwd, normCwd).Scan(&cnt)
	return cnt > 0
}

func (s *Store) FinalizeCollabClaims(claims []CollabMessage, workerID string, aborted bool) {
	changed := false
	for _, m := range claims {
		var res sql.Result
		var err error
		if aborted {
			res, err = s.DB.Exec(`UPDATE collab_messages SET state='queued', inflight_worker='', inflight_seq=0, inflight_at=0 WHERE id=? AND state='inflight' AND inflight_worker=? AND inflight_seq=?`, m.ID, workerID, m.InflightSeq)
		} else {
			dseq := s.NextCollabCausalSeq()
			res, err = s.DB.Exec(`UPDATE collab_messages SET state='delivered', delivered_at=?, delivered_worker=?, delivered_seq=?, ack_required=1, transport_seen=0,
     to_worker=CASE WHEN to_worker='' AND to_actor<>'*' THEN ? ELSE to_worker END
     WHERE id=? AND state='inflight' AND inflight_worker=? AND inflight_seq=?`, time.Now().UnixMilli(), workerID, dseq, workerID, m.ID, workerID, m.InflightSeq)
		}
		if err != nil {
			s.recordCollabDBError("finalize_claim:"+m.ID, err)
			continue
		}
		n, err := res.RowsAffected()
		if err != nil {
			s.recordCollabDBError("finalize_claim_rows:"+m.ID, err)
			continue
		}
		if n > 0 {
			changed = true
		}
	}
	if changed {
		s.Collab.mu.Lock()
		s.Collab.bumpBoardLocked()
		s.Collab.mu.Unlock()
	}
}

func (s *Store) checkCollisionRadar(p Principal, self CollabWorker) string {
	if !p.AllowsCollab() || self.ID == "" || self.Cwd == "" {
		return ""
	}
	now := time.Now().UnixMilli()
	type peerHit struct {
		id          string
		role        string
		cmd         string
		claims      []string
		doneSummary string
	}
	var hits []peerHit

	s.Collab.mu.Lock()
	s.Collab.initLocked()
	for k, ts := range s.Collab.radarSent {
		if now-ts > CollabRadarCooldown.Milliseconds() {
			delete(s.Collab.radarSent, k)
		}
	}
	for _, other := range s.Collab.workers {
		if other.ID == self.ID || other.DismissedAt > 0 || other.Node != self.Node {
			continue
		}
		if other.DoneAt > 0 {
			if now-other.DoneAt <= CollabRadarActiveWindow.Milliseconds() && other.Cwd != "" && other.Cwd == self.Cwd {
				dedupKey := fmt.Sprintf("%s->%s@done:%d", self.ID, other.ID, other.DoneAt)
				if _, ok := s.Collab.radarSent[dedupKey]; !ok {
					hits = append(hits, peerHit{id: other.ID, role: firstRoleOrAlias(*other), doneSummary: other.DoneSummary})
					s.Collab.radarSent[dedupKey] = now
				}
			}
			continue
		}
		if now-other.LastSeenAt > CollabRadarActiveWindow.Milliseconds() || !s.Collab.isConnOnlineLocked(other.Actor, other.BoundConnID, other.LastSeenAt, now) {
			continue
		}
		if !isWorkerOnboarded(other) && !other.ExplicitCwd {
			continue
		}
		sameCwd := other.Cwd != "" && other.Cwd == self.Cwd
		touchedClaim := false
		for _, cl := range other.Claims {
			if cl != "" && strings.Contains(self.LastCommand, cl) {
				touchedClaim = true
				break
			}
		}
		if !sameCwd && !touchedClaim {
			continue
		}
		dedupKey := self.ID + "->" + other.ID + "@" + self.Cwd + ":" + other.Role + ":" + strings.Join(other.Claims, ",")
		if last, ok := s.Collab.radarSent[dedupKey]; ok && now-last < CollabRadarCooldown.Milliseconds() {
			continue
		}
		hits = append(hits, peerHit{
			id:     other.ID,
			role:   firstRoleOrAlias(*other),
			cmd:    other.LastCommand,
			claims: slices.Clone(other.Claims),
		})
		s.Collab.radarSent[dedupKey] = now
	}
	s.Collab.mu.Unlock()

	if len(hits) == 0 {
		return ""
	}
	var lines []string
	for _, h := range hits {
		if !s.actorAllowsCollab(strings.SplitN(h.id, "#", 2)[0]) {
			continue
		}
		desc := h.id
		if h.role != "" {
			desc += "(" + h.role + ")"
		}
		if h.doneSummary != "" {
			lines = append(lines, fmt.Sprintf("[magterm.radar] 同目录同伴 %s 已完工交班：%q。", desc, h.doneSummary))
			continue
		}
		extra := ""
		if len(h.claims) > 0 {
			extra = " 声明关注=[" + strings.Join(h.claims, ", ") + "]"
		} else if h.cmd != "" {
			extra = " 最近动作=" + fmt.Sprintf("%q", truncateCollabLine(h.cmd, 48))
		}
		lines = append(lines, fmt.Sprintf("[magterm.radar] 同目录同伴 %s 活跃于 %s%s；如需协调可 collab/send to=%q", desc, self.Cwd, extra, h.id))
	}
	return strings.Join(lines, "\n")
}

func (s *Store) ClaimPiggybackEnvelope(p Principal, worker CollabWorker, includeRadar bool) ([]CollabMessage, string, error) {
	return s.claimCollabEnvelope(p, worker, collabDeliveryPolicy{radar: includeRadar, limit: CollabMaxBatchDeliver, bytes: CollabPiggybackBytes})
}

// ClaimPiggybackEnvelopeParts is ClaimPiggybackEnvelope with the non-urgent
// collision-radar lines returned separately from the mail banner.
func (s *Store) ClaimPiggybackEnvelopeParts(p Principal, worker CollabWorker, includeRadar bool) (claimed []CollabMessage, banner, radar string, err error) {
	claimed, banner, err = s.claimCollabEnvelope(p, worker, collabDeliveryPolicy{radar: includeRadar, limit: CollabMaxBatchDeliver, bytes: CollabPiggybackBytes, radarOut: &radar})
	return claimed, banner, radar, err
}

func (s *Store) ClaimWaitEnvelope(p Principal, worker CollabWorker) ([]CollabMessage, string, error) {
	return s.claimCollabEnvelope(p, worker, collabDeliveryPolicy{dedicated: true, explicit: true, limit: CollabMaxExplicitDeliver, bytes: CollabInboxBatchBytes})
}

func (s *Store) ClaimInboxEnvelope(p Principal, worker CollabWorker) ([]CollabMessage, string, error) {
	return s.claimCollabEnvelope(p, worker, collabDeliveryPolicy{explicit: true, limit: CollabMaxExplicitDeliver, bytes: CollabInboxBatchBytes})
}

type collabDeliveryPolicy struct {
	radar, dedicated, explicit bool
	limit, bytes               int
	// radarOut, when set, receives the collision-radar lines instead of them
	// being joined into the mail banner, so callers never re-parse mail text.
	radarOut *string
}

func (s *Store) claimCollabEnvelope(p Principal, worker CollabWorker, policy collabDeliveryPolicy) ([]CollabMessage, string, error) {
	s.Collab.deliveryMu.Lock()
	defer s.Collab.deliveryMu.Unlock()
	if policy.dedicated != s.HasDedicatedCollabWaiter(worker.ID) {
		return nil, "", nil
	}
	if worker.ID == "" || (p.Admin && !p.Delegated) {
		return nil, "", nil
	}
	now := time.Now().UnixMilli()
	s.maintainCollabMessages(now)

	normCwd := normCollabCwd(worker.Cwd)
	allowInt := 0
	if p.AllowsCollab() {
		allowInt = 1
	}

	tx, err := s.DB.Begin()
	if err != nil {
		return nil, "", err
	}
	defer tx.Rollback()

	maxAutoBytes := 0
	if !policy.explicit {
		maxAutoBytes = policy.bytes
	}
	rows, err := tx.Query(`SELECT `+collabMessageColumns+`
		FROM collab_messages
		WHERE state='queued' AND expires_at>?
		AND (? = 1 OR from_kind = 'owner')
		AND (? = 0 OR length(CAST(body AS BLOB)) <= ?)
		AND (
			to_worker = ?
			OR (to_worker = '' AND to_actor = ?)
			OR (to_actor = '*' AND from_worker <> ? AND (delivered_worker='' OR delivered_worker=?) AND (to_cwd = '' OR (? <> '' AND to_cwd = ?)))
		)
		ORDER BY (from_kind = 'owner') DESC, created_at ASC, rowid ASC
		LIMIT ?`,
		now, allowInt, maxAutoBytes, maxAutoBytes, worker.ID, worker.Actor, worker.ID, worker.ID, normCwd, normCwd, policy.limit+1,
	)
	if err != nil {
		return nil, "", err
	}
	page, err := readCollabMessagePage(rows, policy.limit, policy.bytes)
	if err != nil {
		return nil, "", err
	}
	fetched, hasMore := page.messages, page.hasMore

	claimed := make([]CollabMessage, 0, len(fetched))
	for _, m := range fetched {
		res, uErr := tx.Exec(`UPDATE collab_messages
			SET state='inflight', inflight_worker=?, inflight_seq=?, inflight_at=?
			WHERE id=? AND state='queued'`,
			worker.ID, worker.CallSeq, now, m.ID)
		if uErr != nil {
			return nil, "", uErr
		}
		aff, err := res.RowsAffected()
		if err != nil {
			return nil, "", err
		}
		if aff == 1 {
			m.State = "inflight"
			m.InflightWorker = worker.ID
			m.InflightSeq = worker.CallSeq
			m.InflightAt = now
			claimed = append(claimed, m)
		}
	}
	if err := tx.Commit(); err != nil {
		return nil, "", err
	}

	if len(claimed) > 0 {
		s.Collab.mu.Lock()
		s.Collab.bumpBoardLocked()
		s.Collab.mu.Unlock()
	}

	var blocks []string
	for _, m := range claimed {
		blocks = append(blocks, FormatCollabMailBlock(m, worker.ID))
	}
	if hasMore {
		blocks = append(blocks, `[magterm.mail.more] 信箱中还有未读口信，可调用 exec(capability="collab", operation="inbox") 继续领取。`)
	}
	if policy.radar {
		if radar := s.checkCollisionRadar(p, worker); radar != "" {
			if policy.radarOut != nil {
				*policy.radarOut = radar
			} else {
				blocks = append(blocks, radar)
			}
		}
	}
	return claimed, strings.Join(blocks, "\n"), nil
}
