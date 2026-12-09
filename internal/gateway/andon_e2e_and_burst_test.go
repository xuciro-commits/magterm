package gateway

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"magterm/internal/engine"
)

// TestAutoAndonGatewayHTTPReviewLifecycle verifies the HTTP review
// lifecycle (not evidence of a production fix or a before/after cost reduction):
// real MCP gateway friction calls -> AutoAndon bounded aggregation & flush ->
// Owner GET /api/v1/ax/observations -> POST /api/v1/ax/observations/{id}/memo ->
// PATCH /api/v1/ax/observations/{id} (status=verified).
func TestAutoAndonGatewayHTTPReviewLifecycle(t *testing.T) {
	s, _ := openCollabTestEnv(t)
	tok, err := s.NewClientWithGrants(engine.Admin, "andonagent", "main", engine.DefaultClientGrants())
	if err != nil {
		t.Fatal(err)
	}
	p, err := s.Auth(tok, "")
	if err != nil {
		t.Fatal(err)
	}
	d := Local(s, p)
	ctxA := v2Context("andon-e2e-a")
	ctxB := v2Context("andon-e2e-b")

	// Establish confirmed worker scopes for two sessions of the same client.
	reliabilityCall(t, d, ctxA, "exec", map[string]any{"capability": "collab", "operation": "checkin", "arguments": map[string]any{"role": "e2e-a"}})
	reliabilityCall(t, d, ctxB, "exec", map[string]any{"capability": "collab", "operation": "checkin", "arguments": map[string]any{"role": "e2e-b"}})

	// Trigger real discovery/inspect contract errors via real MCP gateway dispatch:
	// 2 errors in session A (signal #1) + 2 errors in session B (signal #2 -> reaches SurfaceThreshold=2).
	for _, c := range []context.Context{ctxA, ctxB} {
		for i := 0; i < 2; i++ {
			_, _ = d(c, "nodes", json.RawMessage(`{"action":"inspect","id":"nonexistent_e2e_item"}`))
		}
	}
	if n := s.Andon.FlushNow(context.Background()); n < 1 {
		t.Fatalf("expected AutoAndon to surface and flush >=1 observation, got %d (stats=%+v)", n, s.Andon.Stats())
	}

	adminTok, err := s.AdminToken()
	if err != nil {
		t.Fatal(err)
	}
	h := Server{Store: s, AdminToken: adminTok}.Handler()
	reqHTTP := func(method, path, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, "http://127.0.0.1:18780"+path, strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+adminTok)
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		return w
	}

	// 1. Owner lists pending AX observations via HTTP (same endpoint used by Owner Inbox 安灯 Tab).
	w := reqHTTP(http.MethodGet, "/api/v1/ax/observations?status=captured", "")
	if w.Code != http.StatusOK {
		t.Fatalf("GET /api/v1/ax/observations failed: %d %s", w.Code, w.Body.String())
	}
	var obsList engine.AXObservationList
	if err := json.Unmarshal(w.Body.Bytes(), &obsList); err != nil {
		t.Fatal(err)
	}
	var target *engine.AXObservation
	for i := range obsList.Items {
		if obsList.Items[i].GatewayContext.IdentityKind == "auto_andon" {
			target = &obsList.Items[i]
			break
		}
	}
	if target == nil {
		t.Fatalf("expected surfaced auto_andon observation in owner inbox, got %+v", obsList.Items)
	}
	if len(target.SanitizedTraces.Calls) == 0 {
		t.Fatalf("expected sanitized trace metadata attached to %s", target.ID)
	}

	// 2. Owner promotes surfaced observation to Memo (single requirement source of truth).
	promoBody := `{"title":"修复 nodes/inspect 缺失项发现引导","body":"来自自动安灯闭环复验","workspace":"main","node":"local"}`
	w2 := reqHTTP(http.MethodPost, "/api/v1/ax/observations/"+target.ID+"/memo", promoBody)
	if w2.Code != http.StatusOK {
		t.Fatalf("POST promote failed: %d %s", w2.Code, w2.Body.String())
	}
	var promo struct {
		Observation engine.AXObservation `json:"observation"`
		Memo        engine.Memo          `json:"memo"`
		Reused      bool                 `json:"reused"`
	}
	if err := json.Unmarshal(w2.Body.Bytes(), &promo); err != nil {
		t.Fatal(err)
	}
	if promo.Reused || promo.Memo.ID == "" || promo.Observation.OwnerTriage.Status != "accepted" || promo.Observation.OwnerTriage.ResolutionRef != promo.Memo.ID {
		t.Fatalf("unexpected promote result: %+v", promo)
	}

	// 3. A status and free text are insufficient; exercise actual gateway evidence.
	path := "/api/v1/ax/observations/" + target.ID
	issuePath := "/api/v1/issues/" + promo.Memo.ID
	if r := reqHTTP(http.MethodPatch, path, `{"status":"verified","notes":"仅有结论"}`); r.Code == http.StatusOK {
		t.Fatal("accepted verification without evidence")
	}
	sha := strings.Repeat("a", 40)
	tag := "v" + engine.Version
	for _, patch := range []string{
		`{"action":"assign","assignee":"owner"}`,
		fmt.Sprintf(`{"action":"ready","fix_commit":%q,"evidence":"test fixture"}`, sha),
		fmt.Sprintf(`{"action":"released","fix_commit":%q,"release_commit":%q,"release_tag":%q}`, sha, sha, tag),
	} {
		if r := reqHTTP(http.MethodPatch, issuePath, patch); r.Code != http.StatusOK {
			t.Fatalf("issue setup failed: %d %s", r.Code, r.Body.String())
		}
	}
	reliabilityCall(t, d, ctxA, "nodes", map[string]any{"action": "inspect", "id": "memo.add"})
	proof := reliabilityCall(t, d, ctxA, "exec", map[string]any{
		"capability": "issue", "operation": "report", "arguments": map[string]any{"body": "检查现场目录回执"},
	})
	proofID := proof.Structured["result"].(map[string]any)["id"].(string)
	seq, err := engine.ParseAXObservationID(proofID)
	if err != nil {
		t.Fatal(err)
	}
	patch := fmt.Sprintf(`{"status":"verified","notes":%q}`, proofID+" 同场景复验通过")
	if _, err := s.DB.Exec("UPDATE ax_observations SET product_version='0.0.1' WHERE seq=?", seq); err != nil {
		t.Fatal(err)
	}
	if r := reqHTTP(http.MethodPatch, path, patch); r.Code == http.StatusOK || !strings.Contains(r.Body.String(), "版本不一致") {
		t.Fatalf("wrong release accepted: %d %s", r.Code, r.Body.String())
	}
	if _, err := s.DB.Exec("UPDATE ax_observations SET product_version=? WHERE seq=?", engine.Version, seq); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		r := reqHTTP(http.MethodPatch, path, patch)
		var verified engine.AXObservation
		if r.Code != http.StatusOK || json.Unmarshal(r.Body.Bytes(), &verified) != nil ||
			verified.OwnerTriage.Status != "verified" || verified.OwnerTriage.ResolutionRef != promo.Memo.ID ||
			verified.OwnerTriage.VerifiedRelease != tag {
			evidence, _ := s.GetIssueObservation(context.Background(), engine.Admin, proofID)
			t.Fatalf("valid retest failed: %d %s original=%+v evidence=%+v", r.Code, r.Body.String(), promo.Observation, evidence)
		}
	}
}

// TestCollabHistoryBurstOver60CrossPagePaginationZeroLoss verifies that a burst of
// 85 (>60 default board page) persisted history messages (not model ACKs) paginates across /collab/board
// and /collab/messages with zero dropped messages and zero duplicates.
func TestCollabHistoryBurstOver60CrossPagePaginationZeroLoss(t *testing.T) {
	s, _ := openCollabTestEnv(t)
	const totalMsgs = 85
	expected := make(map[string]bool, totalMsgs)
	for i := 0; i < totalMsgs; i++ {
		m, _, err := s.SendCollabMessage(engine.Admin, "owner", engine.CollabSendSpec{
			To:   "*",
			Kind: "note",
			Body: fmt.Sprintf("burst-msg-%03d", i),
		})
		if err != nil {
			t.Fatalf("send %d failed: %v", i, err)
		}
		expected[m.ID] = true
	}

	adminTok, err := s.AdminToken()
	if err != nil {
		t.Fatal(err)
	}
	h := Server{Store: s, AdminToken: adminTok}.Handler()
	getJSON := func(path string, dst any) {
		t.Helper()
		req := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:18780"+path, nil)
		req.Header.Set("Authorization", "Bearer "+adminTok)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		if w.Code != http.StatusOK {
			t.Fatalf("GET %s failed: %d %s", path, w.Code, w.Body.String())
		}
		if err := json.Unmarshal(w.Body.Bytes(), dst); err != nil {
			t.Fatalf("decode %s failed: %v", path, err)
		}
	}

	var board struct {
		Messages []engine.CollabMessage `json:"messages"`
	}
	getJSON("/api/v1/collab/board?include_idle=1&limit=60", &board)
	if len(board.Messages) != 60 {
		t.Fatalf("expected 60 messages on initial board page, got %d", len(board.Messages))
	}

	seen := make(map[string]bool, totalMsgs)
	for _, m := range board.Messages {
		if seen[m.ID] {
			t.Fatalf("duplicate message on board page: %s", m.ID)
		}
		seen[m.ID] = true
	}

	oldest := board.Messages[len(board.Messages)-1]
	pages := 1
	for {
		var page struct {
			Messages []engine.CollabMessage `json:"messages"`
			HasMore  bool                   `json:"has_more"`
		}
		q := fmt.Sprintf("/api/v1/collab/messages?limit=30&before_ts=%d&before_id=%s", oldest.CreatedAt, oldest.ID)
		getJSON(q, &page)
		pages++
		for _, m := range page.Messages {
			if seen[m.ID] {
				t.Fatalf("duplicate message across cursor page %d: %s", pages, m.ID)
			}
			seen[m.ID] = true
		}
		if !page.HasMore || len(page.Messages) == 0 {
			break
		}
		oldest = page.Messages[len(page.Messages)-1]
		if pages > 10 {
			t.Fatal("pagination loop did not terminate")
		}
	}

	if len(seen) != totalMsgs {
		t.Fatalf("expected %d unique burst messages across pages, got %d", totalMsgs, len(seen))
	}
	for id := range expected {
		if !seen[id] {
			t.Fatalf("missing burst message %s across cursor pagination", id)
		}
	}
}
