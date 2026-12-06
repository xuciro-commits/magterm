package engine

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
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
	VerificationState string   `json:"verification_state"`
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
		enabled INTEGER NOT NULL DEFAULT 1,
		created_at INTEGER NOT NULL,
		updated_at INTEGER NOT NULL
	);
	CREATE INDEX IF NOT EXISTS precipitated_assets_ws_enabled ON precipitated_assets(workspace, enabled, updated_at DESC);`)
	return err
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

func computeAssetVerificationState(issueStatus, issueMetaRaw string) string {
	if strings.TrimSpace(issueMetaRaw) == "" {
		return "registered_unverified"
	}
	var meta IssueMeta
	if json.Unmarshal([]byte(issueMetaRaw), &meta) != nil {
		return "registered_unverified"
	}
	ev := strings.TrimSpace(meta.Evidence)
	evLower := strings.ToLower(ev)
	hasE3Proof := ev != "" && (strings.Contains(evLower, "e3") || strings.Contains(ev, "留出集") || strings.Contains(evLower, "holdout"))
	if hasE3Proof && (meta.FixCommit != "" || (issueStatus == "done" && meta.CloseReason == "completed")) {
		return "e3_verified"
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
	if !issueMatchesReviewState(srcMemo.Issue.ReviewState, "approved") {
		return WithEffect(errors.New("沉淀资产关联的源 Issue 尚未通过准入审批（需先准入为 approved）"), EffectNone)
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
	_, err = s.DB.ExecContext(ctx, `INSERT INTO precipitated_assets(
		id, workspace, tier, title, summary, call_template, terms, match_substrings, replaces_families, source_issue_id, enabled, created_at, updated_at
	) VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?)
	ON CONFLICT(id) DO UPDATE SET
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

func (s *Store) SetPrecipitatedAssetEnabled(ctx context.Context, p Principal, id string, enabled bool) (PrecipitatedAsset, error) {
	if !p.IsOwner() {
		return PrecipitatedAsset{}, WithEffect(ErrDenied, EffectNone)
	}
	if ctx == nil {
		ctx = context.Background()
	}
	id = strings.TrimSpace(id)
	enInt := 0
	if enabled {
		enInt = 1
	}
	res, err := s.DB.ExecContext(ctx, `UPDATE precipitated_assets SET enabled=?, updated_at=? WHERE id=?`, enInt, time.Now().UnixMilli(), id)
	if err != nil {
		return PrecipitatedAsset{}, err
	}
	aff, _ := res.RowsAffected()
	if aff == 0 {
		return PrecipitatedAsset{}, WithEffect(ErrNotFound, EffectNone)
	}
	_ = s.Audit(p.Name, "asset.toggle", id)
	return s.GetPrecipitatedAsset(ctx, p, id)
}

const precipitatedAssetJoinedCols = `pa.id, pa.workspace, pa.tier, pa.title, pa.summary, pa.call_template, pa.terms,
	pa.match_substrings, pa.replaces_families, pa.source_issue_id, pa.enabled, pa.created_at, pa.updated_at,
	COALESCE(m.seq, 0), COALESCE(m.status, ''), COALESCE(m.issue_meta, '')`

func scanPrecipitatedAsset(scanner interface{ Scan(...any) error }) (PrecipitatedAsset, error) {
	var a PrecipitatedAsset
	var matchRaw, repRaw, issueStatus, issueMetaRaw string
	var en int
	err := scanner.Scan(
		&a.ID, &a.Workspace, &a.Tier, &a.Title, &a.Summary, &a.CallTemplate, &a.Terms,
		&matchRaw, &repRaw, &a.SourceIssueID, &en, &a.CreatedAt, &a.UpdatedAt,
		&a.SourceIssueSeq, &issueStatus, &issueMetaRaw,
	)
	if err != nil {
		return PrecipitatedAsset{}, err
	}
	a.Enabled = en != 0
	a.VerificationState = computeAssetVerificationState(issueStatus, issueMetaRaw)
	_ = json.Unmarshal([]byte(matchRaw), &a.MatchSubstrings)
	_ = json.Unmarshal([]byte(repRaw), &a.ReplacesFamilies)
	return a, nil
}

func assetVisibleTo(eff Principal, a PrecipitatedAsset) bool {
	if eff.IsOwner() {
		return true
	}
	if !a.Enabled || !eff.AllowsNode("local") {
		return false
	}
	if a.Workspace == "" {
		return true
	}
	return eff.Workspace != "" && eff.Workspace == a.Workspace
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
	if !assetVisibleTo(eff, a) {
		return PrecipitatedAsset{}, WithEffect(ErrNotFound, EffectNone)
	}
	return a, nil
}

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
		conds = append(conds, "pa.enabled=1")
	}
	if after := strings.TrimSpace(f.AfterID); after != "" {
		conds = append(conds, "pa.id>?")
		args = append(args, after)
	}
	ws := strings.TrimSpace(f.Workspace)
	if !eff.IsOwner() {
		if eff.Workspace != "" {
			conds = append(conds, "(pa.workspace='' OR pa.workspace=?)")
			args = append(args, eff.Workspace)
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
		if assetVisibleTo(eff, a) {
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
