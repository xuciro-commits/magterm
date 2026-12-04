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
		if e != nil || n < 1 || n > 100 {
			return f, errors.New("limit must be 1..100")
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

// axFeedbackDispatch is an explicit observation write, not an execution or
// collaboration call. No incidental registration or message acknowledgement.
func axFeedbackDispatch(ctx context.Context, s *engine.Store, p engine.Principal, tool string, raw json.RawMessage) (bool, ToolReply, error) {
	if tool != "exec" {
		return false, ToolReply{}, nil
	}
	var envelope struct {
		Capability string `json:"capability"`
		Operation  string `json:"operation"`
	}
	if json.Unmarshal(raw, &envelope) != nil || envelope.Capability != "feedback" {
		return false, ToolReply{}, nil
	}
	invalid := func(msg string) (bool, ToolReply, error) {
		return true, ToolReply{}, engine.WithEffect(errors.New(msg), engine.EffectNone)
	}
	if envelope.Operation != "submit" {
		return invalid("feedback supports submit only")
	}
	var v struct {
		Capability string `json:"capability"`
		Operation  string `json:"operation"`
		Handle     string `json:"handle,omitempty"`
		RequestID  string `json:"request_id,omitempty"`
		Arguments  struct {
			Kind        string `json:"kind,omitempty"`
			Body        string `json:"body"`
			Intent      string `json:"intent,omitempty"`
			Workaround  string `json:"workaround,omitempty"`
			Expectation string `json:"expectation,omitempty"`
			Hypothesis  string `json:"hypothesis,omitempty"`
		} `json:"arguments"`
	}
	if e := decodeBytes(raw, &v); e != nil {
		return invalid("feedback/submit accepts operation, arguments, handle and request_id only")
	}
	in := axSubmitContext(ctx, s, p, v.Handle)
	in.RequestID = v.RequestID
	in.Kind = v.Arguments.Kind
	in.Body = v.Arguments.Body
	in.Intent = v.Arguments.Intent
	in.Workaround = v.Arguments.Workaround
	in.Expectation = v.Arguments.Expectation
	in.Hypothesis = v.Arguments.Hypothesis
	obs, reused, e := s.RecordAXObservation(p, in)
	if e != nil {
		return true, ToolReply{}, e
	}
	return true, ToolReply{Text: fmt.Sprintf("state=ok op=feedback/submit friction=recorded id=%s reused=%t", obs.ID, reused), Structured: map[string]any{"id": obs.ID, "recorded": true, "reused": reused}}, nil
}

func axSubmitContext(ctx context.Context, s *engine.Store, p engine.Principal, handle string) engine.AXSubmitInput {
	st := protocolStatus(s, p.Name)
	return engine.AXSubmitInput{SessionKey: engine.CollabSessionFromContext(ctx), CallMeta: engine.CollabCallMetaFromContext(ctx), ConvHandle: handle, Node: "local", ProtocolVersion: st.ProtocolVersion, ExpectedCatalogHash: st.ExpectedCatalogHash, CatalogState: st.CatalogState, ObservedCatalogHash: st.ObservedCatalogHash, ToolsListedAt: st.ToolsListedAt}
}

// Never attach arbitrary user-provided operation labels to sanitized evidence.
// Resolve identity with the existing authenticated call context; shared
// multiplexed connections without proof have no trace scope.
func bindAXTrace(ctx context.Context, s *engine.Store, p engine.Principal, id uint64, tool string, raw json.RawMessage) {
	if id == 0 || p.Admin || p.Delegated {
		return
	}
	var v struct {
		Handle     string         `json:"handle"`
		Capability string         `json:"capability"`
		Operation  string         `json:"operation"`
		Action     string         `json:"action"`
		Arguments  map[string]any `json:"arguments"`
	}
	if json.Unmarshal(raw, &v) != nil {
		return
	}
	if v.Handle == "" {
		v.Handle, _ = v.Arguments["handle"].(string)
	}
	in := engine.CollabReadOnlyIdentityInput{SessionKey: engine.CollabSessionFromContext(ctx), CallMeta: engine.CollabCallMetaFromContext(ctx), ConvHandle: v.Handle}
	res, e := s.ResolveCollabIdentityReadOnly(p, in)
	if e != nil || res.State != "resolved" {
		return
	}
	capability, op := v.Capability, v.Operation
	switch capability {
	case "", "collab", "catalog", "feedback", "human", "glass", "cua-driver", "agent-browser":
	default:
		// External tool names and arbitrary capability inputs are not evidence.
		capability = "unknown"
	}
	if op == "" {
		op = v.Action
	}
	switch op {
	case "", "board", "checkin", "self", "done", "send", "reply", "withdraw", "ack", "inbox", "wait", "wake", "search", "inspect", "submit", "open", "exec", "close", "list", "resize", "protocol", "discover", "describe", "status", "ask", "confirm", "handoff", "mcp/list", "mcp/describe", "skills/list", "skills/read":
	default:
		op = "other"
	}
	s.Routes.BindAXScope(id, res.Worker.ID, in.SessionKey, res.Confirmed, capability, op)
}

func axErrorClass(err error, rep ToolReply, tool string) string {
	switch {
	case errors.Is(err, engine.ErrDenied):
		return "denied"
	case errors.Is(err, engine.ErrNotFound):
		return "not_found"
	case errors.Is(err, engine.ErrRequestConflict):
		return "conflict"
	case errors.Is(err, engine.ErrAXRateLimited):
		return "rate_limited"
	case errors.Is(err, engine.ErrCapacity):
		return "capacity"
	case errors.Is(err, context.DeadlineExceeded):
		return "timeout"
	case err != nil && engine.ErrorEffect(err) == engine.EffectNone:
		return "invalid_arg"
	case err != nil:
		return "internal"
	case rep.IsError:
		if tool == "exec" || tool == "session" || tool == "io" {
			_, exit := traceReplyOutcome(tool, rep)
			if exit != nil && *exit != 0 {
				return "exec_nonzero"
			}
		}
		return "internal"
	default:
		return "ok"
	}
}
