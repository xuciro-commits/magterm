package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"magterm/internal/mcp"

	"magterm/internal/engine"
)

func axSelfDispatch(ctx context.Context, s *engine.Store, p engine.Principal, tool string, raw json.RawMessage) (bool, ToolReply, error) {
	var head struct {
		Capability string `json:"capability"`
		Operation  string `json:"operation"`
		Action     string `json:"action"`
		ID         string `json:"id"`
	}
	if json.Unmarshal(raw, &head) != nil {
		return false, ToolReply{}, nil
	}
	name := head.Operation
	isNodes := tool == "nodes" && head.Action == "inspect" && head.ID == "self"
	if isNodes {
		name = "self"
	} else if tool != "exec" || head.Capability != "collab" {
		return false, ToolReply{}, nil
	}
	op, ok := collabOperationByName(name)
	if !ok || !op.readOnly {
		return false, ToolReply{}, nil
	}
	// Read-only ingress is deliberately strict: no ACK, task, or other
	// piggyback effects. Handler and argument schema share the registry.
	var v ExecArgs
	if isNodes {
		var req struct {
			Action string `json:"action"`
			ID     string `json:"id"`
			Handle string `json:"handle,omitempty"`
		}
		if e := decodeBytes(raw, &req); e != nil {
			return true, ToolReply{}, engine.WithEffect(errors.New("self is read-only; use only identity and lookup fields"), engine.EffectNone)
		}
		v.Handle = req.Handle
	} else {
		var req struct {
			Capability string         `json:"capability"`
			Operation  string         `json:"operation"`
			Handle     string         `json:"handle,omitempty"`
			Arguments  map[string]any `json:"arguments,omitempty"`
		}
		if e := decodeBytes(raw, &req); e != nil {
			return true, ToolReply{}, engine.WithEffect(errors.New("self is read-only; use only identity and lookup fields"), engine.EffectNone)
		}
		v.Handle = req.Handle
		v.Arguments = req.Arguments
	}
	rep, err := op.run(&collabCall{ctx: ctx, s: s, p: p, v: v, op: name})
	return true, rep, err
}
func collabReadOnlyIdentity(c *collabCall, a CollabSelfArgs) (engine.CollabReadOnlyIdentityInput, error) {
	handle := c.v.Handle
	// Preserve the strict identity conflict check including an explicitly
	// empty arguments.handle.
	if _, ok := c.v.Arguments["handle"]; ok {
		if handle != "" && handle != a.Handle {
			return engine.CollabReadOnlyIdentityInput{}, engine.WithEffect(engine.ErrDenied, engine.EffectNone)
		}
		handle = a.Handle
	}
	return engine.CollabReadOnlyIdentityInput{SessionKey: engine.CollabSessionFromContext(c.ctx), CallMeta: engine.CollabCallMetaFromContext(c.ctx), ConvHandle: handle, ExplicitWorker: a.Worker}, nil
}
func runCollabContinuity(c *collabCall, a collabContinuityArgs) (ToolReply, error) {
	if c.p.Admin || c.p.Delegated {
		return ToolReply{}, engine.WithEffect(engine.ErrDenied, engine.EffectNone)
	}
	identity, err := collabReadOnlyIdentity(c, a.CollabSelfArgs)
	if err != nil {
		return ToolReply{}, err
	}
	view, err := c.s.InspectCollabContinuityContext(c.ctx, c.p, engine.CollabContinuityQuery{Identity: identity, Predecessor: a.Predecessor})
	if err != nil {
		return ToolReply{}, err
	}
	b, err := json.Marshal(view)
	if err != nil {
		return ToolReply{}, err
	}
	return ToolReply{Text: "state=ok op=continuity\n" + string(b) + "\nOwner-bound read-only work evidence, not identity or permission transfer. Verify external effects before repeating; do not ACK or act as the predecessor.", Effect: engine.EffectNone, Structured: map[string]any{"continuity": view}}, nil
}
func runCollabSelf(c *collabCall, a CollabSelfArgs) (ToolReply, error) {
	identity, err := collabReadOnlyIdentity(c, a)
	if err != nil {
		return ToolReply{}, err
	}
	snap, err := c.s.InspectSelfContext(c.p, identity)
	if err != nil {
		return ToolReply{}, err
	}
	b, err := json.Marshal(snap)
	if err != nil {
		return ToolReply{}, err
	}
	hint := "Gateway-visible state only; not recovered chat instructions. Recent terminal receipts are observed execution outcomes, not proof of external business effects. Verify external state before repeating work. For active process jobs cursor=0 is safe reread; RPC jobs use io(id=...)."
	if snap.ContinuityLinked {
		hint += ` Owner assigned a predecessor: exec(capability="collab",operation="continuity") to inspect bounded work evidence.`
	}
	if snap.IdentityState == "unresolved" {
		hint = "Conversation unresolved: use the valid handle from this conversation or establish identity with collab/checkin; no other worker's state was read."
	}
	return ToolReply{Text: "state=ok op=self\n" + string(b) + "\n" + hint, Effect: engine.EffectNone}, nil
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
	mux.HandleFunc("POST /api/v1/ax/observations/{id}/memo", admin(func(w http.ResponseWriter, r *http.Request, p engine.Principal) {
		var in struct {
			Title     string `json:"title"`
			Body      string `json:"body,omitempty"`
			Workspace string `json:"workspace,omitempty"`
			Node      string `json:"node,omitempty"`
			Cwd       string `json:"cwd,omitempty"`
		}
		if e := decode(w, r, &in); e != nil {
			fail(w, e)
			return
		}
		obs, memo, reused, e := s.Store.PromoteAXObservation(r.Context(), p, r.PathValue("id"), engine.MemoAddInput{Title: in.Title, Body: in.Body, Workspace: in.Workspace, Node: in.Node, Cwd: in.Cwd})
		respond(w, map[string]any{"observation": obs, "memo": memo, "reused": reused}, e)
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
	writeCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	obs, reused, e := s.RecordAXObservationContext(writeCtx, p, in)
	if e != nil {
		return true, ToolReply{}, e
	}
	return true, ToolReply{Text: fmt.Sprintf("state=ok op=feedback/submit friction=recorded id=%s reused=%t", obs.ID, reused), Structured: map[string]any{"id": obs.ID, "recorded": true, "reused": reused}}, nil
}

func axSubmitContext(ctx context.Context, s *engine.Store, p engine.Principal, handle string) engine.AXSubmitInput {
	st := protocolStatus(s, p.Name)
	return engine.AXSubmitInput{SessionKey: engine.CollabSessionFromContext(ctx), CallMeta: engine.CollabCallMetaFromContext(ctx), ConvHandle: handle, Node: "local", ProtocolVersion: st.ProtocolVersion, ExpectedCatalogHash: st.ExpectedCatalogHash, CatalogState: st.CatalogState, ObservedCatalogHash: st.ObservedCatalogHash, ToolsListedAt: st.ToolsListedAt}
}

type routeEnvelope struct {
	Node       string `json:"node"`
	Handle     string `json:"handle"`
	Capability string `json:"capability"`
	Operation  string `json:"operation"`
	Action     string `json:"action"`
	Encoding   string `json:"encoding"`
	Arguments  struct {
		Handle string `json:"handle"`
		Node   string `json:"node"`
	} `json:"arguments"`
}

func readRouteEnvelope(raw json.RawMessage) routeEnvelope {
	var v routeEnvelope
	// The real dispatch validates its own arguments; observation is best effort.
	_ = json.Unmarshal(raw, &v)
	if v.Handle == "" {
		v.Handle = v.Arguments.Handle
	}
	if v.Capability == "catalog" && v.Node == "" {
		v.Node = v.Arguments.Node
	}
	return v
}
func bindAXTrace(ctx context.Context, s *engine.Store, p engine.Principal, id uint64, v routeEnvelope) engine.CollabResolvedIdentity {
	if id == 0 || p.Admin || p.Delegated {
		return engine.CollabResolvedIdentity{}
	}
	in := engine.CollabReadOnlyIdentityInput{SessionKey: engine.CollabSessionFromContext(ctx), CallMeta: engine.CollabCallMetaFromContext(ctx), ConvHandle: v.Handle}
	res, e := s.ResolveCollabIdentityReadOnly(p, in)
	if e != nil || res.State != "resolved" {
		return engine.CollabResolvedIdentity{}
	}
	op := v.Operation
	if op == "" {
		op = v.Action
	}
	s.Routes.BindAXScope(id, res.Worker.ID, in.SessionKey, res.Confirmed, v.Capability, op)
	return res
}
func routeKind(tool string, v routeEnvelope) string {
	if v.Capability == "catalog" || tool == "nodes" {
		op := v.Operation
		if tool == "nodes" {
			op = v.Action
		}
		switch op {
		case "search", "discover", "mcp/list", "mcp/tools", "skills/list":
			return "discover"
		case "inspect", "describe", "mcp/describe", "skills/get", "skills/read":
			return "inspect"
		}
	}
	switch tool {
	case "io":
		return "resume"
	case "jobs", "nodes":
		return "query"
	case "exec":
		switch v.Capability {
		case "", "cua-driver", "agent-browser":
			return "execute"
		case "memo", "collab", "catalog", "feedback", "human", "glass":
			return "control"
		default:
			return "execute"
		}
	case "session":
		if v.Action == "list" {
			return "query"
		}
		return "execute"
	}
	return "other"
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
	case errors.Is(err, context.DeadlineExceeded), errors.Is(err, context.Canceled):
		return "timeout"
	case err != nil && engine.ErrorEffect(err) == engine.EffectNone:
		return "invalid_arg"
	case err != nil:
		return "internal"
	case rep.IsError || (rep.Native != nil && rep.Native.IsError):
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

type axFrictionInput struct {
	Present   bool
	Body      string
	Handle    string
	RequestID string
}

func readAXFriction(tool string, raw json.RawMessage) axFrictionInput {
	switch tool {
	case "exec", "session", "io":
	default:
		return axFrictionInput{}
	}
	var v struct {
		Friction  *string        `json:"friction"`
		Handle    string         `json:"handle"`
		RequestID string         `json:"request_id"`
		Arguments map[string]any `json:"arguments"`
	}
	if json.Unmarshal(raw, &v) != nil || v.Friction == nil {
		return axFrictionInput{}
	}
	if v.Handle == "" {
		v.Handle, _ = v.Arguments["handle"].(string)
	}
	return axFrictionInput{Present: true, Body: *v.Friction, Handle: v.Handle, RequestID: v.RequestID}
}
func stripAXFriction(raw json.RawMessage) json.RawMessage {
	var v map[string]json.RawMessage
	if json.Unmarshal(raw, &v) != nil || v == nil {
		return raw
	}
	delete(v, "friction")
	b, e := json.Marshal(v)
	if e != nil {
		return raw
	}
	return b
}
func recordAXFriction(ctx context.Context, s *engine.Store, p engine.Principal, v axFrictionInput, node string) string {
	if strings.TrimSpace(v.Body) == "" {
		return "friction=skipped reason=invalid_arg"
	}
	writeCtx, cancel := context.WithTimeout(ctx, 250*time.Millisecond)
	defer cancel()
	in := axSubmitContext(writeCtx, s, p, v.Handle)
	in.Piggyback = true
	in.RequestID = v.RequestID
	in.Node = node
	in.Body = v.Body
	obs, reused, e := s.RecordAXObservationContext(writeCtx, p, in)
	if e != nil {
		if engine.ErrorEffect(e) == engine.EffectUnknown {
			return "friction=uncertain"
		}
		return "friction=skipped reason=" + axErrorClass(e, ToolReply{}, "")
	}
	return fmt.Sprintf("friction=recorded id=%s reused=%t", obs.ID, reused)
}
func attachAXFrictionReceipt(rep *ToolReply, receipt string) {
	if rep.Native != nil {
		copyResult := *rep.Native
		meta := mcp.Meta{}
		for k, v := range copyResult.Meta {
			meta[k] = v
		}
		meta["magterm/friction"] = receipt
		copyResult.Meta = meta
		rep.Native = &copyResult
		return
	}
	if rep.Structured != nil {
		rep.Structured["friction_receipt"] = receipt
	}
	if strings.HasPrefix(rep.Text, "[magterm.") || strings.HasPrefix(rep.Text, "[ax.") {
		rep.Text = "[magterm.control] " + receipt + "\n" + rep.Text
	} else {
		rep.Text = appendHeaderControlTail(rep.Text, "[magterm.control] "+receipt)
	}
}
