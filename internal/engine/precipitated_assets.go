package engine

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

const (
	DefaultPrecipitatedAssetPageLimit = 100
	MaxPrecipitatedAssetPageLimit     = 500
)

type PrecipitatedAsset struct {
	ID                string   `json:"id"`
	Workspace         string   `json:"workspace,omitempty"`
	Tier              string   `json:"tier"`
	Title             string   `json:"title"`
	Summary           string   `json:"summary"`
	CallTemplate      string   `json:"call_template"`
	Terms             string   `json:"terms,omitempty"`
	MatchSubstrings   []string `json:"match_substrings,omitempty"`
	ReplacesFamilies  []string `json:"replaces_families,omitempty"`
	SourceIssueID     string   `json:"source_issue_id,omitempty"`
	SourceIssueSeq    int64    `json:"source_issue_seq,omitempty"`
	SourceApproved    bool     `json:"source_approved"`
	VerificationState string   `json:"verification_state"`
	VerificationNote  string   `json:"verification_note,omitempty"`
	Enabled           bool     `json:"enabled"`
	CreatedAt         int64    `json:"created_at"`
	UpdatedAt         int64    `json:"updated_at"`
}

type PrecipitatedAssetInput struct {
	ID               string   `json:"id"`
	Workspace        string   `json:"workspace,omitempty"`
	Tier             string   `json:"tier"`
	Title            string   `json:"title"`
	Summary          string   `json:"summary"`
	CallTemplate     string   `json:"call_template"`
	Terms            string   `json:"terms,omitempty"`
	MatchSubstrings  []string `json:"match_substrings,omitempty"`
	ReplacesFamilies []string `json:"replaces_families,omitempty"`
	SourceIssueID    string   `json:"source_issue_id,omitempty"`
	Enabled          *bool    `json:"enabled,omitempty"`
}

type PrecipitatedAssetPatch struct {
	Enabled          *bool   `json:"enabled,omitempty"`
	Verified         *bool   `json:"verified,omitempty"`
	VerificationNote *string `json:"verification_note,omitempty"`
}

type PrecipitatedAssetFilter struct {
	Workspace   string
	EnabledOnly bool
	Limit       int
	AfterID     string
}

type PrecipitatedAssetPage struct {
	Items       []PrecipitatedAsset `json:"items"`
	HasMore     bool                `json:"has_more"`
	NextAfterID string              `json:"next_after_id,omitempty"`
}

var precipitatedAssetIDRe = regexp.MustCompile(`^[A-Za-z0-9_.:/-]{2,96}$`)

func (s *Store) ensurePrecipitatedAssetsTable() error {
	_, err := s.DB.Exec(`CREATE TABLE IF NOT EXISTS precipitated_assets (
		id TEXT PRIMARY KEY,
		workspace TEXT NOT NULL DEFAULT '',
		tier TEXT NOT NULL DEFAULT 'L3_script',
		title TEXT NOT NULL,
		summary TEXT NOT NULL DEFAULT '',
		call_template TEXT NOT NULL,
		terms TEXT NOT NULL DEFAULT '',
		match_substrings TEXT NOT NULL DEFAULT '[]',
		replaces_families TEXT NOT NULL DEFAULT '[]',
		source_issue_id TEXT NOT NULL DEFAULT '',
		owner_verified INTEGER NOT NULL DEFAULT 0,
		verification_note TEXT NOT NULL DEFAULT '',
		enabled INTEGER NOT NULL DEFAULT 1,
		created_at INTEGER NOT NULL,
		updated_at INTEGER NOT NULL
	);
	CREATE INDEX IF NOT EXISTS precipitated_assets_ws_enabled ON precipitated_assets(workspace, enabled, updated_at DESC);`)
	if err != nil {
		return err
	}
	ensureColumn(s.DB, "precipitated_assets", "owner_verified INTEGER NOT NULL DEFAULT 0")
	ensureColumn(s.DB, "precipitated_assets", "verification_note TEXT NOT NULL DEFAULT ''")
	return nil
}

func normalizeAssetTier(raw string) (string, error) {
	v := strings.TrimSpace(raw)
	switch v {
	case "", "L3_script":
		return "L3_script", nil
	case "L1_discovery", "L2_simplify", "L4_skill", "L5_capability":
		return v, nil
	default:
		return "", WithEffect(errors.New("tier 必须为 L1_discovery|L2_simplify|L3_script|L4_skill|L5_capability"), EffectNone)
	}
}

func cleanAssetSlice(in []string, maxItems, maxLen int) []string {
	out := make([]string, 0, min(len(in), maxItems))
	seen := map[string]bool{}
	for _, raw := range in {
		v := strings.TrimSpace(raw)
		if v == "" || len(v) > maxLen || seen[v] {
			continue
		}
		seen[v] = true
		out = append(out, v)
		if len(out) >= maxItems {
			break
		}
	}
	return out
}

// isAssetSourceIssueApprovedLive strictly verifies that the linked source Issue
// still exists, carries an explicit Owner review_state == "approved" (never
// treating legacy/agent empty "" as approved), is not archived or closed as
// not_planned/duplicate, and remains workspace-compatible.
func isAssetSourceIssueApprovedLive(memoID, memoWS, memoStatus, memoMetaRaw, assetWS string) bool {
	if strings.TrimSpace(memoID) == "" || memoStatus == "archived" {
		return false
	}
	if strings.TrimSpace(memoMetaRaw) == "" {
		return false
	}
	var meta IssueMeta
	if json.Unmarshal([]byte(memoMetaRaw), &meta) != nil {
		return false
	}
	if strings.ToLower(strings.TrimSpace(meta.ReviewState)) != "approved" {
		return false
	}
	if meta.CloseReason == "not_planned" || meta.CloseReason == "duplicate" {
		return false
	}
	if memoWS != "" && (assetWS == "" || assetWS != memoWS) {
		return false
	}
	return true
}

// computeAssetVerificationState separates trial registration from explicit Owner
// verification without keyword heuristics on agent-submitted Issue text.
func computeAssetVerificationState(sourceApproved, ownerVerified bool, verificationNote string) string {
	if !sourceApproved {
		return "source_unapproved"
	}
	if ownerVerified && strings.TrimSpace(verificationNote) != "" {
		return "owner_verified"
	}
	return "registered_unverified"
}

func validateAssetSourceIssue(srcMemo Memo, assetWorkspace string) error {
	if srcMemo.Status == "archived" {
		return WithEffect(errors.New("沉淀资产关联的源 Issue 已归档，不可入库"), EffectNone)
	}
	if srcMemo.Issue.CloseReason == "not_planned" || srcMemo.Issue.CloseReason == "duplicate" {
		return WithEffect(errors.New("沉淀资产关联的源 Issue 已按不纳入或重复关闭，不可入库"), EffectNone)
	}
	if strings.ToLower(strings.TrimSpace(srcMemo.Issue.ReviewState)) != "approved" {
		return WithEffect(errors.New("沉淀资产关联的源 Issue 尚未显式通过主人准入审批（review_state 必须为 approved）"), EffectNone)
	}
	if srcMemo.Workspace != "" {
		if assetWorkspace == "" {
			return WithEffect(errors.New("全局沉淀资产不能绑定工作区私有 Issue，请保持工作区一致"), EffectNone)
		}
		if assetWorkspace != srcMemo.Workspace {
			return WithEffect(errors.New("沉淀资产工作区与源 Issue 工作区不一致"), EffectNone)
		}
	}
	return nil
}

func (s *Store) UpsertPrecipitatedAsset(ctx context.Context, p Principal, in PrecipitatedAssetInput) (PrecipitatedAsset, error) {
	if s == nil || s.DB == nil {
		return PrecipitatedAsset{}, WithEffect(errors.New("store unavailable"), EffectNone)
	}
	if !p.IsOwner() {
		return PrecipitatedAsset{}, WithEffect(ErrDenied, EffectNone)
	}
	if ctx == nil {
		ctx = context.Background()
	}
	id := strings.TrimSpace(in.ID)
	if !precipitatedAssetIDRe.MatchString(id) || strings.Contains(id, "..") {
		return PrecipitatedAsset{}, WithEffect(errors.New("沉淀资产 id 格式无效"), EffectNone)
	}
	tier, err := normalizeAssetTier(in.Tier)
	if err != nil {
		return PrecipitatedAsset{}, err
	}
	title, _, err := scrubAXUserText(strings.TrimSpace(in.Title), 120)
	if err != nil || title == "" {
		return PrecipitatedAsset{}, WithEffect(errors.New("沉淀资产 title 不能为空"), EffectNone)
	}
	summary, _, err := scrubAXUserText(strings.TrimSpace(in.Summary), 300)
	if err != nil {
		return PrecipitatedAsset{}, err
	}
	callTpl, _, err := scrubAXUserText(strings.TrimSpace(in.CallTemplate), 512)
	if err != nil || callTpl == "" {
		return PrecipitatedAsset{}, WithEffect(errors.New("沉淀资产 call_template 不能为空"), EffectNone)
	}
	terms, _, err := scrubAXUserText(strings.TrimSpace(in.Terms), 300)
	if err != nil {
		return PrecipitatedAsset{}, err
	}
	ws := strings.TrimSpace(in.Workspace)
	if ws != "" {
		if _, wErr := s.Workspace(p, ws); wErr != nil {
			return PrecipitatedAsset{}, WithEffect(wErr, EffectNone)
		}
	}
	srcIssueRaw := strings.TrimSpace(in.SourceIssueID)
	if srcIssueRaw == "" {
		return PrecipitatedAsset{}, WithEffect(errors.New("沉淀资产必须绑定已准入立项的 source_issue_id（如 #42）"), EffectNone)
	}
	srcIssue, err := s.resolveIssueID(ctx, srcIssueRaw)
	if err != nil {
		return PrecipitatedAsset{}, WithEffect(errors.New("未找到指定的源 Issue，请确认编号或先准入立项"), EffectNone)
	}
	srcMemo, err := s.GetMemoContext(ctx, p, srcIssue)
	if err != nil {
		return PrecipitatedAsset{}, err
	}
	if err := validateAssetSourceIssue(srcMemo, ws); err != nil {
		return PrecipitatedAsset{}, err
	}

	matches := cleanAssetSlice(in.MatchSubstrings, 12, 160)
	if len(matches) == 0 {
		matches = []string{id}
	}
	replaces := cleanAssetSlice(in.ReplacesFamilies, 12, 80)
	matchRaw, _ := json.Marshal(matches)
	repRaw, _ := json.Marshal(replaces)
	enabled := true
	if in.Enabled != nil {
		enabled = *in.Enabled
	}
	enInt := 0
	if enabled {
		enInt = 1
	}
	now := time.Now().UnixMilli()
	// Updating call_template or source_issue_id resets owner_verified to 0 when changed so modified templates require fresh attestation.
	_, err = s.DB.ExecContext(ctx, `INSERT INTO precipitated_assets(
		id, workspace, tier, title, summary, call_template, terms, match_substrings, replaces_families, source_issue_id, owner_verified, verification_note, enabled, created_at, updated_at
	) VALUES(?,?,?,?,?,?,?,?,?,?,0,'',?,?,?)
	ON CONFLICT(id) DO UPDATE SET
		owner_verified=CASE WHEN precipitated_assets.call_template=excluded.call_template AND precipitated_assets.source_issue_id=excluded.source_issue_id AND precipitated_assets.workspace=excluded.workspace THEN precipitated_assets.owner_verified ELSE 0 END,
		verification_note=CASE WHEN precipitated_assets.call_template=excluded.call_template AND precipitated_assets.source_issue_id=excluded.source_issue_id AND precipitated_assets.workspace=excluded.workspace THEN precipitated_assets.verification_note ELSE '' END,
		workspace=excluded.workspace,
		tier=excluded.tier,
		title=excluded.title,
		summary=excluded.summary,
		call_template=excluded.call_template,
		terms=excluded.terms,
		match_substrings=excluded.match_substrings,
		replaces_families=excluded.replaces_families,
		source_issue_id=excluded.source_issue_id,
		enabled=excluded.enabled,
		updated_at=excluded.updated_at`,
		id, ws, tier, title, summary, callTpl, terms, string(matchRaw), string(repRaw), srcIssue, enInt, now, now,
	)
	if err != nil {
		return PrecipitatedAsset{}, err
	}
	_ = s.Audit(p.Name, "asset.upsert", id)
	return s.GetPrecipitatedAsset(ctx, p, id)
}

func (s *Store) PatchPrecipitatedAsset(ctx context.Context, p Principal, id string, patch PrecipitatedAssetPatch) (PrecipitatedAsset, error) {
	if !p.IsOwner() {
		return PrecipitatedAsset{}, WithEffect(ErrDenied, EffectNone)
	}
	if ctx == nil {
		ctx = context.Background()
	}
	id = strings.TrimSpace(id)
	cur, err := s.GetPrecipitatedAsset(ctx, p, id)
	if err != nil {
		return PrecipitatedAsset{}, err
	}
	nextEnabled := cur.Enabled
	if patch.Enabled != nil {
		nextEnabled = *patch.Enabled
	}
	if nextEnabled && !cur.SourceApproved {
		return PrecipitatedAsset{}, WithEffect(errors.New("沉淀资产关联的源 Issue 当前未处于显式 approved 准入态，无法启用"), EffectNone)
	}
	nextVerified := cur.VerificationState == "owner_verified"
	nextNote := cur.VerificationNote
	if patch.VerificationNote != nil {
		cleanNote, _, nErr := scrubAXUserText(strings.TrimSpace(*patch.VerificationNote), 500)
		if nErr != nil {
			return PrecipitatedAsset{}, nErr
		}
		nextNote = cleanNote
	}
	if patch.Verified != nil {
		nextVerified = *patch.Verified
		if nextVerified {
			if !cur.SourceApproved {
				return PrecipitatedAsset{}, WithEffect(errors.New("源 Issue 未处于准入态，无法标记为已核验"), EffectNone)
			}
			if strings.TrimSpace(nextNote) == "" {
				return PrecipitatedAsset{}, WithEffect(errors.New("标记主人已独立核验须填写非空 verification_note 核验依据"), EffectNone)
			}
		} else if patch.VerificationNote == nil {
			nextNote = ""
		}
	}
	enInt, verInt := 0, 0
	if nextEnabled {
		enInt = 1
	}
	if nextVerified {
		verInt = 1
	}
	res, err := s.DB.ExecContext(ctx, `UPDATE precipitated_assets SET enabled=?, owner_verified=?, verification_note=?, updated_at=? WHERE id=?`,
		enInt, verInt, nextNote, time.Now().UnixMilli(), id)
	if err != nil {
		return PrecipitatedAsset{}, err
	}
	aff, _ := res.RowsAffected()
	if aff == 0 {
		return PrecipitatedAsset{}, WithEffect(ErrNotFound, EffectNone)
	}
	_ = s.Audit(p.Name, "asset.patch", id)
	return s.GetPrecipitatedAsset(ctx, p, id)
}

func (s *Store) SetPrecipitatedAssetEnabled(ctx context.Context, p Principal, id string, enabled bool) (PrecipitatedAsset, error) {
	return s.PatchPrecipitatedAsset(ctx, p, id, PrecipitatedAssetPatch{Enabled: &enabled})
}

const precipitatedAssetJoinedCols = `pa.id, pa.workspace, pa.tier, pa.title, pa.summary, pa.call_template, pa.terms,
	pa.match_substrings, pa.replaces_families, pa.source_issue_id, pa.owner_verified, pa.verification_note, pa.enabled, pa.created_at, pa.updated_at,
	COALESCE(m.id, ''), COALESCE(m.workspace, ''), COALESCE(m.seq, 0), COALESCE(m.status, ''), COALESCE(m.issue_meta, '')`

func scanPrecipitatedAsset(scanner interface{ Scan(...any) error }) (PrecipitatedAsset, error) {
	var a PrecipitatedAsset
	var matchRaw, repRaw, memoID, memoWS, issueStatus, issueMetaRaw string
	var en, ov int
	err := scanner.Scan(
		&a.ID, &a.Workspace, &a.Tier, &a.Title, &a.Summary, &a.CallTemplate, &a.Terms,
		&matchRaw, &repRaw, &a.SourceIssueID, &ov, &a.VerificationNote, &en, &a.CreatedAt, &a.UpdatedAt,
		&memoID, &memoWS, &a.SourceIssueSeq, &issueStatus, &issueMetaRaw,
	)
	if err != nil {
		return PrecipitatedAsset{}, err
	}
	a.Enabled = en != 0
	a.SourceApproved = isAssetSourceIssueApprovedLive(memoID, memoWS, issueStatus, issueMetaRaw, a.Workspace)
	a.VerificationState = computeAssetVerificationState(a.SourceApproved, ov != 0, a.VerificationNote)
	_ = json.Unmarshal([]byte(matchRaw), &a.MatchSubstrings)
	_ = json.Unmarshal([]byte(repRaw), &a.ReplacesFamilies)
	return a, nil
}

func (a PrecipitatedAsset) ActiveForCatalog() bool {
	return a.Enabled && a.SourceApproved
}

func (s *Store) workspaceRootContains(parentWS, childWS string) bool {
	if parentWS == "" || childWS == "" {
		return false
	}
	if parentWS == childWS {
		return true
	}
	pw, err := s.Workspace(Admin, parentWS)
	if err != nil || pw.Root == "" {
		return false
	}
	cw, err := s.Workspace(Admin, childWS)
	if err != nil || cw.Root == "" {
		return false
	}
	rel, err := filepath.Rel(pw.Root, cw.Root)
	if err != nil {
		return false
	}
	return rel == "." || (rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)))
}

func (s *Store) containedWorkspacesFor(ws string) []string {
	ws = strings.TrimSpace(ws)
	if ws == "" {
		return nil
	}
	out := []string{ws}
	all, err := s.Workspaces(Admin)
	if err != nil {
		return out
	}
	for _, cand := range all {
		if cand.Name != ws && s.workspaceRootContains(ws, cand.Name) {
			out = append(out, cand.Name)
		}
	}
	return out
}

func assetVisibleWithAllowedSet(eff Principal, a PrecipitatedAsset, allowedWS map[string]bool) bool {
	if eff.IsOwner() {
		return true
	}
	if !a.ActiveForCatalog() || !eff.AllowsNode("local") {
		return false
	}
	if a.Workspace == "" {
		return true
	}
	return eff.Workspace != "" && allowedWS[a.Workspace]
}

func (s *Store) allowedAssetWorkspaceSet(ws string) map[string]bool {
	list := s.containedWorkspacesFor(ws)
	out := make(map[string]bool, len(list))
	for _, w := range list {
		out[w] = true
	}
	return out
}

func (s *Store) GetPrecipitatedAsset(ctx context.Context, p Principal, id string) (PrecipitatedAsset, error) {
	if s == nil || s.DB == nil {
		return PrecipitatedAsset{}, WithEffect(errors.New("store unavailable"), EffectNone)
	}
	if ctx == nil {
		ctx = context.Background()
	}
	eff, err := s.resolveMemoCaller(ctx, p)
	if err != nil {
		return PrecipitatedAsset{}, err
	}
	a, err := scanPrecipitatedAsset(s.DB.QueryRowContext(
		ctx,
		`SELECT `+precipitatedAssetJoinedCols+` FROM precipitated_assets pa LEFT JOIN memos m ON m.id=pa.source_issue_id WHERE pa.id=?`,
		strings.TrimSpace(id),
	))
	if errors.Is(err, sql.ErrNoRows) {
		return PrecipitatedAsset{}, WithEffect(ErrNotFound, EffectNone)
	}
	if err != nil {
		return PrecipitatedAsset{}, err
	}
	if !assetVisibleWithAllowedSet(eff, a, s.allowedAssetWorkspaceSet(eff.Workspace)) {
		return PrecipitatedAsset{}, WithEffect(ErrNotFound, EffectNone)
	}
	return a, nil
}

const liveApprovedSourceSQL = `(m.id IS NOT NULL AND m.status<>'archived'
	AND LOWER(TRIM(COALESCE(json_extract(m.issue_meta,'$.review_state'),'')))='approved'
	AND COALESCE(json_extract(m.issue_meta,'$.close_reason'),'') NOT IN ('not_planned','duplicate')
	AND (m.workspace='' OR (pa.workspace<>'' AND pa.workspace=m.workspace)))`

func (s *Store) ListPrecipitatedAssetsPage(ctx context.Context, p Principal, f PrecipitatedAssetFilter) (PrecipitatedAssetPage, error) {
	if s == nil || s.DB == nil {
		return PrecipitatedAssetPage{}, WithEffect(errors.New("store unavailable"), EffectNone)
	}
	if ctx == nil {
		ctx = context.Background()
	}
	eff, err := s.resolveMemoCaller(ctx, p)
	if err != nil {
		return PrecipitatedAssetPage{}, err
	}
	enabledOnly := f.EnabledOnly
	if !eff.IsOwner() {
		enabledOnly = true
		if !eff.AllowsNode("local") {
			return PrecipitatedAssetPage{Items: []PrecipitatedAsset{}}, nil
		}
	}
	limit := f.Limit
	if limit <= 0 {
		limit = DefaultPrecipitatedAssetPageLimit
	} else if limit > MaxPrecipitatedAssetPageLimit {
		limit = MaxPrecipitatedAssetPageLimit
	}

	var conds []string
	var args []any
	if enabledOnly {
		conds = append(conds, "pa.enabled=1", liveApprovedSourceSQL)
	}
	if after := strings.TrimSpace(f.AfterID); after != "" {
		conds = append(conds, "pa.id>?")
		args = append(args, after)
	}
	ws := strings.TrimSpace(f.Workspace)
	var allowedSet map[string]bool
	if !eff.IsOwner() {
		if eff.Workspace != "" {
			allowedWS := s.containedWorkspacesFor(eff.Workspace)
			allowedSet = make(map[string]bool, len(allowedWS))
			holders := make([]string, len(allowedWS))
			for i, wName := range allowedWS {
				allowedSet[wName] = true
				holders[i] = "?"
				args = append(args, wName)
			}
			conds = append(conds, "(pa.workspace='' OR pa.workspace IN ("+strings.Join(holders, ",")+"))")
		} else {
			conds = append(conds, "pa.workspace=''")
		}
	} else if ws != "" {
		conds = append(conds, "(pa.workspace='' OR pa.workspace=?)")
		args = append(args, ws)
	}

	q := `SELECT ` + precipitatedAssetJoinedCols + ` FROM precipitated_assets pa LEFT JOIN memos m ON m.id=pa.source_issue_id`
	if len(conds) > 0 {
		q += " WHERE " + strings.Join(conds, " AND ")
	}
	q += " ORDER BY pa.id ASC LIMIT ?"
	args = append(args, limit+1)

	rows, err := s.DB.QueryContext(ctx, q, args...)
	if err != nil {
		return PrecipitatedAssetPage{}, err
	}
	defer rows.Close()

	items := make([]PrecipitatedAsset, 0, min(limit+1, 64))
	for rows.Next() {
		a, sErr := scanPrecipitatedAsset(rows)
		if sErr != nil {
			return PrecipitatedAssetPage{}, sErr
		}
		if assetVisibleWithAllowedSet(eff, a, allowedSet) && (!enabledOnly || a.ActiveForCatalog()) {
			items = append(items, a)
		}
	}
	if err := rows.Err(); err != nil {
		return PrecipitatedAssetPage{}, err
	}
	page := PrecipitatedAssetPage{Items: items}
	if len(page.Items) > limit {
		page.Items = page.Items[:limit]
		page.HasMore = true
		page.NextAfterID = page.Items[limit-1].ID
	}
	return page, nil
}

func (s *Store) ListPrecipitatedAssets(ctx context.Context, p Principal, workspace string, enabledOnly bool) ([]PrecipitatedAsset, error) {
	all := []PrecipitatedAsset{}
	afterID := ""
	for {
		page, err := s.ListPrecipitatedAssetsPage(ctx, p, PrecipitatedAssetFilter{
			Workspace:   workspace,
			EnabledOnly: enabledOnly,
			Limit:       MaxPrecipitatedAssetPageLimit,
			AfterID:     afterID,
		})
		if err != nil {
			return nil, err
		}
		all = append(all, page.Items...)
		if !page.HasMore || page.NextAfterID == "" || page.NextAfterID == afterID {
			break
		}
		afterID = page.NextAfterID
	}
	return all, nil
}
