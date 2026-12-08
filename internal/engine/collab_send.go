package engine

import (
	"database/sql"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"
)

func (s *Store) AcknowledgeCollabMessages(worker CollabWorker, ids []string) ([]string, error) {
	if worker.ID == "" || len(ids) == 0 || len(ids) > 64 {
		return nil, errors.New("ack requires 1..64 message_ids and a resolved recipient")
	}
	tx, err := s.DB.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	now := time.Now().UnixMilli()
	acked := []string{}
	seen := map[string]bool{}
	for _, id := range ids {
		if seen[id] {
			continue
		}
		seen[id] = true
		var state, recipient string
		var expiry int64
		if err := tx.QueryRow(`SELECT state, delivered_worker, expires_at FROM collab_messages WHERE id=?`, id).Scan(&state, &recipient, &expiry); err != nil || recipient != worker.ID {
			return nil, WithEffect(fmt.Errorf("消息 %q 尚未投递给当前会话，不能确认", id), EffectNone)
		}
		if state == "acknowledged" || state == "replied" {
			acked = append(acked, id)
			continue
		}
		if expiry <= now || state == "expired" {
			return nil, WithEffect(fmt.Errorf("消息 %q 已过期", id), EffectNone)
		}
		if _, err := tx.Exec(`UPDATE collab_messages SET state='acknowledged', acknowledged_at=?, ack_required=0 WHERE id=? AND delivered_worker=? AND state IN ('delivered','queued','inflight')`, now, id, worker.ID); err != nil {
			return nil, err
		}
		acked = append(acked, id)
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	s.Collab.mu.Lock()
	s.Collab.bumpBoardLocked()
	s.Collab.mu.Unlock()
	s.maintainCollabWakeLifecycle(time.Now().UnixMilli())
	return acked, nil
}

func (s *Store) maintainCollabMessages(now int64) {
	defer s.maintainCollabWakeLifecycle(now)
	if _, err := s.DB.Exec(`UPDATE collab_messages SET state='expired' WHERE to_actor<>'owner' AND (state IN ('queued','inflight') OR (state='delivered' AND ack_required=1)) AND expires_at<=?`, now); err != nil {
		s.recordCollabDBError("maintain_expire", err)
	}
	if _, err := s.DB.Exec(`UPDATE collab_messages
		SET state='queued', inflight_worker='', inflight_seq=0, inflight_at=0
		WHERE to_actor<>'owner' AND state='inflight' AND inflight_at > 0 AND inflight_at <= ?`,
		now-CollabInflightTimeout.Milliseconds()); err != nil {
		s.recordCollabDBError("maintain_inflight", err)
	}
	if _, err := s.DB.Exec(`UPDATE collab_messages SET state='queued', inflight_worker='', inflight_seq=0, inflight_at=0
		WHERE to_actor<>'owner' AND state='delivered' AND ack_required=1 AND transport_seen=0 AND expires_at>?
		AND ((from_kind='owner' AND delivered_at<=?) OR (from_kind<>'owner' AND delivered_at<=?))`,
		now, now-CollabInflightTimeout.Milliseconds(), now-CollabPeerRedeliveryTimeout.Milliseconds()); err != nil {
		s.recordCollabDBError("maintain_unseen_delivered", err)
	}
}

func (s *Store) RequeueExpiredInflightAt(nowMs int64) {
	s.maintainCollabMessages(nowMs)
}

func (s *Store) SendCollabMessage(sender Principal, fromSource string, spec CollabSendSpec) (CollabMessage, string, error) {
	res, err := s.SendCollabMessages(sender, fromSource, spec)
	if err != nil {
		return CollabMessage{}, "", err
	}
	if res.State == "reused" {
		return res.Message, "reused", nil
	}
	return res.Message, res.Delivery, nil
}

func (s *Store) sendSingleOrBroadcastCollabLocked(sender Principal, fromSource string, spec CollabSendSpec) (CollabMessage, string, error) {
	requestID, err := normalizeRequestID(spec.RequestID)
	if err != nil {
		return CollabMessage{}, "", WithEffect(err, EffectNone)
	}
	sendKey, fingerprint := "", ""
	if requestID != "" {
		canon := spec
		canon.ToWorkers = nil
		sendKey = InvocationFingerprint([]string{sender.Name, fromSource, spec.FromWorker, requestID})
		fingerprint = InvocationFingerprint(canon)
		var msg CollabMessage
		var oldFingerprint string
		err := s.DB.QueryRow(`SELECT id,thread_id,reply_to_id,hop,from_kind,from_actor,from_worker,from_role,to_actor,to_worker,to_cwd,kind,body,created_at,expires_at,state,delivered_at,send_fingerprint FROM collab_messages WHERE send_key=?`, sendKey).Scan(&msg.ID, &msg.ThreadID, &msg.ReplyToID, &msg.Hop, &msg.FromKind, &msg.FromActor, &msg.FromWorker, &msg.FromRole, &msg.ToActor, &msg.ToWorker, &msg.ToCwd, &msg.Kind, &msg.Body, &msg.CreatedAt, &msg.ExpiresAt, &msg.State, &msg.DeliveredAt, &oldFingerprint)
		if err == nil {
			if oldFingerprint != fingerprint {
				return CollabMessage{}, "", WithEffect(ErrRequestConflict, EffectNone)
			}
			return msg, "reused", nil
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return CollabMessage{}, "", err
		}
	}
	body := spec.Body
	if strings.TrimSpace(body) == "" {
		return CollabMessage{}, "", WithEffect(errors.New("口信内容不能为空"), EffectNone)
	}
	isOwner := sender.Admin && !sender.Delegated
	replyToID := strings.TrimSpace(spec.ReplyTo)
	target := strings.TrimSpace(spec.To)

	var origMsg *CollabMessage
	if replyToID != "" {
		var om CollabMessage
		err := s.DB.QueryRow(`SELECT id, thread_id, hop, from_kind, from_actor, from_worker, to_actor, to_worker, delivered_worker, state
			FROM collab_messages WHERE id=?`, replyToID).Scan(
			&om.ID, &om.ThreadID, &om.Hop, &om.FromKind, &om.FromActor, &om.FromWorker, &om.ToActor, &om.ToWorker, &om.DeliveredWorker, &om.State,
		)
		if errors.Is(err, sql.ErrNoRows) {
			return CollabMessage{}, "", WithEffect(fmt.Errorf("引用的原消息 %q 不存在", replyToID), EffectNone)
		}
		if err != nil {
			return CollabMessage{}, "", err
		}
		if !isOwner {
			fw := strings.TrimSpace(spec.FromWorker)
			allowedReply := (om.ToWorker != "" && om.ToWorker == fw) ||
				(om.DeliveredWorker != "" && om.DeliveredWorker == fw) ||
				(om.ToWorker == "" && om.DeliveredWorker == "" && om.ToActor == sender.Name)
			if !allowedReply {
				return CollabMessage{}, "", WithEffect(fmt.Errorf("原消息 %s 并非发给当前会话工位（%s），无法代为回复", replyToID, fw), EffectNone)
			}
		}
		origMsg = &om
		resolvedTo := om.FromWorker
		if om.FromKind == "owner" {
			resolvedTo = "owner"
		} else if resolvedTo == "" {
			resolvedTo = om.FromActor
		}
		if target == "" {
			target = resolvedTo
		} else if target == om.FromActor && om.FromWorker != "" {
			target = resolvedTo
		} else if target != resolvedTo {
			return CollabMessage{}, "", WithEffect(fmt.Errorf("reply_to(%s) 的原发送方为 %s，与传入的 to=%q 不一致；回复时可省略 to 自动寻址", replyToID, resolvedTo, target), EffectNone)
		}
	}

	toOwner := target == "owner" || target == "主人"
	if !isOwner && !toOwner && !sender.AllowsCollab() {
		return CollabMessage{}, "", WithEffect(errors.New("当前 AI 客户端未开启跨智能体协作权限"), EffectNone)
	}
	if target == "" {
		return CollabMessage{}, "", WithEffect(errors.New("请指定接收目标（如 chatgpt#1、chatgpt、owner、* 或 cwd:/path），或提供 reply_to 自动寻址"), EffectNone)
	}

	now := time.Now().UnixMilli()
	var toActor, toWorker, toCwd string
	switch {
	case toOwner:
		toActor = "owner"
	case target == "*" || target == "all":
		toActor = "*"
	case strings.HasPrefix(target, "cwd:"):
		toActor = "*"
		toCwd = normCollabCwd(strings.TrimPrefix(target, "cwd:"))
		if toCwd == "" {
			return CollabMessage{}, "", WithEffect(errors.New("目录广播路径无效"), EffectNone)
		}
	case strings.Contains(target, "#"):
		parts := strings.SplitN(target, "#", 2)
		toActor = strings.TrimSpace(parts[0])
		toWorker = target
		if !validName.MatchString(toActor) {
			return CollabMessage{}, "", WithEffect(errors.New("目标工位格式无效"), EffectNone)
		}
		s.Collab.mu.Lock()
		s.Collab.initLocked()
		w, exists := s.Collab.workers[toWorker]
		dismissed := exists && w.DismissedAt > 0
		s.Collab.mu.Unlock()
		if dismissed {
			return CollabMessage{}, "", WithEffect(fmt.Errorf("目标工位「%s」已被下线移除；请先调用 collab/board 查看当前在岗工位", toWorker), EffectNone)
		}
	default:
		s.Collab.mu.Lock()
		s.Collab.initLocked()
		personaMatch, personaErr := s.Collab.resolveWorkerByEngineerNameLocked(target, now)
		s.Collab.mu.Unlock()
		if personaErr != nil {
			return CollabMessage{}, "", personaErr
		}
		if personaMatch != nil {
			toActor = personaMatch.Actor
			toWorker = personaMatch.ID
		} else {
			toActor = target
			if !validName.MatchString(toActor) {
				return CollabMessage{}, "", WithEffect(errors.New("目标 AI 名称无效"), EffectNone)
			}
		}
		if toWorker == "" {
			s.Collab.mu.Lock()
			s.Collab.initLocked()
			activeWaiterSet := map[string]bool{}
			for _, wt := range s.Collab.waiters {
				if wt.workerID != "" && wt.listening {
					activeWaiterSet[wt.workerID] = true
				}
			}
			var onlineCands, offlineCands []*CollabWorker
			for _, w := range s.Collab.workers {
				if w.Actor != toActor || w.DismissedAt > 0 {
					continue
				}
				st := s.Collab.computeWorkerStateLocked(w, activeWaiterSet[w.ID], now)
				if st == "offline" {
					offlineCands = append(offlineCands, w)
				} else {
					onlineCands = append(onlineCands, w)
				}
			}
			if len(onlineCands) > 1 {
				sort.Slice(onlineCands, func(i, j int) bool { return onlineCands[i].Slot < onlineCands[j].Slot })
				var desc []string
				for _, cw := range onlineCands {
					d := cw.DisplayTitle
					if cw.Cwd != "" {
						d += " (" + cw.Cwd + ")"
					}
					desc = append(desc, d)
				}
				s.Collab.mu.Unlock()
				return CollabMessage{}, "", WithEffect(fmt.Errorf("客户端「%s」当前有 %d 个独立对话工位同时在岗：%s；为防止跨会话串线，请明确指定具体工位 ID（如 to=%q）", toActor, len(onlineCands), strings.Join(desc, "、"), onlineCands[0].ID), EffectNone)
			}
			if len(onlineCands) == 1 {
				toWorker = onlineCands[0].ID
			} else if len(offlineCands) == 1 {
				toWorker = offlineCands[0].ID
			} else if len(offlineCands) > 1 {
				sort.Slice(offlineCands, func(i, j int) bool { return offlineCands[i].Slot < offlineCands[j].Slot })
				var desc []string
				for _, cw := range offlineCands {
					desc = append(desc, cw.DisplayTitle)
				}
				s.Collab.mu.Unlock()
				return CollabMessage{}, "", WithEffect(fmt.Errorf("客户端「%s」存在多个历史工位（%s），请明确指定具体工位 ID（如 to=%q）", toActor, strings.Join(desc, "、"), offlineCands[0].ID), EffectNone)
			}
			s.Collab.mu.Unlock()
		}
	}

	if toActor != "*" && toActor != "owner" {
		var exists int
		_ = s.DB.QueryRow(`SELECT count(*) FROM clients WHERE name=? AND revoked=0`, toActor).Scan(&exists)
		if exists == 0 {
			return CollabMessage{}, "", WithEffect(fmt.Errorf("目标 AI「%s」不存在或已停用", toActor), EffectNone)
		}
		if !isOwner && !s.actorAllowsCollab(toActor) {
			return CollabMessage{}, "", WithEffect(fmt.Errorf("目标 AI「%s」已关闭跨智能体协作接收", toActor), EffectNone)
		}
	}

	kind := strings.ToLower(strings.TrimSpace(spec.Kind))
	if origMsg != nil && (kind == "" || kind == "note") {
		kind = "reply"
	}
	switch kind {
	case "steer", "task", "question", "review", "contract", "reply", "note":
	case "":
		if isOwner {
			kind = "steer"
		} else {
			kind = "note"
		}
	default:
		kind = "note"
	}

	ttlMs := resolveCollabMessageTTLMs(isOwner, kind, spec.TTLS)

	fromKind := "peer"
	fromActor := sender.Name
	fromWorker := strings.TrimSpace(spec.FromWorker)
	fromRole := ""
	if isOwner {
		fromKind = "owner"
		if fromSource != "" {
			fromActor = fromSource
		} else {
			fromActor = "owner"
		}
		fromWorker = ""
	} else {
		s.Collab.mu.Lock()
		s.Collab.initLocked()
		if fromWorker != "" {
			if w := s.Collab.workers[fromWorker]; w != nil && w.Actor == sender.Name {
				fromRole = w.Role
			} else if !strings.HasPrefix(fromWorker, sender.Name+"#") {
				fromWorker = ""
			}
		}
		s.Collab.mu.Unlock()
	}

	threadID := strings.TrimSpace(spec.ThreadID)
	if origMsg != nil && origMsg.ThreadID != "" {
		threadID = origMsg.ThreadID
	}
	if threadID == "" {
		if toActor == "*" {
			rnd, _ := Random(6)
			threadID = "th_bcast_" + rnd
		} else {
			pair := []string{fromActor, toActor}
			if fromWorker != "" && toWorker != "" {
				pair = []string{fromWorker, toWorker}
			}
			sort.Strings(pair)
			threadID = "th_" + pair[0] + "_" + pair[1]
		}
	}

	computeHopForTarget := func(targetActor, targetWorker string) (int, int64, error) {
		if isOwner || targetActor == "owner" {
			return 0, 0, nil
		}
		var pEpoch int64
		if err := s.DB.QueryRow("SELECT COALESCE(MAX(epoch),0) FROM collab_progress_epochs WHERE worker_id IN (?,?)", fromWorker, targetWorker).Scan(&pEpoch); err != nil {
			return 0, 0, err
		}
		h := 1
		var prevHop int
		var lastRowID, prevEpoch int64
		var prevFromKind string
		err := s.DB.QueryRow(`SELECT rowid,from_kind,hop,progress_epoch FROM collab_messages WHERE created_at>=? AND ((from_worker=? AND to_worker=? AND from_actor=? AND to_actor=?) OR (from_worker=? AND to_worker=? AND from_actor=? AND to_actor=?)) ORDER BY rowid DESC LIMIT 1`,
			now-10*60*1000, fromWorker, targetWorker, fromActor, targetActor, targetWorker, fromWorker, targetActor, fromActor).Scan(&lastRowID, &prevFromKind, &prevHop, &prevEpoch)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return 0, 0, err
		}
		var ownerRow int64
		if err := s.DB.QueryRow(`SELECT COALESCE(MAX(rowid),0) FROM collab_messages WHERE from_kind='owner' AND ((to_worker<>'' AND to_worker IN (?,?)) OR (to_worker='' AND to_actor IN (?,?,'*')))`,
			fromWorker, targetWorker, fromActor, targetActor).Scan(&ownerRow); err != nil {
			return 0, 0, err
		}
		if prevFromKind == "peer" && lastRowID > ownerRow && pEpoch <= prevEpoch {
			h = prevHop + 1
		}
		if h > CollabMaxPeerHops {
			a, b := collabPair(fromWorker, targetWorker)
			var granted int
			if err := s.DB.QueryRow("SELECT COUNT(*) FROM collab_budgets WHERE a=? AND b=? AND rounds>0 AND expires_at>? AND messages_used<rounds*2", a, b, now).Scan(&granted); err != nil {
				return 0, 0, err
			}
			if granted == 0 {
				return 0, 0, WithEffect(fmt.Errorf("连续 %d 条消息无新执行进展，已达空转上限；请推进真实任务或由主人继续", CollabMaxPeerHops), EffectNone)
			}
		}
		return h, pEpoch, nil
	}

	var bcastTargets []CollabWorker
	if toActor == "*" {
		s.Collab.mu.Lock()
		s.Collab.initLocked()
		activeWaiters := map[string]bool{}
		for _, wt := range s.Collab.waiters {
			if wt.workerID != "" && wt.listening {
				activeWaiters[wt.workerID] = true
			}
		}
		for _, w := range s.Collab.workers {
			if w == nil || w.DismissedAt > 0 || w.DoneAt > 0 {
				continue
			}
			if fromWorker != "" && w.ID == fromWorker {
				continue
			}
			if !isOwner && fromWorker == "" && w.Actor == sender.Name {
				continue
			}
			if toCwd != "" && normCollabCwd(w.Cwd) != toCwd {
				continue
			}
			lc, _ := s.Collab.computeWorkerLifecycleLocked(w, activeWaiters[w.ID], s.Collab.inflight[w.ID], now)
			if lc == "disconnected" {
				continue
			}
			bcastTargets = append(bcastTargets, *w)
		}
		s.Collab.mu.Unlock()

		filtered := bcastTargets[:0]
		for _, bw := range bcastTargets {
			var exists int
			_ = s.DB.QueryRow(`SELECT count(*) FROM clients WHERE name=? AND revoked=0`, bw.Actor).Scan(&exists)
			if exists == 0 {
				continue
			}
			if !isOwner && !s.actorAllowsCollab(bw.Actor) {
				continue
			}
			filtered = append(filtered, bw)
		}
		sort.Slice(filtered, func(i, j int) bool { return filtered[i].ID < filtered[j].ID })
		bcastTargets = filtered
	}

	if toActor == "*" && len(bcastTargets) > 0 {
		type fanoutRow struct {
			msg   CollabMessage
			sKey  string
			epoch int64
		}
		rowsToInsert := make([]fanoutRow, 0, len(bcastTargets))
		for idx, bw := range bcastTargets {
			tHop, pEpoch, hErr := computeHopForTarget(bw.Actor, bw.ID)
			if hErr != nil {
				return CollabMessage{}, "", hErr
			}
			rawID, _ := Random(6)
			slotKey := ""
			if sendKey != "" {
				if idx == 0 {
					slotKey = sendKey
				} else {
					slotKey = InvocationFingerprint([]string{sendKey, "bcast_slot", strconv.Itoa(idx), bw.ID})
				}
			}
			rowsToInsert = append(rowsToInsert, fanoutRow{
				msg: CollabMessage{
					ID:         "cm_" + rawID,
					ThreadID:   threadID,
					ReplyToID:  replyToID,
					Hop:        tHop,
					FromKind:   fromKind,
					FromActor:  fromActor,
					FromWorker: fromWorker,
					FromRole:   fromRole,
					ToActor:    bw.Actor,
					ToWorker:   bw.ID,
					ToCwd:      toCwd,
					Kind:       kind,
					Body:       body,
					CreatedAt:  now,
					ExpiresAt:  now + ttlMs,
					State:      "queued",
				},
				sKey:  slotKey,
				epoch: pEpoch,
			})
		}

		tx, err := s.DB.Begin()
		if err != nil {
			return CollabMessage{}, "", err
		}
		defer tx.Rollback()

		if !isOwner {
			if err := consumeCollabMessageBudget(tx, fromWorker, "", now); err != nil {
				return CollabMessage{}, "", err
			}
		}
		for _, r := range rowsToInsert {
			if _, err := tx.Exec(`INSERT INTO collab_messages(
				id, thread_id, reply_to_id, hop, from_kind, from_actor, from_worker, from_role,
				to_actor, to_worker, to_cwd, kind, body, created_at, expires_at, state, delivered_at, send_key, send_fingerprint, progress_epoch
			) VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
				r.msg.ID, r.msg.ThreadID, r.msg.ReplyToID, r.msg.Hop, r.msg.FromKind, r.msg.FromActor, r.msg.FromWorker, r.msg.FromRole,
				r.msg.ToActor, r.msg.ToWorker, r.msg.ToCwd, r.msg.Kind, r.msg.Body, r.msg.CreatedAt, r.msg.ExpiresAt, r.msg.State, 0, r.sKey, fingerprint, r.epoch,
			); err != nil {
				return CollabMessage{}, "", err
			}
		}
		if err := tx.Commit(); err != nil {
			return CollabMessage{}, "", err
		}

		s.maintainCollabWakeLifecycle(now)
		wokeAny := false
		oppAny := false
		for _, r := range rowsToInsert {
			if s.notifyCollabTarget(r.msg.ToActor, r.msg.ToWorker, toCwd, fromWorker) > 0 {
				wokeAny = true
			} else if s.collabDeliveryOpportunity(r.msg.ToActor, r.msg.ToWorker, toCwd, fromWorker) == "inflight_opportunity" {
				oppAny = true
			}
		}
		deliveryState := "dormant_queued"
		if wokeAny {
			deliveryState = "woke_waiter"
		} else if oppAny {
			deliveryState = "inflight_opportunity"
		}
		_ = s.Audit(sender.Name, "collab.send", rowsToInsert[0].msg.ID+"->"+target)
		return rowsToInsert[0].msg, deliveryState, nil
	}

	hop, progressEpoch, err := computeHopForTarget(toActor, toWorker)
	if err != nil {
		return CollabMessage{}, "", err
	}

	rawID, _ := Random(6)
	initialState := "queued"
	deliveredAt := int64(0)
	if toActor == "owner" {
		initialState = "delivered"
		deliveredAt = now
	}
	msg := CollabMessage{
		ID:          "cm_" + rawID,
		ThreadID:    threadID,
		ReplyToID:   replyToID,
		Hop:         hop,
		FromKind:    fromKind,
		FromActor:   fromActor,
		FromWorker:  fromWorker,
		FromRole:    fromRole,
		ToActor:     toActor,
		ToWorker:    toWorker,
		ToCwd:       toCwd,
		Kind:        kind,
		Body:        body,
		CreatedAt:   now,
		ExpiresAt:   now + ttlMs,
		State:       initialState,
		DeliveredAt: deliveredAt,
	}

	tx, err := s.DB.Begin()
	if err != nil {
		return CollabMessage{}, "", err
	}
	defer tx.Rollback()

	if !isOwner && toActor != "owner" {
		if err := consumeCollabMessageBudget(tx, fromWorker, toWorker, now); err != nil {
			return CollabMessage{}, "", err
		}
	}
	ownerAckReq := 0
	ownerSeen := 0
	if toActor == "owner" {
		ownerAckReq = 1
		ownerSeen = 1
		msg.AckRequired = true
	}
	_, err = tx.Exec(`INSERT INTO collab_messages(
		id, thread_id, reply_to_id, hop, from_kind, from_actor, from_worker, from_role,
		to_actor, to_worker, to_cwd, kind, body, created_at, expires_at, state, delivered_at, ack_required, transport_seen, send_key, send_fingerprint, progress_epoch
	) VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		msg.ID, msg.ThreadID, msg.ReplyToID, msg.Hop, msg.FromKind, msg.FromActor, msg.FromWorker, msg.FromRole,
		msg.ToActor, msg.ToWorker, msg.ToCwd, msg.Kind, msg.Body, msg.CreatedAt, msg.ExpiresAt, msg.State, msg.DeliveredAt, ownerAckReq, ownerSeen, sendKey, fingerprint, progressEpoch,
	)
	if err != nil {
		return CollabMessage{}, "", err
	}

	if origMsg != nil {
		_, _ = tx.Exec(`UPDATE collab_messages
			SET state='replied', replied_by_id=?, replied_at=?, ack_required=0,
				delivered_at = CASE WHEN delivered_at=0 THEN ? ELSE delivered_at END,
				delivered_worker = CASE WHEN delivered_worker='' THEN ? ELSE delivered_worker END
			WHERE id=?`,
			msg.ID, now, now, fromWorker, origMsg.ID)
	}
	if err := tx.Commit(); err != nil {
		return CollabMessage{}, "", err
	}
	if origMsg != nil && origMsg.ToActor == "owner" {
		s.CancelOwnerMessageReminders([]string{origMsg.ID}, false)
	}

	s.maintainCollabWakeLifecycle(now)
	deliveryState := "dormant_queued"
	if toActor == "owner" {
		deliveryState = "delivered_owner"
		s.Collab.mu.Lock()
		s.Collab.bumpBoardLocked()
		s.Collab.mu.Unlock()
		s.ScheduleCollabOwnerMessage(msg)
	} else if s.notifyCollabTarget(toActor, toWorker, toCwd, fromWorker) > 0 {
		deliveryState = "woke_waiter"
	} else {
		deliveryState = s.collabDeliveryOpportunity(toActor, toWorker, toCwd, fromWorker)
	}

	_ = s.Audit(sender.Name, "collab.send", msg.ID+"->"+target)
	return msg, deliveryState, nil
}
