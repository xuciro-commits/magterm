package engine

import (
	"strings"
	"time"
)

// CollabTouchTarget describes the pure read-only identity resolution outcome
// before any worker activity counter, timestamp, or SQLite row is mutated.
type CollabTouchTarget struct {
	WorkerID        string
	AllocateKind    string
	BindNativeID    string
	ConfirmHandle   bool
	UpgradeToHandle bool
	BindConnMapKey  string
}

func (r *CollabRuntime) actorHasConfirmedHandleWorkerLocked(actor string) bool {
	for _, w := range r.workers {
		if w != nil && w.Actor == actor && w.DismissedAt == 0 && w.HandleConfirmed {
			return true
		}
	}
	return false
}

// ActorHasConfirmedHandleWorker reports whether actor currently has at least
// one active (non-dismissed) worker enrolled with a confirmed conversation
// handle, indicating that this client operates in handle-bound mode rather than
// legacy un-enrolled connection mode.
func (s *Store) ActorHasConfirmedHandleWorker(actor string) bool {
	actor = strings.TrimSpace(actor)
	if s == nil || actor == "" {
		return false
	}
	s.Collab.mu.Lock()
	defer s.Collab.mu.Unlock()
	s.Collab.initLocked()
	return s.Collab.actorHasConfirmedHandleWorkerLocked(actor)
}

func (r *CollabRuntime) resolveTouchTargetLocked(
	secret, actor, connID, rawConvHandle, convHandle, explicit, taskID, durableWorkerID, nativeID string,
	statelessHTTP, streamableHTTP, readOnlyDiscovery bool, tool string,
) CollabTouchTarget {
	transportOnly := statelessHTTP || NamedLocalTransport(connID)
	dedicatedConn := !transportOnly && VerifyStatelessMCPSessionID(secret, connID)

	if nativeID != "" {
		natKey := actor + "\x00" + nativeID
		if wid, ok := r.byNative[natKey]; ok && r.workers[wid] != nil {
			return CollabTouchTarget{WorkerID: wid, BindNativeID: nativeID}
		}
		if convHandle != "" {
			if wid, ok := r.byHandle[convHandle]; ok {
				if cand := r.workers[wid]; cand != nil && cand.Actor == actor && cand.NativeConvID == "" && (!transportOnly || cand.DismissedAt == 0) {
					return CollabTouchTarget{WorkerID: cand.ID, BindNativeID: nativeID}
				}
			}
		}
		return CollabTouchTarget{AllocateKind: "native", BindNativeID: nativeID}
	}

	if convHandle != "" {
		if wid, ok := r.byHandle[convHandle]; ok {
			if cand := r.workers[wid]; cand != nil && cand.Actor == actor && (!transportOnly && !streamableHTTP || cand.DismissedAt == 0) {
				return CollabTouchTarget{
					WorkerID:        cand.ID,
					ConfirmHandle:   true,
					UpgradeToHandle: cand.IdentityKind == "connection",
				}
			}
		}
	}

	if taskID != "" {
		wid := durableWorkerID
		if wid == "" {
			wid = r.byTask[taskID]
		}
		if cand := r.workers[wid]; cand != nil && cand.Actor == actor && cand.DismissedAt == 0 {
			return CollabTouchTarget{WorkerID: cand.ID}
		}
	}

	if transportOnly {
		if tool != "collab/checkin" || strings.TrimSpace(rawConvHandle) != "" || explicit != "" {
			return CollabTouchTarget{}
		}
		return CollabTouchTarget{AllocateKind: "handle", ConfirmHandle: true}
	}

	if streamableHTTP && strings.TrimSpace(rawConvHandle) != "" {
		return CollabTouchTarget{}
	}

	if explicit != "" && strings.HasPrefix(explicit, actor+"#") && connID != "" {
		connMapKey := actor + "\x00" + connID
		if cand := r.workers[explicit]; cand != nil && cand.Actor == actor && cand.DismissedAt == 0 &&
			(cand.BoundConnID == connID || r.byConn[connMapKey] == cand.ID) &&
			(dedicatedConn || !cand.HandleConfirmed) {
			return CollabTouchTarget{WorkerID: cand.ID}
		}
	}

	if connID != "" {
		connMapKey := actor + "\x00" + connID
		if wid, ok := r.byConn[connMapKey]; ok {
			if cand := r.workers[wid]; cand != nil && cand.Actor == actor && cand.DismissedAt == 0 && cand.NativeConvID == "" && (dedicatedConn || !cand.HandleConfirmed) {
				return CollabTouchTarget{WorkerID: cand.ID}
			}
		}
		if readOnlyDiscovery {
			return CollabTouchTarget{}
		}
		if streamableHTTP {
			if tool == "collab/checkin" {
				if explicit != "" {
					return CollabTouchTarget{}
				}
				return CollabTouchTarget{AllocateKind: "handle", ConfirmHandle: true, BindConnMapKey: connMapKey}
			}
			if r.actorHasConfirmedHandleWorkerLocked(actor) {
				return CollabTouchTarget{}
			}
		}
		return CollabTouchTarget{AllocateKind: "connection", BindConnMapKey: connMapKey}
	}

	if readOnlyDiscovery {
		return CollabTouchTarget{}
	}
	if streamableHTTP {
		if tool == "collab/checkin" {
			if explicit != "" {
				return CollabTouchTarget{}
			}
			return CollabTouchTarget{AllocateKind: "handle", ConfirmHandle: true}
		}
		if r.actorHasConfirmedHandleWorkerLocked(actor) {
			return CollabTouchTarget{}
		}
	}

	defaultID := actor + "#1"
	if existing, ok := r.workers[defaultID]; ok && existing.DismissedAt == 0 && existing.BoundConnID == "" && existing.NativeConvID == "" && !existing.HandleConfirmed {
		return CollabTouchTarget{WorkerID: existing.ID}
	}
	return CollabTouchTarget{AllocateKind: "connection"}
}

// ResolveTouchTargetReadOnly evaluates which worker (or allocation kind) a
// CollabTouchInput would target without mutating CallSeq, LastSeenAt, Cwd,
// connection leases, or SQLite state.
func (s *Store) ResolveTouchTargetReadOnly(p Principal, in CollabTouchInput) CollabTouchTarget {
	actor := strings.TrimSpace(p.Name)
	if s == nil || actor == "" || (p.Admin && !p.Delegated) {
		return CollabTouchTarget{}
	}
	connID := sanitizeSessionKey(in.SessionKey)
	if in.StatelessHTTP {
		connID = ""
	}
	convHandle := sanitizeConvHandle(in.ConvHandle)
	explicit := strings.TrimSpace(in.ExplicitWorker)
	taskID := strings.TrimSpace(in.TaskID)
	_, nativeID, _ := extractNativeConversationID(actor, in.CallMeta)
	var durableWorkerID string
	if taskID != "" && s.DB != nil {
		_ = s.DB.QueryRow(`SELECT b.worker_id FROM collab_task_bindings b JOIN collab_workers w ON w.id=b.worker_id WHERE b.task_id=? AND w.actor=? AND w.dismissed_at=0`, taskID, actor).Scan(&durableWorkerID)
	}
	s.Collab.mu.Lock()
	defer s.Collab.mu.Unlock()
	s.Collab.initLocked()
	return s.Collab.resolveTouchTargetLocked(s.Dir, actor, connID, in.ConvHandle, convHandle, explicit, taskID, durableWorkerID, nativeID, in.StatelessHTTP, in.StreamableHTTP, in.ReadOnlyDiscovery, in.Tool)
}

func (r *CollabRuntime) applyWorkerTouchLocked(
	target CollabTouchTarget, actor, lbl, connID, node, cwd string, in CollabTouchInput, now int64,
) (snap CollabWorker, retirePrevID string, ok bool) {
	var w *CollabWorker
	if target.WorkerID != "" {
		w = r.workers[target.WorkerID]
	} else if target.AllocateKind != "" {
		w = r.allocWorkerLocked(actor, lbl, node, target.AllocateKind, target.BindNativeID, connID, now)
		if target.BindConnMapKey != "" {
			r.byConn[target.BindConnMapKey] = w.ID
		}
	}
	if w == nil {
		return CollabWorker{}, "", false
	}

	if target.BindNativeID != "" {
		if w.NativeConvID == "" {
			w.NativeConvID = target.BindNativeID
			r.byNative[actor+"\x00"+target.BindNativeID] = w.ID
		}
		w.IdentityKind = "native"
		w.DismissedAt = 0
	}
	if target.ConfirmHandle {
		w.HandleConfirmed = true
		if target.UpgradeToHandle || w.IdentityKind == "connection" {
			w.IdentityKind = "handle"
		}
		w.DismissedAt = 0
	}

	if connID != "" {
		ck := actor + "\x00" + connID
		lease := r.conns[ck]
		if lease == nil {
			lease = &collabConnLease{actor: actor, connID: connID}
			r.conns[ck] = lease
		}
		lease.lastSeenAt = now
		lease.closedAt = 0
	}

	transportOnly := in.StatelessHTTP || NamedLocalTransport(connID)
	sharedMux := strings.HasPrefix(connID, "mux_")

	w.ActorLabel = lbl
	w.CallSeq++
	w.LastSeenAt = now
	if connID != "" {
		w.BoundConnID = connID
		if !sharedMux && !transportOnly {
			connMapKey := actor + "\x00" + connID
			if prevID, exists := r.byConn[connMapKey]; exists && prevID != w.ID {
				if prev := r.workers[prevID]; prev != nil && prev.DismissedAt == 0 &&
					prev.IdentityKind == "connection" && !prev.HandleConfirmed && prev.NativeConvID == "" &&
					prev.ActiveJob == "" && prev.OwnerAlias == "" && (prev.CallSeq == 1 || (prev.Role == "" && prev.CallSeq <= 2)) {
					retirePrevID = prevID
				}
			}
			if w.NativeConvID == "" {
				r.byConn[connMapKey] = w.ID
			}
		}
	}
	if node != "" {
		w.Node = node
	}
	if cwd != "" && in.ExplicitCwd {
		w.Cwd = cwd
		w.ExplicitCwd = true
	} else if cwd != "" && w.Cwd == "" {
		w.Cwd = cwd
	} else if w.Cwd == "" && in.FallbackCwd != "" {
		w.Cwd = normCollabCwd(in.FallbackCwd)
	}
	if task := strings.TrimSpace(in.Task); task != "" {
		w.Summary = truncateCollabLine(task, 80)
		if strings.TrimSpace(w.Role) == "" {
			w.Role = truncateCollabLine(task, 32)
		}
		w.DoneAt = 0
		w.DoneSummary = ""
		w.OnboardReminds = 0
	} else if in.ClearDoneOnWork && w.DoneAt > 0 {
		w.DoneAt = 0
		w.DoneSummary = ""
	}
	if in.Tool != "" {
		w.LastTool = in.Tool
	}
	if cmd := truncateCollabLine(in.Command, 96); cmd != "" {
		w.LastCommand = cmd
	}
	if w.State != "running" && w.State != "listening" {
		w.State = "active"
	}
	w.DisplayTitle = formatWorkerTitle(*w)
	w.Lifecycle, w.ActivityDetail = r.computeWorkerLifecycleLocked(w, false, r.inflight[w.ID], now)
	snap = *w
	r.bumpBoardLocked()
	return snap, retirePrevID, true
}

func (s *Store) TouchWorker(p Principal, in CollabTouchInput) CollabWorker {
	actor := strings.TrimSpace(p.Name)
	if s == nil || actor == "" || (p.Admin && !p.Delegated) {
		return CollabWorker{}
	}
	now := time.Now().UnixMilli()
	connID := sanitizeSessionKey(in.SessionKey)
	if in.StatelessHTTP {
		connID = ""
	}
	convHandle := sanitizeConvHandle(in.ConvHandle)
	explicit := strings.TrimSpace(in.ExplicitWorker)
	taskID := strings.TrimSpace(in.TaskID)
	cwd := normCollabCwd(in.Cwd)
	node := strings.TrimSpace(in.Node)
	if node == "" {
		node = "local"
	}
	lbl := s.clientLabel(actor)
	nativeKey, nativeID, allMetaKeys := extractNativeConversationID(actor, in.CallMeta)
	var durableWorkerID string
	if taskID != "" && s.DB != nil {
		_ = s.DB.QueryRow(`SELECT b.worker_id FROM collab_task_bindings b JOIN collab_workers w ON w.id=b.worker_id WHERE b.task_id=? AND w.actor=? AND w.dismissed_at=0`, taskID, actor).Scan(&durableWorkerID)
	}

	s.Collab.mu.Lock()
	s.Collab.initLocked()
	if len(allMetaKeys) > 0 {
		s.Collab.recordMetaLocked(actor, allMetaKeys, nativeKey, now)
	}
	target := s.Collab.resolveTouchTargetLocked(s.Dir, actor, connID, in.ConvHandle, convHandle, explicit, taskID, durableWorkerID, nativeID, in.StatelessHTTP, in.StreamableHTTP, in.ReadOnlyDiscovery, in.Tool)
	snap, retirePrevID, ok := s.Collab.applyWorkerTouchLocked(target, actor, lbl, connID, node, cwd, in, now)
	s.Collab.mu.Unlock()
	if !ok {
		return CollabWorker{}
	}

	if retirePrevID != "" && s.DB != nil {
		var qCnt int
		if qErr := s.DB.QueryRow(`SELECT COUNT(1) FROM collab_messages WHERE to_worker=? AND (state IN ('queued','inflight') OR (state='delivered' AND ack_required=1)) AND expires_at>?`, retirePrevID, now).Scan(&qCnt); qErr != nil {
			s.recordCollabDBError("retire_check:"+retirePrevID, qErr)
		} else if qCnt == 0 {
			var candidate *CollabWorker
			s.Collab.mu.Lock()
			if prev := s.Collab.workers[retirePrevID]; prev != nil && prev.DismissedAt == 0 && !prev.HandleConfirmed && prev.ActiveJob == "" {
				cp := *prev
				cp.DismissedAt = now
				cp.BoundConnID = ""
				candidate = &cp
			}
			s.Collab.mu.Unlock()
			if candidate != nil {
				if saveErr := s.saveCollabWorkerErr(*candidate); saveErr != nil {
					s.recordCollabDBError("retire_save:"+retirePrevID, saveErr)
				} else {
					s.Collab.mu.Lock()
					if prev := s.Collab.workers[retirePrevID]; prev != nil && prev.DismissedAt == 0 && !prev.HandleConfirmed && prev.ActiveJob == "" {
						prev.DismissedAt = now
						prev.BoundConnID = ""
						if prev.ConvHandle != "" {
							delete(s.Collab.byHandle, prev.ConvHandle)
						}
						s.Collab.bumpBoardLocked()
					}
					s.Collab.mu.Unlock()
				}
			}
		}
	}
	s.saveCollabWorker(snap)
	return snap
}
