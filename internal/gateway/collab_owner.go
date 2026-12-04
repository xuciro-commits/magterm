package gateway

import (
	"errors"
	"net/http"
	"strconv"

	"magterm/internal/engine"
)

// The owner view is distinct from the AI mailbox. Only an authenticated
// owner console (including an explicitly paired mobile device) may mutate it.
func ownerInboxHTTP(s *engine.Store, w http.ResponseWriter, r *http.Request, p engine.Principal) {
	if !p.IsOwner() {
		fail(w, engine.ErrDenied)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	if r.Method == http.MethodGet {
		q := r.URL.Query()
		limit := 30
		if raw := q.Get("limit"); raw != "" {
			v, e := strconv.Atoi(raw)
			if e != nil || v < 1 || v > 100 {
				fail(w, errors.New("limit must be 1..100"))
				return
			}
			limit = v
		}
		v, e := s.InspectOwnerInboxContext(r.Context(), p, engine.OwnerInboxFilter{View: q.Get("view"), Worker: q.Get("worker"), Limit: limit, Before: q.Get("before")})
		respond(w, v, e)
		return
	}
	var req struct {
		MessageIDs []string `json:"message_ids"`
	}
	if e := decode(w, r, &req); e != nil {
		fail(w, e)
		return
	}
	if len(req.MessageIDs) == 0 || len(req.MessageIDs) > 100 {
		fail(w, errors.New("message_ids must contain 1..100 IDs"))
		return
	}
	switch r.PathValue("action") {
	case "ack":
		ids, e := s.AcknowledgeOwnerMessages(p, req.MessageIDs)
		respond(w, map[string]any{"acknowledged": ids}, e)
	case "resolve":
		ids, e := s.DismissOwnerPendingReplies(p, req.MessageIDs)
		respond(w, map[string]any{"resolved": ids}, e)
	default:
		fail(w, engine.ErrNotFound)
	}
}
