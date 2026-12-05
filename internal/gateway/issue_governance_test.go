package gateway

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"magterm/internal/capmine"
	"magterm/internal/engine"
)

// A11 + A12: Verify Issue review gate, candidate fingerprint suppression, and symmetric bidirectional relations.
func TestIssueReviewGateSuppressionAndRelations(t *testing.T) {
	s, _ := openCollabTestEnv(t)
	p1 := reliabilityClient(t, s, "gov-agent-1")
	ctx1 := v2Context("gov-agent-1")
	d1 := Local(s, p1)
	reliabilityCall(t, d1, ctx1, "exec", map[string]any{"capability": "collab", "operation": "checkin", "arguments": map[string]any{"role": "gov tester"}})

	invoke := func(d Dispatch, c context.Context, op string, args map[string]any) (ToolReply, error) {
		b, _ := json.Marshal(map[string]any{"capability": "issue", "operation": op, "arguments": args})
		return d(c, "exec", b)
	}

	// 1. Agent cannot pre-approve its own Issue at creation time!
	if _, err := invoke(d1, ctx1, "create", map[string]any{"title": "forged approved", "review_state": "approved"}); err == nil {
		t.Fatal("agent should not be able to create pre-approved issue")
	}

	// 1b. Non-owner submitting candidate_fingerprint with omitted review_state is forced to "pending" (cannot bypass review gate)!
	autoPendFP := "cmfp_autopend_0001"
	repAuto, err := invoke(d1, ctx1, "create", map[string]any{
		"title":                 "[候选] 省略 review_state 的候选",
		"kind":                  "idea",
		"candidate_fingerprint": autoPendFP,
	})
	if err != nil || repAuto.IsError {
		t.Fatalf("create candidate with omitted review_state failed: %v %s", err, repAuto.Text)
	}
	issueAuto := repAuto.Structured["result"].(map[string]any)["issue"].(engine.Memo)
	if issueAuto.Issue.ReviewState != "pending" {
		t.Fatalf("expected non-owner candidate with empty review_state to be forced to pending, got %q", issueAuto.Issue.ReviewState)
	}
	if _, err := invoke(d1, ctx1, "claim", map[string]any{"id": issueAuto.ID}); err == nil {
		t.Fatal("agent must not claim auto-pending candidate issue")
	}

	// 2. Create pending candidate Issue #A with candidate_fingerprint; duplicate submission must deduplicate!
	candFP := "cmfp_1a51adb56604b3f2"
	repA, err := invoke(d1, ctx1, "create", map[string]any{
		"title":                 "[候选] 跨节点可靠文件传输",
		"body":                  "待主人审核",
		"kind":                  "idea",
		"review_state":          "pending",
		"candidate_fingerprint": candFP,
	})
	if err != nil || repA.IsError {
		t.Fatalf("create pending issue failed: %v %s", err, repA.Text)
	}
	issueA := repA.Structured["result"].(map[string]any)["issue"].(engine.Memo)
	if issueA.Issue.ReviewState != "pending" || issueA.Issue.CandidateFingerprint != candFP {
		t.Fatalf("unexpected issueA meta: %+v", issueA.Issue)
	}

	dupA, err := invoke(d1, ctx1, "create", map[string]any{
		"title":                 "[候选] 跨节点可靠文件传输（重复）",
		"review_state":          "pending",
		"candidate_fingerprint": candFP,
	})
	if err != nil || !strings.Contains(dupA.Text, `"reused":true`) || !strings.Contains(dupA.Text, issueA.ID) {
		t.Fatalf("expected fingerprint deduplication, got %v %s", err, dupA.Text)
	}

	// 3. Agent CANNOT claim a pending Issue nor self-review it!
	if _, err := invoke(d1, ctx1, "claim", map[string]any{"id": fmt.Sprintf("#%d", issueA.Seq)}); err == nil {
		t.Fatal("agent must not claim pending unreviewed issue")
	}
	if _, err := invoke(d1, ctx1, "review", map[string]any{"id": issueA.ID, "review_state": "approved"}); err == nil {
		t.Fatal("agent must not review/approve issue")
	}

	// 4. Owner HTTP API approves Issue #A -> now agent CAN claim it!
	tok, err := s.AdminToken()
	if err != nil {
		t.Fatal(err)
	}
	h := Server{Store: s, AdminToken: tok}.Handler()
	ownerReq := func(method, path, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, "http://127.0.0.1:18780/api/v1"+path, strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+tok)
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		return w
	}

	if w := ownerReq("GET", "/issues?review_state=pending", ""); w.Code != 200 || !strings.Contains(w.Body.String(), issueA.ID) {
		t.Fatalf("pending filter failed: %d %s", w.Code, w.Body.String())
	}
	if w := ownerReq("PATCH", "/issues/"+issueA.ID, `{"action":"review","review_state":"approved","evidence":"准入第一批沉淀"}`); w.Code != 200 {
		t.Fatalf("owner approve failed: %d %s", w.Code, w.Body.String())
	}
	if _, err := invoke(d1, ctx1, "claim", map[string]any{"id": issueA.ID}); err != nil {
		t.Fatalf("agent should be able to claim approved issue: %v", err)
	}

	// 5. Create Issue #B and link #A <-> #B with relation_kind="batch" ("一起做")!
	repB, err := invoke(d1, ctx1, "create", map[string]any{"title": "配套目录发现提示优化", "kind": "enhancement"})
	if err != nil {
		t.Fatal(err)
	}
	issueB := repB.Structured["result"].(map[string]any)["issue"].(engine.Memo)

	linkRep, err := invoke(d1, ctx1, "link", map[string]any{
		"id":            fmt.Sprintf("#%d", issueA.Seq),
		"relation_kind": "batch",
		"target_id":     fmt.Sprintf("#%d", issueB.Seq),
	})
	if err != nil || linkRep.IsError {
		t.Fatalf("link batch failed: %v %s", err, linkRep.Text)
	}

	detA, err := s.GetIssue(context.Background(), engine.Admin, issueA.ID, 0)
	if err != nil || len(detA.Issue.Issue.Relations) != 1 || detA.Issue.Issue.Relations[0].Kind != "batch" || detA.Issue.Issue.Relations[0].Seq != issueB.Seq || detA.Issue.Issue.Relations[0].Title != issueB.Title {
		t.Fatalf("detA symmetric relation missing: %+v %v", detA.Issue.Issue.Relations, err)
	}
	detB, err := s.GetIssue(context.Background(), engine.Admin, issueB.ID, 0)
	if err != nil || len(detB.Issue.Issue.Relations) != 1 || detB.Issue.Issue.Relations[0].Kind != "batch" || detB.Issue.Issue.Relations[0].Seq != issueA.Seq {
		t.Fatalf("detB symmetric relation missing: %+v %v", detB.Issue.Issue.Relations, err)
	}

	// Verify cross-workspace relation isolation: outsider workspace Issue #C cannot be linked by p1!
	if _, err := s.AddWorkspace(engine.Admin, engine.Workspace{Name: "secretws", Root: t.TempDir()}); err != nil {
		t.Fatal(err)
	}
	issueC, _, err := s.AddMemo(engine.Admin, engine.MemoAddInput{Title: "secret workspace issue", Workspace: "secretws"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := invoke(d1, ctx1, "link", map[string]any{"id": issueA.ID, "relation_kind": "batch", "target_id": issueC.ID}); err == nil {
		t.Fatal("cross-workspace unauthorized link must be denied")
	}

	// Unlink #A <-> #B removes both directions atomically!
	if _, err := invoke(d1, ctx1, "unlink", map[string]any{"id": issueA.ID, "target_id": fmt.Sprintf("#%d", issueB.Seq)}); err != nil {
		t.Fatalf("unlink failed: %v", err)
	}
	detA2, _ := s.GetIssue(context.Background(), engine.Admin, issueA.ID, 0)
	detB2, _ := s.GetIssue(context.Background(), engine.Admin, issueB.ID, 0)
	if len(detA2.Issue.Issue.Relations) != 0 || len(detB2.Issue.Issue.Relations) != 0 {
		t.Fatalf("expected clean symmetric unlink, got %+v / %+v", detA2.Issue.Issue.Relations, detB2.Issue.Issue.Relations)
	}

	// 6. Owner rejects a candidate Issue -> verify capmine.Mine automatically suppresses that fingerprint!
	rejFP := "cmfp_73a58271cee5a660"
	repRej, err := invoke(d1, ctx1, "create", map[string]any{
		"title":                 "[候选] 被拒绝候选测试",
		"review_state":          "pending",
		"candidate_fingerprint": rejFP,
	})
	if err != nil {
		t.Fatal(err)
	}
	issueRej := repRej.Structured["result"].(map[string]any)["issue"].(engine.Memo)
	if w := ownerReq("PATCH", "/issues/"+issueRej.ID, `{"action":"review","review_state":"rejected","evidence":"已有更优替代，不重复开发"}`); w.Code != 200 {
		t.Fatalf("owner reject failed: %d %s", w.Code, w.Body.String())
	}
	rejDetail, err := s.GetIssue(context.Background(), engine.Admin, issueRej.ID, 0)
	if err != nil || rejDetail.Issue.Status != "done" || rejDetail.Issue.Issue.CloseReason != "not_planned" || rejDetail.Issue.Issue.ReviewState != "rejected" {
		t.Fatalf("rejected issue state mismatch: %+v", rejDetail.Issue)
	}

	// Seed matching repo_ci job in Store DB and confirm capmine.Mine suppresses cmfp_73a58271cee5a660!
	if _, err := s.DB.Exec(`INSERT INTO jobs(id,workspace,actor,node,spec,state,exit_code,created,updated) VALUES
		('00000000000000000000000000000001','main','gov-agent-1','local','{"command":"git status -sb && git log -n 3"}','succeeded',0,1000,1200)`); err != nil {
		t.Fatal(err)
	}
	mineRep, err := capmine.Mine(context.Background(), capmine.ScanOptions{
		DBPath: filepath.Join(s.Dir, "magterm.db"),
	})
	if err != nil {
		t.Fatal(err)
	}
	if mineRep.SuppressedCount != 1 {
		t.Fatalf("expected 1 suppressed candidate from rejected issue, got %d (%v)", mineRep.SuppressedCount, mineRep.SuppressedFingerprints)
	}
}
