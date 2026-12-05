package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"

	"magterm/internal/engine"
)

type issueCreateRequest struct {
	memoAddRequest
	Labels               []string `json:"labels,omitempty"`
	ReviewState          string   `json:"review_state,omitempty"`
	CandidateFingerprint string   `json:"candidate_fingerprint,omitempty"`
}
type issueListRequest struct {
	memoListRequest
	Label       string `json:"label,omitempty"`
	Assignee    string `json:"assignee,omitempty"`
	ReviewState string `json:"review_state,omitempty"`
}
type issueGetRequest struct {
	ID        string `json:"id"`
	BeforeSeq int64  `json:"before_seq,omitempty"`
}
type issueUpdateRequest struct {
	ID string `json:"id"`
	engine.IssuePatch
}

func (v issueListRequest) issueFilter() engine.MemoListFilter {
	f := v.filter()
	if f.Status == "" || f.Status == "open" {
		f.Status = "active"
	}
	f.Label = v.Label
	f.Assignee = v.Assignee
	f.ReviewState = v.ReviewState
	f.IssueBrief = true
	return f
}
func issueIdentity(c memoCall) engine.CollabReadOnlyIdentityInput {
	return engine.CollabReadOnlyIdentityInput{SessionKey: engine.CollabSessionFromContext(c.ctx), CallMeta: engine.CollabCallMetaFromContext(c.ctx), ConvHandle: c.handle}
}
func normalizeIssueCreateKind(kind string, labels []string) (string, []string) {
	k := strings.ToLower(strings.TrimSpace(kind))
	switch k {
	case "enhancement", "feature":
		return "idea", append(labels, k)
	case "task":
		return "followup", append(labels, k)
	default:
		return kind, labels
	}
}

func createIssue(c memoCall, a issueCreateRequest) (any, error) {
	if c.requestID != "" && a.RequestID != "" && c.requestID != a.RequestID {
		return nil, engine.WithEffect(errors.New("conflicting request_id"), engine.EffectNone)
	}
	if c.requestID != "" {
		a.RequestID = c.requestID
	}
	a.Kind, a.Labels = normalizeIssueCreateKind(a.Kind, a.Labels)
	in := a.input()
	in.Labels = a.Labels
	in.ReviewState = a.ReviewState
	in.CandidateFingerprint = a.CandidateFingerprint
	in.Identity = issueIdentity(c)
	m, reused, e := c.store.AddMemoContext(c.ctx, c.principal, in)
	return map[string]any{"issue": m, "reused": reused}, e
}

var issueOperations []memoOperation

func buildIssueOperations() []memoOperation {
	return []memoOperation{
		defineMemoOperation(operationSpec{"issue.create", "Create an Issue / 新建 Issue", "issue create bug enhancement idea task issue 反馈 问题 需求 新建", `exec(capability="issue",operation="create",request_id="unique-id",arguments={"title":"...","body":"...","labels":["bug"]}) — local Issue, stable number; optional kind/workspace/node/cwd/review_state("pending")/candidate_fingerprint; reuse request_id on retry.`}, false, createIssue),
		defineMemoOperation(operationSpec{"issue.list", "List Issues / 查询 Issues", "issue list open closed search label assignee review 事项 查询 领取 审核", `exec(capability="issue",operation="list",arguments={"status":"open","label":"bug"}) — status open|closed|all, optional query/assignee/review_state(pending|approved|deferred|rejected)/workspace/node/limit/before_seq; read details with issue.get.`}, true, func(c memoCall, a issueListRequest) (any, error) {
			if a.Limit <= 0 {
				a.Limit = 20
			}
			a.Limit = min(a.Limit, 50)
			return c.store.ListMemosContext(c.ctx, c.principal, a.issueFilter())
		}),
		defineMemoOperation(operationSpec{"issue.get", "Read an Issue / 查看 Issue", "issue get detail timeline comment relation 详情 时间线 关联", `exec(capability="issue",operation="get",arguments={"id":"#9"}) — accepts #N, N, or mm_...; returns detail, relations, and timeline.`}, true, func(c memoCall, a issueGetRequest) (any, error) {
			return c.store.GetIssue(c.ctx, c.principal, a.ID, a.BeforeSeq)
		}),
		defineMemoOperation(operationSpec{"issue.update", "Claim, review, link or update an Issue / 领取、审核、关联或处理 Issue", "issue claim assign review link unlink edit comment ready release close reopen label 领取 审核 关联 一起做 评论 发版 关闭 重开", `exec(capability="issue",operation="claim|link|unlink|comment|ready|close|update",arguments={"id":"#9",...}) — id accepts #N, N, or mm_...; actions claim|unclaim|assign(owner)|review(owner: approved|deferred|rejected)|link(relation_kind: batch|depends_on|duplicate|related, target_id)|unlink(target_id)|edit|comment|ready(fix_commit,evidence)|close(reason,evidence)|reopen|released.`}, false, func(c memoCall, a issueUpdateRequest) (any, error) {
			return c.store.UpdateIssue(c.ctx, c.principal, a.ID, a.IssuePatch, issueIdentity(c))
		}),
		defineMemoOperation(operationSpec{"issue.report", "Report observed friction / 提交 Issue 反馈", "issue report friction feedback andon 自动安灯 反馈", `exec(capability="issue",operation="report",request_id="unique-id",arguments={"body":"实际遇到的问题"}) — report evidence into Issues review; omit secrets and private business data.`}, false, func(c memoCall, a feedbackArguments) (any, error) {
			in := axSubmitContext(c.ctx, c.store, c.principal, c.handle)
			in.RequestID = c.requestID
			in.Kind = a.Kind
			in.Body = a.Body
			in.Intent = a.Intent
			in.Workaround = a.Workaround
			in.Expectation = a.Expectation
			in.Hypothesis = a.Hypothesis
			ctx, cancel := context.WithTimeout(c.ctx, 2*time.Second)
			defer cancel()
			o, reused, e := c.store.RecordAXObservationContext(ctx, c.principal, in)
			return map[string]any{"id": o.ID, "recorded": e == nil, "reused": reused}, e
		}),
	}

}
func issueOperationByKey(key string) (memoOperation, bool) {
	for _, op := range issueOperations {
		if op.help.key == key {
			return op, true
		}
	}
	return memoOperation{}, false
}
func issueDispatch(ctx context.Context, s *engine.Store, p engine.Principal, tool string, raw json.RawMessage) (bool, ToolReply, error) {
	if tool != "exec" {
		return false, ToolReply{}, nil
	}
	var h struct {
		Capability string `json:"capability"`
	}
	if json.Unmarshal(raw, &h) != nil || h.Capability != "issue" {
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
	effectiveOp := strings.ToLower(strings.TrimSpace(v.Operation))
	var injectedAction string
	switch effectiveOp {
	case "claim", "unclaim", "assign", "review", "link", "unlink", "comment", "edit", "ready", "close", "reopen", "released":
		injectedAction = effectiveOp
		effectiveOp = "update"
	}
	op, ok := issueOperationByKey("issue." + effectiveOp)
	if !ok {
		return bad(errors.New("unknown issue operation"))
	}
	if len(v.Arguments) == 0 {
		v.Arguments = json.RawMessage("{}")
	}
	if strings.TrimSpace(string(v.Arguments)) == "null" {
		return bad(errors.New("arguments must be an object"))
	}
	if effectiveOp == "update" {
		var argMap map[string]any
		if err := json.Unmarshal(v.Arguments, &argMap); err == nil && argMap != nil {
			if injectedAction != "" {
				if existing, ok := argMap["action"].(string); ok && strings.TrimSpace(existing) != "" && existing != injectedAction {
					return bad(errors.New("conflicting action argument"))
				}
				argMap["action"] = injectedAction
			}
			if act, _ := argMap["action"].(string); act == "comment" {
				if cur, _ := argMap["comment"].(string); strings.TrimSpace(cur) == "" {
					if bStr, ok := argMap["body"].(string); ok && strings.TrimSpace(bStr) != "" {
						argMap["comment"] = bStr
						delete(argMap, "body")
					}
				}
			}
			if rewritten, err := json.Marshal(argMap); err == nil {
				v.Arguments = rewritten
			}
		}
	}
	if v.RequestID != "" && v.Operation != "create" && v.Operation != "report" {
		return bad(errors.New("request_id supported by create/report only"))
	}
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
	rep := ToolReply{Text: "state=ok op=issue/" + v.Operation + "\n" + string(b), Structured: map[string]any{"result": value}}
	if op.readOnly {
		rep.Effect = engine.EffectNone
	}
	return true, rep, nil
}

// Owner-only desktop/mobile HTTP use the same Issue engine and data as MCP.
func issueHTTP(s *engine.Store, w http.ResponseWriter, r *http.Request, p engine.Principal, source string) {
	if !p.IsOwner() {
		fail(w, engine.ErrDenied)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	ctx := r.Context()
	id := r.PathValue("id")
	obs := r.PathValue("observation")
	if strings.HasSuffix(r.URL.Path, "/issues/assignees") {
		v, e := s.IssueAssignees(ctx, p)
		respond(w, v, e)
		return
	}
	if strings.Contains(r.URL.Path, "/issues/observations") {
		switch r.Method {
		case http.MethodGet:
			if obs != "" {
				v, e := s.GetIssueObservation(ctx, p, obs)
				respond(w, v, e)
				return
			}
			f, e := axQueryFilter(r)
			if e != nil {
				fail(w, e)
				return
			}
			f.Unlinked = true
			f.Brief = true
			f.IssueState = r.URL.Query().Get("state")
			f.IssueQuery = r.URL.Query().Get("query")
			v, e := s.ListAXObservations(p, f)
			respond(w, v, e)
		case http.MethodPatch:
			var a struct {
				Status  string `json:"status"`
				IssueID string `json:"issue_id,omitempty"`
			}
			if e := decode(w, r, &a); e != nil {
				fail(w, e)
				return
			}
			if a.IssueID != "" {
				v, e := s.LinkAXObservationIssue(ctx, p, obs, a.IssueID)
				respond(w, v, e)
				return
			}
			if a.Status != "dismissed" && a.Status != "captured" {
				fail(w, errors.New("use Issue lifecycle for accepted observations"))
				return
			}
			v, e := s.UpdateAXObservationTriage(p, obs, engine.AXTriagePatch{Status: &a.Status})
			respond(w, v, e)
		case http.MethodPost:
			var a memoAddRequest
			if e := decode(w, r, &a); e != nil {
				fail(w, e)
				return
			}
			o, m, reused, e := s.PromoteAXObservation(ctx, p, obs, a.input())
			respond(w, map[string]any{"observation": o, "issue": m, "reused": reused}, e)
		}
		return
	}
	switch r.Method {
	case http.MethodGet:
		if id != "" {
			before := int64(0)
			if raw := r.URL.Query().Get("before_seq"); raw != "" {
				var e error
				before, e = strconv.ParseInt(raw, 10, 64)
				if e != nil || before < 1 {
					fail(w, errors.New("invalid before_seq"))
					return
				}
			}
			v, e := s.GetIssue(ctx, p, id, before)
			respond(w, v, e)
			return
		}
		q := r.URL.Query()
		limit := 50
		before := int64(0)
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
		a := issueListRequest{
			memoListRequest: memoListRequest{Status: q.Get("status"), Kind: q.Get("kind"), Node: q.Get("node"), Workspace: q.Get("workspace"), Query: q.Get("query"), Limit: limit, BeforeSeq: before},
			Label:           q.Get("label"),
			Assignee:        q.Get("assignee"),
			ReviewState:     q.Get("review_state"),
		}
		v, e := s.ListMemosContext(ctx, p, a.issueFilter())
		if e != nil {
			fail(w, e)
			return
		}
		result := map[string]any{"items": v.Items, "counts": v.Counts, "has_more": v.HasMore, "next_before_seq": v.NextBeforeSeq}
		if q.Get("review") == "1" && before == 0 && (a.ReviewState == "" || a.ReviewState == "all" || a.ReviewState == "pending") {
			state := q.Get("status")
			if state == "" {
				state = "open"
			}
			// Review candidates have no assignee yet; never pretend they satisfy an
			// assignee filter. A source label is used instead of a second navigation.
			if a.Assignee == "" && (a.Label == "" || a.Label == "feedback" || a.Label == "待审") {
				obs, e := s.ListAXObservations(p, engine.AXQueryFilter{Unlinked: true, Brief: true, IssueState: state, IssueQuery: a.Query, Limit: 20})
				if e != nil {
					fail(w, e)
					return
				}
				result["review"] = obs
			}
		}
		respond(w, result, nil)
	case http.MethodPost:
		var a issueCreateRequest
		if e := decode(w, r, &a); e != nil {
			fail(w, e)
			return
		}
		a.Kind, a.Labels = normalizeIssueCreateKind(a.Kind, a.Labels)
		in := a.input()
		in.AuthorSource = source
		in.Labels = a.Labels
		in.ReviewState = a.ReviewState
		in.CandidateFingerprint = a.CandidateFingerprint
		m, reused, e := s.AddMemoContext(ctx, p, in)
		respond(w, map[string]any{"issue": m, "reused": reused}, e)
	case http.MethodPatch:
		var a engine.IssuePatch
		if e := decode(w, r, &a); e != nil {
			fail(w, e)
			return
		}
		m, e := s.UpdateIssue(ctx, p, id, a, engine.CollabReadOnlyIdentityInput{})
		respond(w, m, e)
	}
}
func issueRoutePatterns(prefix string) []string {
	return []string{"GET " + prefix + "/issues", "POST " + prefix + "/issues", "GET " + prefix + "/issues/{id}", "PATCH " + prefix + "/issues/{id}", "GET " + prefix + "/issues/assignees", "GET " + prefix + "/issues/observations", "GET " + prefix + "/issues/observations/{observation}", "POST " + prefix + "/issues/observations/{observation}", "PATCH " + prefix + "/issues/observations/{observation}"}
}
func (s Server) registerIssueRoutes(mux *http.ServeMux) {
	h := s.auth(func(w http.ResponseWriter, r *http.Request, p engine.Principal) { issueHTTP(s.Store, w, r, p, "owner") })
	for _, pattern := range issueRoutePatterns("/api/v1") {
		mux.HandleFunc(pattern, h)
	}
}
