package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"

	"magterm/internal/engine"
)

// Self is deliberately dispatched before prepareDispatchCollab: observing
// recovery state must not create a worker or acknowledge/deliver messages.
func axSelfDispatch(ctx context.Context, s *engine.Store, p engine.Principal, tool string, raw json.RawMessage) (bool, ToolReply, error) {
	var v struct {
		Capability string                     `json:"capability"`
		Operation  string                     `json:"operation"`
		Action     string                     `json:"action"`
		ID         string                     `json:"id"`
		Handle     string                     `json:"handle"`
		Arguments  map[string]json.RawMessage `json:"arguments"`
	}
	if json.Unmarshal(raw, &v) != nil {
		return false, ToolReply{}, nil
	}
	isNodes := tool == "nodes" && v.Action == "inspect" && v.ID == "self"
	isExec := tool == "exec" && v.Capability == "collab" && v.Operation == "self"
	if !isNodes && !isExec {
		return false, ToolReply{}, nil
	}
	var keys map[string]json.RawMessage
	_ = json.Unmarshal(raw, &keys)
	allowed := map[string]bool{"handle": true}
	if isNodes {
		allowed["action"] = true
		allowed["id"] = true
	} else {
		allowed["capability"] = true
		allowed["operation"] = true
		allowed["arguments"] = true
	}
	for k := range keys {
		if !allowed[k] {
			return true, ToolReply{}, engine.WithEffect(errors.New("self is read-only; use only identity and lookup fields"), engine.EffectNone)
		}
	}
	var worker string
	for k, b := range v.Arguments {
		var value string
		if json.Unmarshal(b, &value) != nil {
			return true, ToolReply{}, engine.WithEffect(errors.New("invalid self identity argument"), engine.EffectNone)
		}
		switch k {
		case "handle":
			if v.Handle != "" && v.Handle != value {
				return true, ToolReply{}, engine.WithEffect(engine.ErrDenied, engine.EffectNone)
			}
			v.Handle = value
		case "worker":
			worker = value
		default:
			return true, ToolReply{}, engine.WithEffect(errors.New("unknown self argument"), engine.EffectNone)
		}
	}
	snap, err := s.InspectSelfContext(p, engine.CollabReadOnlyIdentityInput{SessionKey: engine.CollabSessionFromContext(ctx), CallMeta: engine.CollabCallMetaFromContext(ctx), ConvHandle: v.Handle, ExplicitWorker: worker})
	if err != nil {
		return true, ToolReply{}, err
	}
	b, err := json.Marshal(snap)
	if err != nil {
		return true, ToolReply{}, err
	}
	hint := "Gateway-visible state only; not recovered chat instructions. For process jobs cursor=0 is safe reread; RPC jobs use io(id=...)."
	if snap.IdentityState == "unresolved" {
		hint = "Conversation unresolved: use the valid handle from this conversation or establish identity with collab/checkin; no other worker's state was read."
	}
	return true, ToolReply{Text: "state=ok op=self\n" + string(b) + "\n" + hint, Effect: engine.EffectNone}, nil
}

func axQueryFilter(r *http.Request) (engine.AXQueryFilter, error) {
	q := r.URL.Query()
	f := engine.AXQueryFilter{Status: q.Get("status"), SignatureHint: q.Get("signature"), ClusterKey: q.Get("cluster"), Actor: q.Get("actor"), WorkerID: q.Get("worker")}
	if v := q.Get("limit"); v != "" {
		n, e := strconv.Atoi(v)
		if e != nil || n < 1 || n > 200 {
			return f, errors.New("limit must be 1..200")
		}
		f.Limit = n
	}
	if v := q.Get("before_seq"); v != "" {
		n, e := strconv.ParseInt(v, 10, 64)
		if e != nil || n < 1 {
			return f, errors.New("invalid before_seq")
		}
		f.BeforeSeq = n
	}
	return f, nil
}

func (s Server) registerAXRoutes(mux *http.ServeMux) {
	admin := func(fn func(http.ResponseWriter, *http.Request, engine.Principal)) http.HandlerFunc {
		return s.auth(func(w http.ResponseWriter, r *http.Request, p engine.Principal) {
			if !p.IsOwner() {
				fail(w, engine.ErrDenied)
				return
			}
			w.Header().Set("Cache-Control", "no-store")
			fn(w, r, p)
		})
	}
	mux.HandleFunc("GET /api/v1/ax/observations", admin(func(w http.ResponseWriter, r *http.Request, p engine.Principal) {
		f, e := axQueryFilter(r)
		if e != nil {
			fail(w, e)
			return
		}
		list, e := s.Store.ListAXObservations(p, f)
		respond(w, list, e)
	}))
	mux.HandleFunc("PATCH /api/v1/ax/observations/{id}", admin(func(w http.ResponseWriter, r *http.Request, p engine.Principal) {
		var in struct {
			Status        *string        `json:"status"`
			ClusterKey    *string        `json:"cluster_key"`
			LoopLevel     *string        `json:"loop_level"`
			Scores        map[string]int `json:"scores"`
			Notes         *string        `json:"notes"`
			ResolutionRef *string        `json:"resolution_ref"`
		}
		if e := decode(w, r, &in); e != nil {
			fail(w, e)
			return
		}
		obs, e := s.Store.UpdateAXObservationTriage(p, r.PathValue("id"), engine.AXTriagePatch{Status: in.Status, ClusterKey: in.ClusterKey, LoopLevel: in.LoopLevel, Scores: in.Scores, Notes: in.Notes, ResolutionRef: in.ResolutionRef})
		respond(w, obs, e)
	}))
	mux.HandleFunc("GET /api/v1/ax/observations/export", admin(func(w http.ResponseWriter, r *http.Request, p engine.Principal) {
		if f := r.URL.Query().Get("format"); f != "" && f != "markdown" {
			fail(w, fmt.Errorf("unsupported export format"))
			return
		}
		f, e := axQueryFilter(r)
		if e != nil {
			fail(w, e)
			return
		}
		md, e := s.Store.ExportAXObservationsMarkdown(p, f)
		if e != nil {
			fail(w, e)
			return
		}
		w.Header().Set("Content-Type", "text/markdown; charset=utf-8")
		w.Header().Set("Content-Disposition", "attachment; filename=ax-observations.md")
		_, _ = w.Write([]byte(md))
	}))
}
