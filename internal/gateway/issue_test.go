package gateway

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"magterm/internal/engine"
)

func TestNativeIssueUnifiedLifecycleAndScope(t *testing.T) {
	s, _ := openCollabTestEnv(t)
	p1, p2 := reliabilityClient(t, s, "issue-one"), reliabilityClient(t, s, "issue-two")
	ctx1, ctx2 := v2Context("issue-one"), v2Context("issue-two")
	d1, d2 := Local(s, p1), Local(s, p2)
	for _, pair := range []struct {
		d Dispatch
		c context.Context
	}{{d1, ctx1}, {d2, ctx2}} {
		reliabilityCall(t, pair.d, pair.c, "exec", map[string]any{"capability": "collab", "operation": "checkin", "arguments": map[string]any{"role": "issue fixture"}})
	}
	invoke := func(d Dispatch, c context.Context, op string, args map[string]any) (ToolReply, error) {
		b, _ := json.Marshal(map[string]any{"capability": "issue", "operation": op, "arguments": args})
		return d(c, "exec", b)
	}
	must := func(d Dispatch, c context.Context, op string, args map[string]any) ToolReply {
		t.Helper()
		r, e := invoke(d, c, op, args)
		if e != nil || r.IsError {
			t.Fatalf("%s %v %s", op, e, r.Text)
		}
		return r
	}
	old, _, e := s.AddMemo(engine.Admin, engine.MemoAddInput{Title: "legacy memo", Workspace: "main", Body: "legacy detail"})
	if e != nil {
		t.Fatal(e)
	}
	res := must(d1, ctx1, "create", map[string]any{"title": "release gated native issue", "body": "private issue scope", "labels": []string{"Bridge", "bug", "bridge"}, "kind": "bug", "request_id": "issue-create-1"})
	m := res.Structured["result"].(map[string]any)["issue"].(engine.Memo)
	if m.Seq <= old.Seq || len(m.Issue.Labels) != 2 {
		t.Fatal(m)
	}
	retry := must(d1, ctx1, "create", map[string]any{"title": "release gated native issue", "body": "private issue scope", "labels": []string{"bridge", "bug"}, "kind": "bug", "request_id": "issue-create-1"})
	if !strings.Contains(retry.Text, m.ID) || !strings.Contains(retry.Text, `"reused":true`) {
		t.Fatal(retry.Text)
	}
	list := must(d2, ctx2, "list", map[string]any{"status": "open", "label": "bridge"})
	if !strings.Contains(list.Text, m.ID) || strings.Contains(list.Text, old.ID) || strings.Contains(list.Text, "private issue scope") {
		t.Fatal(list.Text)
	}
	if !strings.Contains(must(d2, ctx2, "list", map[string]any{}).Text, old.ID) {
		t.Fatal("old Memo not in Issues")
	}
	got := must(d2, ctx2, "get", map[string]any{"id": fmt.Sprintf("#%d", m.Seq)})
	if !strings.Contains(got.Text, m.ID) || !strings.Contains(got.Text, "private issue scope") {
		t.Fatal(got.Text)
	}
	// Both sessions compete on the same authoritative row. Only one owns it.
	var wg sync.WaitGroup
	var errs [2]error
	for i, pair := range []struct {
		d Dispatch
		c context.Context
	}{{d1, ctx1}, {d2, ctx2}} {
		wg.Add(1)
		go func(i int, d Dispatch, c context.Context) {
			defer wg.Done()
			_, errs[i] = invoke(d, c, "update", map[string]any{"id": m.ID, "action": "claim"})
		}(i, pair.d, pair.c)
	}
	wg.Wait()
	if (errs[0] == nil) == (errs[1] == nil) {
		t.Fatal("expected exactly one claimant", errs)
	}
	win, winCtx, lose, loseCtx := d1, ctx1, d2, ctx2
	if errs[0] != nil {
		win, winCtx, lose, loseCtx = d2, ctx2, d1, ctx1
	}
	current, e := s.GetMemo(engine.Admin, m.ID)
	if e != nil || current.Issue.Assignee == "" {
		t.Fatal(current, e)
	}
	if _, e = invoke(lose, loseCtx, "update", map[string]any{"id": m.ID, "action": "ready", "fix_commit": strings.Repeat("a", 40), "evidence": "forged"}); e == nil {
		t.Fatal("loser modified issue")
	}
	must(lose, loseCtx, "update", map[string]any{"id": m.ID, "action": "comment", "comment": "cross-agent review"})
	fix := strings.Repeat("a", 40)
	release := strings.Repeat("b", 40)
	must(win, winCtx, "update", map[string]any{"id": m.ID, "action": "ready", "fix_commit": fix, "evidence": "tests passed"})
	if _, e = invoke(win, winCtx, "update", map[string]any{"id": m.ID, "action": "close", "evidence": "done"}); e == nil {
		t.Fatal("premature close")
	}
	if _, e = invoke(win, winCtx, "update", map[string]any{"id": m.ID, "action": "released", "fix_commit": fix, "release_tag": "v1.2.22", "release_commit": release}); e == nil {
		t.Fatal("agent forged release")
	}
	status := "done"
	if _, e = s.UpdateMemo(engine.Admin, m.ID, engine.MemoUpdateInput{Status: &status}); e == nil {
		t.Fatal("legacy bypass")
	}
	// Different workspace cannot read an issue, even by numeric ID.
	if _, e = s.AddWorkspace(engine.Admin, engine.Workspace{Name: "other", Root: t.TempDir()}); e != nil {
		t.Fatal(e)
	}
	if _, e = s.NewClientWithGrants(engine.Admin, "issue-outsider", "other", engine.DefaultClientGrants()); e != nil {
		t.Fatal(e)
	}
	outsider := engine.Principal{Name: "issue-outsider", Workspace: "other", Grants: engine.DefaultClientGrants()}
	if _, e = invoke(Local(s, outsider), v2Context("outside"), "get", map[string]any{"id": m.ID}); e == nil {
		t.Fatal("cross workspace leak")
	}
	if _, e = s.UpdateIssue(context.Background(), engine.Admin, m.ID, engine.IssuePatch{Action: "released", FixCommit: strings.Repeat("c", 40), ReleaseTag: "v1.2.22", ReleaseCommit: release}, engine.CollabReadOnlyIdentityInput{}); e == nil {
		t.Fatal("wrong fix accepted")
	}
	patch := engine.IssuePatch{Action: "released", FixCommit: fix, ReleaseTag: "v1.2.22", ReleaseCommit: release}
	for i := 0; i < 2; i++ {
		x, e := s.UpdateIssue(context.Background(), engine.Admin, m.ID, patch, engine.CollabReadOnlyIdentityInput{})
		if e != nil || x.Status != "done" {
			t.Fatal(x, e)
		}
	}
	detail, e := s.GetIssue(context.Background(), engine.Admin, m.ID, 0)
	if e != nil || len(detail.Events) != 4 || detail.Events[0].Action != "released" || detail.Issue.Issue.ReleaseTag != "v1.2.22" {
		t.Fatal(detail, e)
	}
	if !strings.Contains(must(d1, ctx1, "list", map[string]any{"status": "closed"}).Text, m.ID) {
		t.Fatal("closed issue not listed")
	}
	must(win, winCtx, "update", map[string]any{"id": m.ID, "action": "reopen"})
	detail, e = s.GetIssue(context.Background(), engine.Admin, m.ID, 0)
	if e != nil || detail.Issue.Status != "triaged" || detail.Issue.Issue.FixCommit != "" || len(detail.Events) != 5 {
		t.Fatal(detail, e)
	}
}

func TestNativeIssueEvidenceOwnerBoundary(t *testing.T) {
	s, _ := openCollabTestEnv(t)
	p := reliabilityClient(t, s, "issue-report")
	d, ctx := Local(s, p), v2Context("issue-report")
	reliabilityCall(t, d, ctx, "exec", map[string]any{"capability": "collab", "operation": "checkin", "arguments": map[string]any{"role": "issue reporter"}})
	report := reliabilityCall(t, d, ctx, "exec", map[string]any{"capability": "issue", "operation": "report", "request_id": "issue-report-1", "arguments": map[string]any{"body": "private raw AX evidence", "kind": "failure"}})
	var list engine.AXObservationList
	list, e := s.ListAXObservations(engine.Admin, engine.AXQueryFilter{})
	if e != nil || len(list.Items) != 1 || !strings.Contains(report.Text, list.Items[0].ID) {
		t.Fatal(report.Text, list, e)
	}
	o := list.Items[0]
	tok, e := s.AdminToken()
	if e != nil {
		t.Fatal(e)
	}
	h := Server{Store: s, AdminToken: tok}.Handler()
	call := func(method, path, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, "http://127.0.0.1:18780/api/v1"+path, strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+tok)
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		return w
	}
	if w := call("GET", "/issues?review=1&status=open", ""); w.Code != 200 || !strings.Contains(w.Body.String(), o.ID) {
		t.Fatal(w.Code, w.Body.String())
	}
	w := call("POST", "/issues/observations/"+o.ID, `{"title":"reviewed issue","body":"reviewed description","workspace":"main"}`)
	if w.Code != 200 {
		t.Fatal(w.Code, w.Body.String())
	}
	var promoted struct {
		Issue engine.Memo `json:"issue"`
	}
	if e = json.Unmarshal(w.Body.Bytes(), &promoted); e != nil || promoted.Issue.ID == "" {
		t.Fatal(w.Body.String(), e)
	}
	m := promoted.Issue
	if w := call("GET", "/issues/"+m.ID, ""); w.Code != 200 || !strings.Contains(w.Body.String(), "private raw AX evidence") {
		t.Fatal(w.Code, w.Body.String())
	}
	get := reliabilityCall(t, d, ctx, "exec", map[string]any{"capability": "issue", "operation": "get", "arguments": map[string]any{"id": m.ID}})
	if strings.Contains(get.Text, "private raw AX evidence") || !strings.Contains(get.Text, "reviewed description") {
		t.Fatal(get.Text)
	}
	if w := call("GET", "/issues?review=1&status=open", ""); w.Code != 200 || strings.Contains(w.Body.String(), "private raw AX evidence") {
		t.Fatal(w.Code, w.Body.String())
	}
	// Repeating the promote route must return the same canonical Issue.
	if w := call("POST", "/issues/observations/"+o.ID, `{"title":"reviewed issue","body":"reviewed description","workspace":"main"}`); w.Code != 200 || !strings.Contains(w.Body.String(), m.ID) || !strings.Contains(w.Body.String(), `"reused":true`) {
		t.Fatal(w.Code, w.Body.String())
	}
}
