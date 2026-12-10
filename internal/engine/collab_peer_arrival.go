package engine

import (
	"fmt"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"time"
)

const collabPeerSeenCap = 128

func (r *CollabRuntime) ensurePeerSeenBaselineLocked(viewer *CollabWorker) map[string]struct{} {
	seen := r.peerSeen[viewer.ID]
	if seen != nil {
		return seen
	}
	seen = map[string]struct{}{}
	r.peerSeen[viewer.ID] = seen
	var preExisting []string
	for _, w := range r.workers {
		if w == nil || w.ID == viewer.ID || w.DismissedAt > 0 {
			continue
		}
		if w.CreatedAt <= viewer.CreatedAt {
			preExisting = append(preExisting, w.ID)
		}
	}
	sort.Strings(preExisting)
	for _, id := range preExisting {
		r.rememberPeerSeenLocked(viewer.ID, id)
	}
	return seen
}

func (r *CollabRuntime) rememberPeerSeenLocked(viewerID, peerID string) {
	if viewerID == "" || peerID == "" {
		return
	}
	seen := r.peerSeen[viewerID]
	if seen == nil {
		seen = map[string]struct{}{}
		r.peerSeen[viewerID] = seen
	}
	if _, ok := seen[peerID]; ok {
		return
	}
	order := r.peerSeenOrder[viewerID]
	for len(seen) >= collabPeerSeenCap && len(order) > 0 {
		oldest := order[0]
		order = order[1:]
		delete(seen, oldest)
	}
	seen[peerID] = struct{}{}
	r.peerSeenOrder[viewerID] = append(order, peerID)
}

func (r *CollabRuntime) forgetDismissedPeerLocked(workerID string) {
	delete(r.peerSeen, workerID)
	delete(r.peerSeenOrder, workerID)
	for viewerID, seen := range r.peerSeen {
		if _, ok := seen[workerID]; !ok {
			continue
		}
		delete(seen, workerID)
		if order := r.peerSeenOrder[viewerID]; len(order) > 0 {
			r.peerSeenOrder[viewerID] = slices.DeleteFunc(order, func(id string) bool { return id == workerID })
		}
	}
}

// NextPeerArrivalHint emits a one-shot edge control hint when new authorized
// peers enter the same workspace (or same explicit Cwd for unrestricted actors)
// after viewer started, never repeating for already-observed peers.
func (s *Store) NextPeerArrivalHint(p Principal, viewer CollabWorker) string {
	if s == nil || s.DB == nil || viewer.ID == "" || p.Admin || p.Delegated || !p.AllowsCollab() {
		return ""
	}
	rows, err := s.DB.Query(`SELECT c.name, COALESCE(c.workspace,'')
		FROM clients c LEFT JOIN client_grants g ON g.name = c.name
		WHERE c.revoked = 0 AND COALESCE(g.disallow_collab, 0) = 0`)
	if err != nil {
		return ""
	}
	actorWS := map[string]string{}
	for rows.Next() {
		var name, ws string
		if rows.Scan(&name, &ws) == nil && name != "" {
			actorWS[name] = strings.TrimSpace(ws)
		}
	}
	_ = rows.Close()
	viewerWS, ok := actorWS[viewer.Actor]
	if !ok {
		return ""
	}
	viewerCwd := normCollabCwd(viewer.Cwd)

	now := time.Now().UnixMilli()
	type arrivedPeer struct {
		id        string
		role      string
		createdAt int64
	}
	var arrived []arrivedPeer

	s.Collab.mu.Lock()
	s.Collab.initLocked()
	liveViewer := s.Collab.workers[viewer.ID]
	if liveViewer == nil || liveViewer.DismissedAt > 0 {
		s.Collab.mu.Unlock()
		return ""
	}
	seen := s.Collab.ensurePeerSeenBaselineLocked(liveViewer)
	activeWaiters := map[string]bool{}
	for _, wt := range s.Collab.waiters {
		if wt.workerID != "" && wt.listening {
			activeWaiters[wt.workerID] = true
		}
	}
	for _, other := range s.Collab.workers {
		if other == nil || other.ID == liveViewer.ID || other.DismissedAt > 0 || other.DoneAt > 0 {
			continue
		}
		if other.CreatedAt < liveViewer.CreatedAt || (other.CreatedAt == liveViewer.CreatedAt && other.ID < liveViewer.ID) {
			s.Collab.rememberPeerSeenLocked(liveViewer.ID, other.ID)
			continue
		}
		if _, already := seen[other.ID]; already {
			continue
		}
		peerWS, allowed := actorWS[other.Actor]
		if !allowed {
			continue
		}
		sameScope := false
		if viewerWS != "" {
			sameScope = peerWS == viewerWS
			if sameScope && liveViewer.Node == "local" && other.Node == "local" && liveViewer.ExplicitCwd && other.ExplicitCwd {
				// A broad workspace can contain several unrelated projects.
				sep := string(filepath.Separator)
				a, b := strings.TrimSuffix(liveViewer.Cwd, sep), strings.TrimSuffix(other.Cwd, sep)
				sameScope = a == b || strings.HasPrefix(a, b+sep) || strings.HasPrefix(b, a+sep)
			}
		} else if peerWS == "" {
			otherCwd := normCollabCwd(other.Cwd)
			sameScope = other.Node == liveViewer.Node && viewerCwd != "" && viewerCwd == otherCwd
		}
		if !sameScope {
			continue
		}
		onlineActive := activeWaiters[other.ID] ||
			(s.Collab.isConnOnlineLocked(other.Actor, other.BoundConnID, other.LastSeenAt, now) &&
				now-other.LastSeenAt <= CollabActiveWindow.Milliseconds())
		if !onlineActive {
			continue
		}
		s.Collab.rememberPeerSeenLocked(liveViewer.ID, other.ID)
		role := strings.TrimSpace(other.OwnerAlias)
		if role == "" {
			role = strings.TrimSpace(other.Role)
		}
		arrived = append(arrived, arrivedPeer{
			id:        other.ID,
			role:      truncateCollabLine(role, 24),
			createdAt: other.CreatedAt,
		})
	}
	s.Collab.mu.Unlock()

	if len(arrived) == 0 {
		return ""
	}
	sort.Slice(arrived, func(i, j int) bool {
		if arrived[i].createdAt != arrived[j].createdAt {
			return arrived[i].createdAt < arrived[j].createdAt
		}
		return arrived[i].id < arrived[j].id
	})
	const maxInline = 3
	parts := make([]string, 0, min(len(arrived), maxInline)+1)
	for i := 0; i < len(arrived) && i < maxInline; i++ {
		item := arrived[i].id
		if arrived[i].role != "" {
			item += fmt.Sprintf("(%q)", arrived[i].role)
		}
		parts = append(parts, item)
	}
	if len(arrived) > maxInline {
		parts = append(parts, fmt.Sprintf("+%d", len(arrived)-maxInline))
	}
	return "peer_joined=" + strings.Join(parts, ",")
}
