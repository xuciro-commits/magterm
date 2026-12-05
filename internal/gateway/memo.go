package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"

	"magterm/internal/engine"
	"magterm/internal/mcp"
)

type memoAddRequest struct {
	RequestID string `json:"request_id,omitempty"`
	Kind      string `json:"kind,omitempty"`
	Title     string `json:"title"`
	Body      string `json:"body,omitempty"`
	WhenHint  string `json:"when_hint,omitempty"`
	Workspace string `json:"workspace,omitempty"`
	Node      string `json:"node,omitempty"`
	Cwd       string `json:"cwd,omitempty"`
}

func (v memoAddRequest) input() engine.MemoAddInput {
	return engine.MemoAddInput{RequestID: v.RequestID, Kind: v.Kind, Title: v.Title, Body: v.Body, WhenHint: v.WhenHint, Workspace: v.Workspace, Node: v.Node, Cwd: v.Cwd}
}

type memoListRequest struct {
	Status    string `json:"status,omitempty"`
	Kind      string `json:"kind,omitempty"`
	Workspace string `json:"workspace,omitempty"`
	Node      string `json:"node,omitempty"`
	Query     string `json:"query,omitempty"`
	Limit     int    `json:"limit,omitempty"`
	BeforeSeq int64  `json:"before_seq,omitempty"`
}

func (v memoListRequest) filter() engine.MemoListFilter {
	return engine.MemoListFilter{Status: v.Status, Kind: v.Kind, Workspace: v.Workspace, Node: v.Node, Query: v.Query, Limit: v.Limit, BeforeSeq: v.BeforeSeq}
}

type memoCall struct {
	ctx               context.Context
	store             *engine.Store
	principal         engine.Principal
	handle, requestID string
}

type memoOperation struct {
	help     operationSpec
	readOnly bool
	schema   map[string]any
	run      func(memoCall, json.RawMessage) (any, error)
}

func defineMemoOperation[A any](help operationSpec, readOnly bool, fn func(memoCall, A) (any, error)) memoOperation {
	return memoOperation{help: help, readOnly: readOnly, schema: mcp.InputSchemaFor[A](), run: func(c memoCall, raw json.RawMessage) (any, error) {
		var a A
		if e := decodeBytes(raw, &a); e != nil {
			return nil, engine.WithEffect(e, engine.EffectNone)
		}
		return fn(c, a)
	}}
}

type memoGetRequest struct {
	ID string `json:"id"`
}
type memoUpdateRequest struct {
	ID string `json:"id"`
	engine.MemoUpdateInput
}
type memoDoneRequest struct {
	ID         string  `json:"id"`
	Resolution *string `json:"resolution,omitempty"`
}

var memoOperations = []memoOperation{
	defineMemoOperation(operationSpec{"memo.add", "Capture a memo / 记录随身备忘", "memo backlog idea ops followup bug research 需求 收件箱 待办 备忘 灵感 运维 记录", `exec(capability="memo",operation="add",request_id="unique-id",arguments={"title":"..."}) — optional body, kind (idea|ops|followup|bug|research), node, cwd, when_hint. Capture is not task execution. Keep the same request_id for retry.`}, false, func(c memoCall, a memoAddRequest) (any, error) {
		if c.requestID != "" && a.RequestID != "" && c.requestID != a.RequestID {
			return nil, engine.WithEffect(errors.New("conflicting request_id"), engine.EffectNone)
		}
		if c.requestID != "" {
			a.RequestID = c.requestID
		}
		in := a.input()
		in.Identity = engine.CollabReadOnlyIdentityInput{SessionKey: engine.CollabSessionFromContext(c.ctx), CallMeta: engine.CollabCallMetaFromContext(c.ctx), ConvHandle: c.handle}
		m, reused, e := c.store.AddMemoContext(c.ctx, c.principal, in)
		return map[string]any{"memo": m, "reused": reused}, e
	}),
	defineMemoOperation(operationSpec{"memo.list", "Find saved memos / 查询备忘", "memo backlog list search 收件箱 待办 查询 备忘", `exec(capability="memo",operation="list",arguments={"query":"..."}) — optional status, node, workspace, limit and before_seq; get full body using memo/get.`}, true, func(c memoCall, a memoListRequest) (any, error) {
		if a.Limit <= 0 {
			a.Limit = 10
		}
		a.Limit = min(a.Limit, 30)
		if a.Status == "" {
			a.Status = "active"
		}
		if a.BeforeSeq < 0 {
			return nil, engine.WithEffect(errors.New("before_seq must not be negative"), engine.EffectNone)
		}
		m, e := c.store.ListMemosContext(c.ctx, c.principal, a.filter())
		if e != nil {
			return nil, e
		}
		type brief struct {
			ID        string `json:"id"`
			Seq       int64  `json:"seq"`
			Kind      string `json:"kind"`
			Status    string `json:"status"`
			Title     string `json:"title"`
			Node      string `json:"node,omitempty"`
			Workspace string `json:"workspace,omitempty"`
			WhenHint  string `json:"when_hint,omitempty"`
		}
		items := make([]brief, 0, len(m.Items))
		for _, x := range m.Items {
			items = append(items, brief{x.ID, x.Seq, x.Kind, x.Status, x.Title, x.Node, x.Workspace, x.WhenHint})
		}
		return map[string]any{"items": items, "counts": m.Counts, "has_more": m.HasMore, "next_before_seq": m.NextBeforeSeq, "detail": "memo/get by id"}, nil
	}),
	defineMemoOperation(operationSpec{"memo.get", "Read a memo / 查看备忘详情", "memo get detail 备忘 详情", `exec(capability="memo",operation="get",arguments={"id":"mm_..."})`}, true, func(c memoCall, a memoGetRequest) (any, error) {
		return c.store.GetMemoContext(c.ctx, c.principal, a.ID)
	}),
	defineMemoOperation(operationSpec{"memo.update", "Update or archive a memo / 修改归档备忘", "memo update archive reopen triage 修改 归档 备忘", `exec(capability="memo",operation="update",arguments={"id":"mm_...","status":"triaged"}) — status triaged|archived|open; optional title/body; send only changed fields.`}, false, func(c memoCall, a memoUpdateRequest) (any, error) {
		return c.store.UpdateMemoContext(c.ctx, c.principal, a.ID, a.MemoUpdateInput)
	}),
	defineMemoOperation(operationSpec{"memo.done", "Finish a memo / 备忘结项", "memo done complete 完成 结项 待办 备忘", `exec(capability="memo",operation="done",arguments={"id":"mm_...","resolution":"verified result"}) — mark completed only after actual work; no dispatch.`}, false, func(c memoCall, a memoDoneRequest) (any, error) {
		status := "done"
		return c.store.UpdateMemoContext(c.ctx, c.principal, a.ID, engine.MemoUpdateInput{Status: &status, Resolution: a.Resolution})
	}),
}

func memoHelpEntries() []operationSpec {
	out := make([]operationSpec, 0, len(memoOperations))
	for _, op := range memoOperations {
		out = append(out, op.help)
	}
	return out
}
func memoOperationByKey(key string) (memoOperation, bool) {
	for _, op := range memoOperations {
		if op.help.key == key {
			return op, true
		}
	}
	return memoOperation{}, false
}

func memoDispatch(ctx context.Context, s *engine.Store, p engine.Principal, tool string, raw json.RawMessage) (bool, ToolReply, error) {
	if tool != "exec" {
		return false, ToolReply{}, nil
	}
	var head struct {
		Capability string `json:"capability"`
	}
	if json.Unmarshal(raw, &head) != nil || head.Capability != "memo" {
		return false, ToolReply{}, nil
	}
	bad := func(e error) (bool, ToolReply, error) {
		return true, ToolReply{}, engine.WithEffect(e, engine.EffectNone)
	}
	var v struct {
		Capability string          `json:"capability"`
		Operation  string          `json:"operation"`
		Handle     string          `json:"handle,omitempty"`
		RequestID  string          `json:"request_id,omitempty"`
		Arguments  json.RawMessage `json:"arguments"`
	}
	if e := decodeBytes(raw, &v); e != nil {
		return bad(e)
	}
	op, ok := memoOperationByKey("memo." + v.Operation)
	if !ok {
		return bad(errors.New("unknown memo operation; inspect memo.* in catalog"))
	}
	if len(v.Arguments) == 0 {
		v.Arguments = json.RawMessage("{}")
	}
	if strings.TrimSpace(string(v.Arguments)) == "null" {
		return bad(errors.New("arguments must be an object"))
	}
	if v.Operation != "add" && v.RequestID != "" {
		return bad(errors.New("request_id is supported by memo/add only"))
	}
	// Handle is optional conversation evidence, not authorization. Memo access
	// remains principal/workspace scoped in the store, even for read calls.
	if !op.readOnly && !p.Admin && !p.Delegated && (engine.CollabStatelessHTTP(ctx) || engine.NamedLocalTransport(engine.CollabSessionFromContext(ctx))) {
		if _, _, _, _, err := prepareDispatchCollab(ctx, s, p, "local", tool, raw); err != nil {
			return bad(err)
		}
	}
	value, e := op.run(memoCall{ctx, s, p, v.Handle, v.RequestID}, v.Arguments)
	if e != nil {
		return true, ToolReply{}, e
	}
	b, e := json.Marshal(value)
	if e != nil {
		return true, ToolReply{}, e
	}
	rep := ToolReply{Text: "state=ok op=memo/" + v.Operation + "\n" + string(b), Structured: map[string]any{"result": value}}
	if op.readOnly {
		rep.Effect = engine.EffectNone
	}
	return true, rep, nil
}

func memoHTTP(s *engine.Store, w http.ResponseWriter, r *http.Request, p engine.Principal, source string) {
	if !p.IsOwner() {
		fail(w, engine.ErrDenied)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	ctx := r.Context()
	id := r.PathValue("id")
	switch r.Method {
	case http.MethodGet:
		if id != "" {
			v, e := s.GetMemoContext(ctx, p, id)
			respond(w, v, e)
			return
		}
		q := r.URL.Query()
		limit, before := 50, int64(0)
		var e error
		if v := q.Get("limit"); v != "" {
			limit, e = strconv.Atoi(v)
			if e != nil || limit < 1 || limit > 100 {
				fail(w, errors.New("limit must be 1..100"))
				return
			}
		}
		if v := q.Get("before_seq"); v != "" {
			before, e = strconv.ParseInt(v, 10, 64)
			if e != nil || before < 1 {
				fail(w, errors.New("invalid before_seq"))
				return
			}
		}
		status := q.Get("status")
		if status == "" {
			status = "active"
		}
		v, e := s.ListMemosContext(ctx, p, engine.MemoListFilter{Status: status, Kind: q.Get("kind"), Node: q.Get("node"), Workspace: q.Get("workspace"), Query: q.Get("query"), Limit: limit, BeforeSeq: before})
		respond(w, v, e)
	case http.MethodPost:
		var a memoAddRequest
		if e := decode(w, r, &a); e != nil {
			fail(w, e)
			return
		}
		in := a.input()
		in.AuthorSource = source
		v, reused, e := s.AddMemoContext(ctx, p, in)
		respond(w, map[string]any{"memo": v, "reused": reused}, e)
	case http.MethodPatch:
		var a engine.MemoUpdateInput
		if e := decode(w, r, &a); e != nil {
			fail(w, e)
			return
		}
		v, e := s.UpdateMemoContext(ctx, p, id, a)
		respond(w, v, e)
	default:
		fail(w, fmt.Errorf("unsupported memo method %s", r.Method))
	}
}

func (s Server) registerMemoRoutes(mux *http.ServeMux) {
	h := s.auth(func(w http.ResponseWriter, r *http.Request, p engine.Principal) { memoHTTP(s.Store, w, r, p, "owner") })
	for _, pattern := range []string{"GET /api/v1/memos", "POST /api/v1/memos", "GET /api/v1/memos/{id}", "PATCH /api/v1/memos/{id}"} {
		mux.HandleFunc(pattern, h)
	}
}
