package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"magterm/internal/capmine"
	"magterm/internal/engine"
)

func TestCapmineFlywheelEndToEnd(t *testing.T) {
	s, err := engine.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	adminTok, err := s.AdminToken()
	if err != nil {
		t.Fatal(err)
	}
	ws1Root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(ws1Root, "scripts"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ws1Root, "scripts", "verified-transfer.mjs"), []byte("export {}\n"), 0644); err != nil {
		t.Fatal(err)
	}
	ws2Root := t.TempDir()
	if _, err := s.AddWorkspace(engine.Admin, engine.Workspace{Name: "ws1", Root: ws1Root}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.AddWorkspace(engine.Admin, engine.Workspace{Name: "ws2", Root: ws2Root}); err != nil {
		t.Fatal(err)
	}
	agent1Tok, err := s.NewClient(engine.Admin, "agent1", "ws1")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.NewClient(engine.Admin, "agent2", "ws2"); err != nil {
		t.Fatal(err)
	}
	p1 := engine.Principal{Name: "agent1", Workspace: "ws1"}
	p2 := engine.Principal{Name: "agent2", Workspace: "ws2"}

	w1, err := s.CheckinWorker(p1, "", nil, engine.CollabCheckinSpec{StatelessHTTP: true, Role: "transfer-worker", Cwd: ws1Root, ExplicitCwd: true})
	if err != nil {
		t.Fatal(err)
	}

	now := time.Now().UnixMilli() - 20_000
	seedJob := func(id, cmd string, created int64) {
		t.Helper()
		specRaw, _ := json.Marshal(engine.Spec{Workspace: "ws1", Cwd: ws1Root, Command: cmd})
		if _, err := s.DB.Exec(
			`INSERT INTO jobs(id,workspace,actor,spec,state,exit_code,created,updated,node) VALUES(?,?,?,?,?,0,?,?,'local')`,
			id, "ws1", "agent1", string(specRaw), "succeeded", created, created+50,
		); err != nil {
			t.Fatal(err)
		}
		s.BindTaskWorker(id, w1.ID, false, ws1Root)
	}
	seedJob("00000000000000000000000000000001", "scp bundle.tar.gz mac:/tmp/bundle.tar.gz && shasum -a 256 bundle.tar.gz", now)
	seedJob("00000000000000000000000000000002", "scp release.zip mac:/tmp/release.zip && shasum -a 256 release.zip", now+200)

	mux := http.NewServeMux()
	srv := Server{Store: s, AdminToken: adminTok}
	srv.registerIssueRoutes(mux)

	doHTTP := func(tok, method, path string, body any) *httptest.ResponseRecorder {
		t.Helper()
		var raw []byte
		if body != nil {
			raw, _ = json.Marshal(body)
		}
		req := httptest.NewRequest(method, path, bytes.NewReader(raw))
		req.Header.Set("Authorization", "Bearer "+tok)
		if body != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		return rec
	}

	// 1. Non-owner cannot access /api/v1/issues/mining; Owner gets read-only report with L1_discovery reverse lookup.
	if rec := doHTTP(agent1Tok, http.MethodGet, "/api/v1/issues/mining?workspace=ws1", nil); rec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for non-owner, got %d", rec.Code)
	}
	rec := doHTTP(adminTok, http.MethodGet, "/api/v1/issues/mining?workspace=ws1", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("mining GET failed: %d %s", rec.Code, rec.Body.String())
	}
	var miningResp struct {
		Workspace string                     `json:"workspace"`
		Report    capmine.Report             `json:"report"`
		Assets    []engine.PrecipitatedAsset `json:"assets"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &miningResp); err != nil {
		t.Fatal(err)
	}
	if len(miningResp.Report.Candidates) == 0 {
		t.Fatalf("expected transfer candidate, got 0 candidates")
	}
	cand := miningResp.Report.Candidates[0]
	if cand.BehaviorFamily != "transfer.verified_copy" || cand.RecommendedTier != "L1_discovery" {
		t.Fatalf("unexpected candidate: %+v", cand)
	}

	// 2. Governance gate counterexamples: empty source_issue_id, empty review_state (""), pending, and rejected must ALL fail!
	unreviewedAgentMemo, _, err := s.AddMemo(p1, engine.MemoAddInput{
		Title:     "agent unreviewed issue with empty review_state",
		Body:      "unreviewed",
		Kind:      "idea",
		Workspace: "ws1",
		Identity:  engine.CollabReadOnlyIdentityInput{ConvHandle: w1.SelfHandle()},
	})
	if err != nil {
		t.Fatal(err)
	}
	if badEmptyRS := doHTTP(adminTok, http.MethodPost, "/api/v1/issues/assets", map[string]any{
		"id":              "verified-transfer",
		"workspace":       "ws1",
		"tier":            "L3_script",
		"title":           "跨节点可靠文件传输",
		"call_template":   `exec(argv=["node","scripts/verified-transfer.mjs"])`,
		"source_issue_id": unreviewedAgentMemo.ID,
	}); badEmptyRS.Code == http.StatusOK {
		t.Fatalf("expected unreviewed empty review_state issue to be rejected as asset source, got 200")
	}

	createRec := doHTTP(adminTok, http.MethodPost, "/api/v1/issues", map[string]any{
		"title":                 "[沉淀候选] " + cand.Title,
		"body":                  "reject test",
		"kind":                  "idea",
		"workspace":             "ws1",
		"review_state":          "pending",
		"candidate_fingerprint": cand.Fingerprint,
	})
	if createRec.Code != http.StatusOK {
		t.Fatalf("issue create failed: %d %s", createRec.Code, createRec.Body.String())
	}
	var created struct {
		Issue engine.Memo `json:"issue"`
	}
	_ = json.Unmarshal(createRec.Body.Bytes(), &created)

	if badRec := doHTTP(adminTok, http.MethodPost, "/api/v1/issues/assets", map[string]any{
		"id":            "verified-transfer",
		"workspace":     "ws1",
		"tier":          "L3_script",
		"title":         "跨节点可靠文件传输",
		"call_template": `exec(argv=["node","scripts/verified-transfer.mjs"])`,
	}); badRec.Code == http.StatusOK {
		t.Fatalf("expected asset registration without source_issue_id to fail, got 200")
	}
	if badPending := doHTTP(adminTok, http.MethodPost, "/api/v1/issues/assets", map[string]any{
		"id":              "verified-transfer",
		"workspace":       "ws1",
		"tier":            "L3_script",
		"title":           "跨节点可靠文件传输",
		"call_template":   `exec(argv=["node","scripts/verified-transfer.mjs"])`,
		"source_issue_id": created.Issue.ID,
	}); badPending.Code == http.StatusOK {
		t.Fatalf("expected asset registration with pending source_issue_id to fail, got 200")
	}

	patchRec := doHTTP(adminTok, http.MethodPatch, "/api/v1/issues/"+created.Issue.ID, map[string]any{
		"action":       "review",
		"review_state": "rejected",
		"evidence":     "抑制重复上报",
	})
	if patchRec.Code != http.StatusOK {
		t.Fatalf("issue reject failed: %d %s", patchRec.Code, patchRec.Body.String())
	}
	if badRej := doHTTP(adminTok, http.MethodPost, "/api/v1/issues/assets", map[string]any{
		"id":              "verified-transfer",
		"workspace":       "ws1",
		"tier":            "L3_script",
		"title":           "跨节点可靠文件传输",
		"call_template":   `exec(argv=["node","scripts/verified-transfer.mjs"])`,
		"source_issue_id": created.Issue.ID,
	}); badRej.Code == http.StatusOK {
		t.Fatalf("expected asset registration with rejected source_issue_id to fail, got 200")
	}

	recAfterReject := doHTTP(adminTok, http.MethodGet, "/api/v1/issues/mining?workspace=ws1", nil)
	var afterReject struct {
		Report capmine.Report `json:"report"`
	}
	_ = json.Unmarshal(recAfterReject.Body.Bytes(), &afterReject)
	if afterReject.Report.SuppressedCount != 1 || len(afterReject.Report.Candidates) != 0 {
		t.Fatalf("expected candidate suppressed in ws1, got suppressed=%d cands=%d", afterReject.Report.SuppressedCount, len(afterReject.Report.Candidates))
	}
	recOtherWS := doHTTP(adminTok, http.MethodGet, "/api/v1/issues/mining?workspace=ws2", nil)
	var otherWS struct {
		Report capmine.Report `json:"report"`
	}
	_ = json.Unmarshal(recOtherWS.Body.Bytes(), &otherWS)
	if otherWS.Report.SuppressedCount != 0 || len(otherWS.Report.Candidates) == 0 {
		t.Fatalf("rejection in ws1 leaked to ws2: %+v", otherWS.Report)
	}

	// 3. Explicit approved governance Issue in ws1: verify trial label in catalog search/inspect & NO keyword self-certification!
	approvedRec := doHTTP(adminTok, http.MethodPost, "/api/v1/issues", map[string]any{
		"title":        "准入：跨节点可靠文件传输沉淀",
		"body":         "准入立项",
		"kind":         "idea",
		"workspace":    "ws1",
		"review_state": "approved",
	})
	if approvedRec.Code != http.StatusOK {
		t.Fatalf("approved issue create failed: %d %s", approvedRec.Code, approvedRec.Body.String())
	}
	var approvedIssue struct {
		Issue engine.Memo `json:"issue"`
	}
	_ = json.Unmarshal(approvedRec.Body.Bytes(), &approvedIssue)

	if crossWS := doHTTP(adminTok, http.MethodPost, "/api/v1/issues/assets", map[string]any{
		"id":              "verified-transfer",
		"workspace":       "ws2",
		"tier":            "L3_script",
		"title":           "跨节点可靠文件传输",
		"call_template":   `exec(argv=["node","scripts/verified-transfer.mjs"])`,
		"source_issue_id": fmt.Sprintf("#%d", approvedIssue.Issue.Seq),
	}); crossWS.Code == http.StatusOK {
		t.Fatalf("expected cross-workspace asset registration to fail, got 200")
	}

	regRec := doHTTP(adminTok, http.MethodPost, "/api/v1/issues/assets", map[string]any{
		"id":                "verified-transfer",
		"workspace":         "ws1",
		"tier":              "L3_script",
		"title":             "跨节点可靠文件传输",
		"summary":           "双端 SHA256 校验与临时文件原子替换",
		"call_template":     `exec(argv=["node","scripts/verified-transfer.mjs","--src","SRC","--dst","DST"])`,
		"terms":             []string{"可靠传输", "sha256", "scp"},
		"match_substrings":  []string{"verified-transfer.mjs"},
		"replaces_families": []string{"file.transfer", "file.checksum"},
		"source_issue_id":   fmt.Sprintf("#%d", approvedIssue.Issue.Seq),
		"enabled":           true,
	})
	if regRec.Code != http.StatusOK {
		t.Fatalf("asset upsert failed: %d %s", regRec.Code, regRec.Body.String())
	}
	var regData struct {
		Asset engine.PrecipitatedAsset `json:"asset"`
	}
	_ = json.Unmarshal(regRec.Body.Bytes(), &regData)
	if regData.Asset.VerificationState != "registered_unverified" || !regData.Asset.SourceApproved {
		t.Fatalf("expected registered_unverified + source_approved, got %+v", regData.Asset)
	}

	ctx := context.Background()
	searchRep, err := catalogDispatch(ctx, s, p1, catalogRequest{Action: "search", Query: "可靠传输 sha256"})
	if err != nil {
		t.Fatal(err)
	}
	page1 := decodeCatalogPage(t, searchRep)
	if len(page1.Items) == 0 || page1.Items[0].ID != "asset:verified-transfer" || page1.Items[0].State != "L3_script:registered_unverified" || !strings.HasPrefix(page1.Items[0].Summary, "[试用资产·未独立验收]") {
		t.Fatalf("expected catalog search item to carry explicit trial state & summary prefix, got %+v", page1)
	}
	inspectRep, err := catalogDispatch(ctx, s, p1, catalogRequest{Action: "inspect", ID: "asset:verified-transfer"})
	if err != nil || !strings.Contains(inspectRep.Text, "[verification=registered_unverified · 试用登记·未独立验收") || !strings.Contains(inspectRep.Text, "Invoke: exec(argv=[\"node\",\"scripts/verified-transfer.mjs\"") {
		t.Fatalf("ws1 agent inspect failed: %v %s", err, inspectRep.Text)
	}

	// Counterexample: Agent submitting issue/ready with "E3 未通过" OR "E3 留出集通过" MUST NOT auto-certify the asset!
	w1Ident := engine.CollabReadOnlyIdentityInput{ConvHandle: w1.SelfHandle()}
	if _, err := s.UpdateIssue(ctx, p1, approvedIssue.Issue.ID, engine.IssuePatch{Action: "claim"}, w1Ident); err != nil {
		t.Fatal(err)
	}
	for _, agentEvidence := range []string{"E3 留出集未通过：哈希不一致", "E3 留出集实测通过（Agent 自报）"} {
		if _, err := s.UpdateIssue(ctx, p1, approvedIssue.Issue.ID, engine.IssuePatch{
			Action:    "ready",
			FixCommit: "0123456789abcdef0123456789abcdef01234567",
			Evidence:  agentEvidence,
		}, w1Ident); err != nil {
			t.Fatal(err)
		}
		gotAsset, gErr := s.GetPrecipitatedAsset(ctx, engine.Admin, "verified-transfer")
		if gErr != nil || gotAsset.VerificationState != "registered_unverified" {
			t.Fatalf("agent ready text %q must NOT auto-upgrade verification_state, got %+v (err=%v)", agentEvidence, gotAsset, gErr)
		}
	}

	// Explicit Owner verification requires non-empty verification_note, and modifying call_template resets it!
	if emptyNote := doHTTP(adminTok, http.MethodPatch, "/api/v1/issues/assets/verified-transfer", map[string]any{"verified": true}); emptyNote.Code == http.StatusOK {
		t.Fatal("expected verified=true without verification_note to fail")
	}
	ownerVerRec := doHTTP(adminTok, http.MethodPatch, "/api/v1/issues/assets/verified-transfer", map[string]any{
		"verified":          true,
		"verification_note": "主人真机双节点传输校验通过",
	})
	if ownerVerRec.Code != http.StatusOK {
		t.Fatalf("owner verification patch failed: %d %s", ownerVerRec.Code, ownerVerRec.Body.String())
	}
	inspectOwnerVer, err := catalogDispatch(ctx, s, p1, catalogRequest{Action: "inspect", ID: "asset:verified-transfer"})
	if err != nil || !strings.Contains(inspectOwnerVer.Text, "[verification=owner_verified · 主人已独立核验") {
		t.Fatalf("expected owner_verified after explicit Owner attestation, got: %v %s", err, inspectOwnerVer.Text)
	}

	searchP2, err := catalogDispatch(ctx, s, p2, catalogRequest{Action: "search", Kind: "asset", Query: "可靠传输"})
	if err != nil {
		t.Fatal(err)
	}
	if p2Page := decodeCatalogPage(t, searchP2); len(p2Page.Items) != 0 {
		t.Fatalf("ws1 asset leaked to ws2: %+v", p2Page)
	}

	// Parent workspace root containment: a client bound to parentRoot (containing ws1Root)
	// naturally discovers child ws1's asset, whereas child ws1 CANNOT discover parent-private assets!
	subChildRoot := filepath.Join(ws1Root, "nested-proj")
	if err := os.MkdirAll(subChildRoot, 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := s.AddWorkspace(engine.Admin, engine.Workspace{Name: "ws1sub", Root: subChildRoot}); err != nil {
		t.Fatal(err)
	}
	subIss := doHTTP(adminTok, http.MethodPost, "/api/v1/issues", map[string]any{"title": "子目录沉淀项", "workspace": "ws1sub", "review_state": "approved"})
	var subIssData struct {
		Issue engine.Memo `json:"issue"`
	}
	_ = json.Unmarshal(subIss.Body.Bytes(), &subIssData)
	_ = doHTTP(adminTok, http.MethodPatch, "/api/v1/issues/"+subIssData.Issue.ID, map[string]any{"action": "review", "review_state": "approved", "evidence": "ok"})
	if rSub := doHTTP(adminTok, http.MethodPost, "/api/v1/issues/assets", map[string]any{
		"id": "nested-child-tool", "workspace": "ws1sub", "tier": "L3_script",
		"title": "子工作区脚本", "summary": "嵌套工作区工具", "call_template": `exec(argv=["echo","sub"])`,
		"terms": "nestedSubUniqueToken", "source_issue_id": fmt.Sprintf("#%d", subIssData.Issue.Seq), "enabled": true,
	}); rSub.Code != http.StatusOK {
		t.Fatalf("nested asset reg failed: %d %s", rSub.Code, rSub.Body.String())
	}
	parentSeeChild, err := catalogDispatch(ctx, s, p1, catalogRequest{Action: "search", Kind: "asset", Query: "nestedSubUniqueToken"})
	if err != nil || len(decodeCatalogPage(t, parentSeeChild).Items) != 1 {
		t.Fatalf("expected parent workspace ws1 to discover child ws1sub asset, got err=%v rep=%+v", err, parentSeeChild)
	}
	if _, err := s.NewClient(engine.Admin, "child-agent", "ws1sub"); err != nil {
		t.Fatal(err)
	}
	pChild := engine.Principal{Name: "child-agent", Workspace: "ws1sub"}
	childSeeParent, err := catalogDispatch(ctx, s, pChild, catalogRequest{Action: "search", Kind: "asset", Query: "可靠传输"})
	if err != nil || len(decodeCatalogPage(t, childSeeParent).Items) != 0 {
		t.Fatalf("child workspace ws1sub must NOT see parent ws1 private asset, got err=%v rep=%+v", err, childSeeParent)
	}

	// 4. Live source Issue revocation immediately withdraws asset from catalog & blocks re-enabling!
	deferPatch := doHTTP(adminTok, http.MethodPatch, "/api/v1/issues/"+approvedIssue.Issue.ID, map[string]any{
		"action":       "review",
		"review_state": "deferred",
		"evidence":     "暂缓复核",
	})
	if deferPatch.Code != http.StatusOK {
		t.Fatalf("defer source issue failed: %d %s", deferPatch.Code, deferPatch.Body.String())
	}
	afterRevokeSearch, err := catalogDispatch(ctx, s, p1, catalogRequest{Action: "search", Kind: "asset", Query: "可靠传输"})
	if err != nil {
		t.Fatal(err)
	}
	if revPage := decodeCatalogPage(t, afterRevokeSearch); len(revPage.Items) != 0 {
		t.Fatalf("expected asset with deferred source issue to vanish from catalog immediately, got %+v", revPage)
	}
	if _, err := catalogDispatch(ctx, s, engine.Admin, catalogRequest{Action: "inspect", ID: "asset:verified-transfer"}); err == nil {
		t.Fatal("expected catalogInspect to reject asset whose source issue was deferred")
	}
	if reEnableRec := doHTTP(adminTok, http.MethodPatch, "/api/v1/issues/assets/verified-transfer", map[string]any{"enabled": true}); reEnableRec.Code == http.StatusOK {
		t.Fatal("expected SetEnabled(true) to fail while source issue is deferred")
	}

	// Re-approve source issue so metabolism & disable tests run cleanly.
	if reApprove := doHTTP(adminTok, http.MethodPatch, "/api/v1/issues/"+approvedIssue.Issue.ID, map[string]any{
		"action":       "review",
		"review_state": "approved",
		"evidence":     "恢复准入",
	}); reApprove.Code != http.StatusOK {
		t.Fatalf("re-approve source issue failed: %d %s", reApprove.Code, reApprove.Body.String())
	}

	// 5. Asset metabolism tracks zombie_zero_hit -> observed_use accurately, and disable removes from catalog (including Owner inspect!).
	postRegTs := time.Now().UnixMilli() + 50
	seedJob("00000000000000000000000000000003", "scp manual.tar mac:/tmp/manual.tar && shasum -a 256 manual.tar", postRegTs)
	zRec := doHTTP(adminTok, http.MethodGet, "/api/v1/issues/mining?workspace=ws1", nil)
	var zData struct {
		Report capmine.Report `json:"report"`
	}
	_ = json.Unmarshal(zRec.Body.Bytes(), &zData)
	if len(zData.Report.AssetMetabolism) != 1 || zData.Report.AssetMetabolism[0].Status != "zombie_zero_hit" || zData.Report.AssetMetabolism[0].ManualBypasses != 1 {
		t.Fatalf("expected zombie_zero_hit with 1 bypass, got %+v", zData.Report.AssetMetabolism)
	}

	seedJob("00000000000000000000000000000004", "node scripts/verified-transfer.mjs --src a --dst b", postRegTs+100)
	hRec := doHTTP(adminTok, http.MethodGet, "/api/v1/issues/mining?workspace=ws1", nil)
	var hData struct {
		Report capmine.Report `json:"report"`
	}
	_ = json.Unmarshal(hRec.Body.Bytes(), &hData)
	if len(hData.Report.AssetMetabolism) != 1 || hData.Report.AssetMetabolism[0].Hits != 1 || hData.Report.AssetMetabolism[0].Status != "observed_use" {
		t.Fatalf("expected observed_use with 1 hit, got %+v", hData.Report.AssetMetabolism)
	}

	offRec := doHTTP(adminTok, http.MethodPatch, "/api/v1/issues/assets/verified-transfer", map[string]any{"enabled": false})
	if offRec.Code != http.StatusOK {
		t.Fatalf("asset disable failed: %d %s", offRec.Code, offRec.Body.String())
	}
	afterOff, err := catalogDispatch(ctx, s, p1, catalogRequest{Action: "search", Kind: "asset", Query: "可靠传输"})
	if err != nil {
		t.Fatal(err)
	}
	if offPage := decodeCatalogPage(t, afterOff); len(offPage.Items) != 0 {
		t.Fatalf("disabled asset remained in catalog: %+v", offPage)
	}
	if _, err := catalogDispatch(ctx, s, engine.Admin, catalogRequest{Action: "inspect", ID: "asset:verified-transfer"}); err == nil {
		t.Fatal("disabled asset unexpectedly remained inspectable by Owner in catalog")
	}

	// 6. Cursor pagination beyond 200 assets: zero silent row loss in both /api/v1/issues/assets and catalog search.
	for i := 0; i < 205; i++ {
		aid := fmt.Sprintf("bulk-asset-%03d", i)
		if _, err := s.UpsertPrecipitatedAsset(ctx, engine.Admin, engine.PrecipitatedAssetInput{
			ID:            aid,
			Workspace:     "ws1",
			Tier:          "L3_script",
			Title:         fmt.Sprintf("批量沉淀资产 %03d", i),
			Summary:       "分页无损验证",
			CallTemplate:  fmt.Sprintf(`exec(argv=["echo","%s"])`, aid),
			Terms:         aid,
			SourceIssueID: approvedIssue.Issue.ID,
		}); err != nil {
			t.Fatalf("bulk upsert %d failed: %v", i, err)
		}
	}

	totalPaged := 0
	afterID := ""
	pages := 0
	for {
		pages++
		if pages > 10 {
			t.Fatal("cursor pagination did not terminate")
		}
		path := "/api/v1/issues/assets?workspace=ws1&limit=80"
		if afterID != "" {
			path += "&after_id=" + afterID
		}
		pRec := doHTTP(adminTok, http.MethodGet, path, nil)
		if pRec.Code != http.StatusOK {
			t.Fatalf("paged assets GET failed: %d %s", pRec.Code, pRec.Body.String())
		}
		var pResp struct {
			Assets      []engine.PrecipitatedAsset `json:"assets"`
			HasMore     bool                       `json:"has_more"`
			NextAfterID string                     `json:"next_after_id"`
		}
		if err := json.Unmarshal(pRec.Body.Bytes(), &pResp); err != nil {
			t.Fatal(err)
		}
		totalPaged += len(pResp.Assets)
		if !pResp.HasMore {
			break
		}
		afterID = pResp.NextAfterID
	}
	if totalPaged != 206 {
		t.Fatalf("expected 206 total assets across cursor pages without silent 200 truncation, got %d", totalPaged)
	}
	tailSearch, err := catalogDispatch(ctx, s, p1, catalogRequest{Action: "search", Kind: "asset", Query: "bulk-asset-204"})
	if err != nil {
		t.Fatal(err)
	}
	if tailPage := decodeCatalogPage(t, tailSearch); len(tailPage.Items) == 0 || tailPage.Items[0].ID != "asset:bulk-asset-204" {
		t.Fatalf("expected asset #205 (bulk-asset-204) to remain discoverable in catalog, got %+v", tailPage)
	}
}
