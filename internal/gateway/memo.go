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

// Dynamic gateway-local capability. It never dispatches a process, switches
// endpoint, or consumes collaboration mail merely to read a memo.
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
	if len(v.Arguments) == 0 {
		v.Arguments = json.RawMessage("{}")
	}
	if strings.TrimSpace(string(v.Arguments)) == "null" {
		return bad(errors.New("arguments must be an object"))
	}
	if v.Operation != "add" && (v.Handle != "" || v.RequestID != "") {
		return bad(errors.New("handle and request_id are supported by memo/add only"))
	}
	ok := func(value any, e error, readOnly bool) (bool, ToolReply, error) {
		if e != nil {
			return true, ToolReply{}, e
		}
		b, e := json.Marshal(value)
		if e != nil {
			return true, ToolReply{}, e
		}
		rep := ToolReply{Text: "state=ok op=memo/" + v.Operation + "\n" + string(b), Structured: map[string]any{"result": value}}
		if readOnly {
			rep.Effect = engine.EffectNone
		}
		return true, rep, nil
	}
	switch v.Operation {
	case "add":
		var a memoAddRequest
		if e := decodeBytes(v.Arguments, &a); e != nil {
			return bad(e)
		}
		if v.RequestID != "" && a.RequestID != "" && v.RequestID != a.RequestID {
			return bad(errors.New("conflicting request_id"))
		}
		if v.RequestID != "" {
			a.RequestID = v.RequestID
		}
		in := a.input()
		in.Identity = engine.CollabReadOnlyIdentityInput{SessionKey: engine.CollabSessionFromContext(ctx), CallMeta: engine.CollabCallMetaFromContext(ctx), ConvHandle: v.Handle}
		m, reused, e := s.AddMemoContext(ctx, p, in)
		return ok(map[string]any{"memo": m, "reused": reused}, e, false)
	case "get":
		var a struct {
			ID string `json:"id"`
		}
		if e := decodeBytes(v.Arguments, &a); e != nil {
			return bad(e)
		}
		m, e := s.GetMemoContext(ctx, p, a.ID)
		return ok(m, e, true)
	case "list":
		var a memoListRequest
		if e := decodeBytes(v.Arguments, &a); e != nil {
			return bad(e)
		}
		if a.Limit <= 0 {
			a.Limit = 10
		}
		a.Limit = min(a.Limit, 30)
		if a.Status == "" {
			a.Status = "active"
		}
		if a.BeforeSeq < 0 {
			return bad(errors.New("before_seq must not be negative"))
		}
		m, e := s.ListMemosContext(ctx, p, a.filter())
		if e != nil {
			return true, ToolReply{}, e
		}
		// Keep listing compact; fetch full content by ID using memo/get.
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
		return ok(map[string]any{"items": items, "counts": m.Counts, "has_more": m.HasMore, "next_before_seq": m.NextBeforeSeq, "detail": "memo/get by id"}, nil, true)
	case "update":
		var a struct {
			ID string `json:"id"`
			engine.MemoUpdateInput
		}
		if e := decodeBytes(v.Arguments, &a); e != nil {
			return bad(e)
		}
		m, e := s.UpdateMemoContext(ctx, p, a.ID, a.MemoUpdateInput)
		return ok(m, e, false)
	case "done":
		var a struct {
			ID         string  `json:"id"`
			Resolution *string `json:"resolution,omitempty"`
		}
		if e := decodeBytes(v.Arguments, &a); e != nil {
			return bad(e)
		}
		status := "done"
		m, e := s.UpdateMemoContext(ctx, p, a.ID, engine.MemoUpdateInput{Status: &status, Resolution: a.Resolution})
		return ok(m, e, false)
	default:
		return bad(errors.New("memo supports add, get, list, update, done"))
	}
}

// The same HTTP handler powers the owner desktop and already-paired mobile
// console. Source identity is supplied by the authenticated wrapper, not JSON.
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
