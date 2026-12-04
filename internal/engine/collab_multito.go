package engine

import (
	"database/sql"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

type CollabRecipientReceipt struct {
	To            string        `json:"to"`
	ToActor       string        `json:"to_actor"`
	ToWorker      string        `json:"to_worker,omitempty"`
	MessageID     string        `json:"message_id"`
	DeliveryState string        `json:"delivery_state"`
	Message       CollabMessage `json:"message"`
}

type CollabSendResult struct {
	State      string                   `json:"state"` // "sent" | "reused"
	ThreadID   string                   `json:"thread_id"`
	Message    CollabMessage            `json:"message"`
	Delivery   string                   `json:"delivery_state"`
	Recipients []CollabRecipientReceipt `json:"recipients,omitempty"`
}

func parseExactCollabWorkerID(raw string) (workerID, actor string, err error) {
	tw := strings.TrimSpace(raw)
	if tw == "" {
		return "", "", WithEffect(errors.New("to_workers 包含空目标"), EffectNone)
	}
	actorPart, slotPart, ok := strings.Cut(tw, "#")
	if !ok || !validName.MatchString(actorPart) {
		return "", "", WithEffect(fmt.Errorf("多人指定发送须提供精确会话工牌 ID（如 chatgpt#1），不支持 %q", raw), EffectNone)
	}
	slotNum, sErr := strconv.Atoi(slotPart)
	if sErr != nil || slotNum <= 0 || strconv.Itoa(slotNum) != slotPart {
		return "", "", WithEffect(fmt.Errorf("多人指定发送须提供精确会话工牌 ID（如 chatgpt#1），不支持 %q", raw), EffectNone)
	}
	return tw, actorPart, nil
}

func (s *Store) computeCollabPeerHop(isOwner bool, fromActor, fromWorker, targetActor, targetWorker string, now int64) (int, int64, error) {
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
			return 0, 0, WithEffect(fmt.Errorf("与 %s 连续 %d 条消息无新执行进展，已达空转上限；请推进真实任务或由主人继续", targetWorker, CollabMaxPeerHops), EffectNone)
		}
	}
	return h, pEpoch, nil
}

// SendCollabMessages supports both legacy single/broadcast addressing (spec.To)
// and explicit multi-worker fan-out (spec.ToWorkers). When ToWorkers is provided,
// all recipients are pre-validated (exact worker IDs, deduplicated, bounded,
// authorized, and within hop/budget limits) and persisted in a single all-or-nothing
// SQLite transaction with per-recipient independent message rows, request_id
// idempotency/conflict detection, and per-recipient delivery receipts.
func (s *Store) SendCollabMessages(sender Principal, fromSource string, spec CollabSendSpec) (CollabSendResult, error) {
	s.Collab.sendMu.Lock()
	defer s.Collab.sendMu.Unlock()

	if len(spec.ToWorkers) == 0 {
		msg, dState, err := s.sendSingleOrBroadcastCollabLocked(sender, fromSource, spec)
		if err != nil {
			return CollabSendResult{}, err
		}
		st := "sent"
		if dState == "reused" {
			st = "reused"
		}
		rawTo := strings.TrimSpace(spec.To)
		isWildcard := rawTo == "*" || rawTo == "all" || strings.HasPrefix(rawTo, "cwd:")
		var singleReceipts []CollabRecipientReceipt
		if !isWildcard {
			targetLabel := msg.ToWorker
			if targetLabel == "" {
				targetLabel = msg.ToActor
			}
			singleReceipts = []CollabRecipientReceipt{{
				To:            targetLabel,
				ToActor:       msg.ToActor,
				ToWorker:      msg.ToWorker,
				MessageID:     msg.ID,
				DeliveryState: dState,
				Message:       msg,
			}}
		}
		return CollabSendResult{
			State:      st,
			ThreadID:   msg.ThreadID,
			Message:    msg,
			Delivery:   dState,
			Recipients: singleReceipts,
		}, nil
	}

	requestID, err := normalizeRequestID(spec.RequestID)
	if err != nil {
		return CollabSendResult{}, WithEffect(err, EffectNone)
	}
	if strings.TrimSpace(spec.To) != "" {
		return CollabSendResult{}, WithEffect(errors.New("请勿同时传入 to 与 to_workers；多人定向发送请仅使用 to_workers"), EffectNone)
	}
	if strings.TrimSpace(spec.ReplyTo) != "" {
		return CollabSendResult{}, WithEffect(errors.New("引用回复（reply_to）仅针对原发送方单点回信，不能与多人 to_workers 同时使用"), EffectNone)
	}
	body := strings.TrimSpace(spec.Body)
	if body == "" {
		return CollabSendResult{}, WithEffect(errors.New("口信内容不能为空"), EffectNone)
	}
	if utf8.RuneCountInString(body) > CollabMaxBodyRunes {
		return CollabSendResult{}, WithEffect(fmt.Errorf("口信内容过长（最多 %d 字）", CollabMaxBodyRunes), EffectNone)
	}

	type targetInfo struct {
		worker string
		actor  string
	}
	seen := make(map[string]bool, len(spec.ToWorkers))
	deduped := make([]string, 0, len(spec.ToWorkers))
	targets := make([]targetInfo, 0, len(spec.ToWorkers))
	for _, raw := range spec.ToWorkers {
		wid, act, pErr := parseExactCollabWorkerID(raw)
		if pErr != nil {
			return CollabSendResult{}, pErr
		}
		if seen[wid] {
			continue
		}
		seen[wid] = true
		deduped = append(deduped, wid)
		targets = append(targets, targetInfo{worker: wid, actor: act})
	}
	if len(deduped) == 0 {
		return CollabSendResult{}, WithEffect(errors.New("请至少指定一个目标会话工牌（to_workers）"), EffectNone)
	}
	if len(deduped) > CollabMaxExplicitRecipients {
		return CollabSendResult{}, WithEffect(fmt.Errorf("单次定向群发最多支持 %d 个会话工牌", CollabMaxExplicitRecipients), EffectNone)
	}
	sort.Strings(deduped)
	sort.Slice(targets, func(i, j int) bool { return targets[i].worker < targets[j].worker })

	sendKey, fingerprint := "", ""
	if requestID != "" {
		canon := spec
		canon.To = ""
		canon.ToWorkers = deduped
		sendKey = InvocationFingerprint([]string{sender.Name, fromSource, spec.FromWorker, requestID})
		fingerprint = InvocationFingerprint(canon)

		const replayCols = `id, thread_id, reply_to_id, replied_by_id, hop, from_kind, from_actor, from_worker, from_role,
			to_actor, to_worker, to_cwd, kind, body, created_at, expires_at, state, inflight_worker, delivered_worker, delivered_at, replied_at, acknowledged_at, ack_required, send_fingerprint`
		var firstMsg CollabMessage
		var oldFP string
		err := s.DB.QueryRow(`SELECT `+replayCols+` FROM collab_messages WHERE send_key=?`, sendKey).Scan(
			&firstMsg.ID, &firstMsg.ThreadID, &firstMsg.ReplyToID, &firstMsg.RepliedByID, &firstMsg.Hop,
			&firstMsg.FromKind, &firstMsg.FromActor, &firstMsg.FromWorker, &firstMsg.FromRole,
			&firstMsg.ToActor, &firstMsg.ToWorker, &firstMsg.ToCwd, &firstMsg.Kind, &firstMsg.Body,
			&firstMsg.CreatedAt, &firstMsg.ExpiresAt, &firstMsg.State, &firstMsg.InflightWorker,
			&firstMsg.DeliveredWorker, &firstMsg.DeliveredAt, &firstMsg.RepliedAt, &firstMsg.AcknowledgedAt, &firstMsg.AckRequired, &oldFP,
		)
		if err == nil {
			if oldFP != fingerprint {
				return CollabSendResult{}, WithEffect(ErrRequestConflict, EffectNone)
			}
			receipts := make([]CollabRecipientReceipt, 0, len(deduped))
			receipts = append(receipts, CollabRecipientReceipt{
				To:            firstMsg.ToWorker,
				ToActor:       firstMsg.ToActor,
				ToWorker:      firstMsg.ToWorker,
				MessageID:     firstMsg.ID,
				DeliveryState: "reused",
				Message:       firstMsg,
			})
			for idx := 1; idx < len(deduped); idx++ {
				slotKey := InvocationFingerprint([]string{sendKey, "multi_slot", strconv.Itoa(idx)})
				var m CollabMessage
				var slotFP string
				if sErr := s.DB.QueryRow(`SELECT `+replayCols+` FROM collab_messages WHERE send_key=?`, slotKey).Scan(
					&m.ID, &m.ThreadID, &m.ReplyToID, &m.RepliedByID, &m.Hop,
					&m.FromKind, &m.FromActor, &m.FromWorker, &m.FromRole,
					&m.ToActor, &m.ToWorker, &m.ToCwd, &m.Kind, &m.Body,
					&m.CreatedAt, &m.ExpiresAt, &m.State, &m.InflightWorker,
					&m.DeliveredWorker, &m.DeliveredAt, &m.RepliedAt, &m.AcknowledgedAt, &m.AckRequired, &slotFP,
				); sErr != nil {
					return CollabSendResult{}, sErr
				}
				receipts = append(receipts, CollabRecipientReceipt{
					To:            m.ToWorker,
					ToActor:       m.ToActor,
					ToWorker:      m.ToWorker,
					MessageID:     m.ID,
					DeliveryState: "reused",
					Message:       m,
				})
			}
			return CollabSendResult{
				State:      "reused",
				ThreadID:   firstMsg.ThreadID,
				Message:    firstMsg,
				Delivery:   "reused",
				Recipients: receipts,
			}, nil
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return CollabSendResult{}, err
		}
	}

	isOwner := sender.Admin && !sender.Delegated
	if !isOwner && !sender.AllowsCollab() {
		return CollabSendResult{}, WithEffect(errors.New("当前 AI 客户端未开启跨智能体协作权限"), EffectNone)
	}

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

	// Pre-validate every recipient worker, client status, collab grant, and hop limit BEFORE beginning tx.
	now := time.Now().UnixMilli()
	s.Collab.mu.Lock()
	s.Collab.initLocked()
	for _, t := range targets {
		if !isOwner && fromWorker != "" && t.worker == fromWorker {
			s.Collab.mu.Unlock()
			return CollabSendResult{}, WithEffect(fmt.Errorf("目标列表不能包含当前发送方自身工位「%s」", t.worker), EffectNone)
		}
		w, exists := s.Collab.workers[t.worker]
		if !exists || w == nil {
			s.Collab.mu.Unlock()
			return CollabSendResult{}, WithEffect(fmt.Errorf("目标工位「%s」不存在；请先调用 collab/board 查看当前在岗工位", t.worker), EffectNone)
		}
		if w.DismissedAt > 0 {
			s.Collab.mu.Unlock()
			return CollabSendResult{}, WithEffect(fmt.Errorf("目标工位「%s」已被下线移除；请先调用 collab/board 查看当前在岗工位", t.worker), EffectNone)
		}
	}
	s.Collab.mu.Unlock()

	for _, t := range targets {
		var exists int
		_ = s.DB.QueryRow(`SELECT count(*) FROM clients WHERE name=? AND revoked=0`, t.actor).Scan(&exists)
		if exists == 0 {
			return CollabSendResult{}, WithEffect(fmt.Errorf("目标 AI「%s」不存在或已停用", t.actor), EffectNone)
		}
		if !isOwner && !s.actorAllowsCollab(t.actor) {
			return CollabSendResult{}, WithEffect(fmt.Errorf("目标 AI「%s」已关闭跨智能体协作接收", t.actor), EffectNone)
		}
	}

	kind := strings.ToLower(strings.TrimSpace(spec.Kind))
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

	ttlMs := int64(CollabDefaultTTL.Milliseconds())
	if spec.TTLS > 0 {
		ttlMs = int64(min(max(spec.TTLS, 15), 86400)) * 1000
	}

	threadID := strings.TrimSpace(spec.ThreadID)
	if threadID == "" {
		if len(targets) == 1 {
			pair := []string{fromActor, targets[0].actor}
			if fromWorker != "" {
				pair = []string{fromWorker, targets[0].worker}
			}
			sort.Strings(pair)
			threadID = "th_" + pair[0] + "_" + pair[1]
		} else {
			rnd, _ := Random(6)
			threadID = "th_group_" + rnd
		}
	}

	type pendingInsert struct {
		msg     CollabMessage
		slotKey string
		epoch   int64
	}
	rows := make([]pendingInsert, 0, len(targets))
	for idx, t := range targets {
		tHop, pEpoch, hErr := s.computeCollabPeerHop(isOwner, fromActor, fromWorker, t.actor, t.worker, now)
		if hErr != nil {
			return CollabSendResult{}, hErr
		}
		rawID, _ := Random(6)
		slotKey := ""
		if sendKey != "" {
			if idx == 0 {
				slotKey = sendKey
			} else {
				slotKey = InvocationFingerprint([]string{sendKey, "multi_slot", strconv.Itoa(idx)})
			}
		}
		rows = append(rows, pendingInsert{
			msg: CollabMessage{
				ID:         "cm_" + rawID,
				ThreadID:   threadID,
				Hop:        tHop,
				FromKind:   fromKind,
				FromActor:  fromActor,
				FromWorker: fromWorker,
				FromRole:   fromRole,
				ToActor:    t.actor,
				ToWorker:   t.worker,
				Kind:       kind,
				Body:       body,
				CreatedAt:  now,
				ExpiresAt:  now + ttlMs,
				State:      "queued",
			},
			slotKey: slotKey,
			epoch:   pEpoch,
		})
	}

	tx, err := s.DB.Begin()
	if err != nil {
		return CollabSendResult{}, err
	}
	defer tx.Rollback()

	for _, r := range rows {
		if !isOwner {
			if err := consumeCollabMessageBudget(tx, fromWorker, r.msg.ToWorker, now); err != nil {
				return CollabSendResult{}, err
			}
		}
		if _, err := tx.Exec(`INSERT INTO collab_messages(
			id, thread_id, reply_to_id, hop, from_kind, from_actor, from_worker, from_role,
			to_actor, to_worker, to_cwd, kind, body, created_at, expires_at, state, delivered_at, send_key, send_fingerprint, progress_epoch
		) VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
			r.msg.ID, r.msg.ThreadID, "", r.msg.Hop, r.msg.FromKind, r.msg.FromActor, r.msg.FromWorker, r.msg.FromRole,
			r.msg.ToActor, r.msg.ToWorker, "", r.msg.Kind, r.msg.Body, r.msg.CreatedAt, r.msg.ExpiresAt, r.msg.State, 0, r.slotKey, fingerprint, r.epoch,
		); err != nil {
			return CollabSendResult{}, err
		}
	}
	if err := tx.Commit(); err != nil {
		return CollabSendResult{}, err
	}

	s.maintainCollabWakeLifecycle(now)
	receipts := make([]CollabRecipientReceipt, 0, len(rows))
	wokeAny := false
	oppAny := false
	for _, r := range rows {
		dState := "dormant_queued"
		if s.notifyCollabTarget(r.msg.ToActor, r.msg.ToWorker, "", fromWorker) > 0 {
			dState = "woke_waiter"
			wokeAny = true
		} else if s.collabDeliveryOpportunity(r.msg.ToActor, r.msg.ToWorker, "", fromWorker) == "inflight_opportunity" {
			dState = "inflight_opportunity"
			oppAny = true
		}
		receipts = append(receipts, CollabRecipientReceipt{
			To:            r.msg.ToWorker,
			ToActor:       r.msg.ToActor,
			ToWorker:      r.msg.ToWorker,
			MessageID:     r.msg.ID,
			DeliveryState: dState,
			Message:       r.msg,
		})
	}
	aggDelivery := "dormant_queued"
	if wokeAny {
		aggDelivery = "woke_waiter"
	} else if oppAny {
		aggDelivery = "inflight_opportunity"
	}
	_ = s.Audit(sender.Name, "collab.send", rows[0].msg.ID+"->["+strings.Join(deduped, ",")+"]")
	return CollabSendResult{
		State:      "sent",
		ThreadID:   threadID,
		Message:    rows[0].msg,
		Delivery:   aggDelivery,
		Recipients: receipts,
	}, nil
}
