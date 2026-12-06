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

type PrecipitatedAsset struct {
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
	Enabled          bool     `json:"enabled"`
	CreatedAt        int64    `json:"created_at"`
	UpdatedAt        int64    `json:"updated_at"`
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
	srcIssue := strings.TrimSpace(in.SourceIssueID)
	if srcIssue != "" {
		resolved, rErr := s.resolveIssueID(ctx, srcIssue)
		if rErr != nil {
			return PrecipitatedAsset{}, rErr
		}
		srcIssue = resolved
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
		source_issue_id=CASE WHEN excluded.source_issue_id<>'' THEN excluded.source_issue_id ELSE precipitated_assets.source_issue_id END,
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

func scanPrecipitatedAsset(scanner interface{ Scan(...any) error }) (PrecipitatedAsset, error) {
	var a PrecipitatedAsset
	var matchRaw, repRaw string
	var en int
	err := scanner.Scan(
		&a.ID, &a.Workspace, &a.Tier, &a.Title, &a.Summary, &a.CallTemplate, &a.Terms,
		&matchRaw, &repRaw, &a.SourceIssueID, &en, &a.CreatedAt, &a.UpdatedAt,
	)
	if err != nil {
		return PrecipitatedAsset{}, err
	}
	a.Enabled = en != 0
	_ = json.Unmarshal([]byte(matchRaw), &a.MatchSubstrings)
	_ = json.Unmarshal([]byte(repRaw), &a.ReplacesFamilies)
	return a, nil
}

const precipitatedAssetCols = `id, workspace, tier, title, summary, call_template, terms, match_substrings, replaces_families, source_issue_id, enabled, created_at, updated_at`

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
	a, err := scanPrecipitatedAsset(s.DB.QueryRowContext(ctx, `SELECT `+precipitatedAssetCols+` FROM precipitated_assets WHERE id=?`, strings.TrimSpace(id)))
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

func (s *Store) ListPrecipitatedAssets(ctx context.Context, p Principal, workspace string, enabledOnly bool) ([]PrecipitatedAsset, error) {
	if s == nil || s.DB == nil {
		return nil, WithEffect(errors.New("store unavailable"), EffectNone)
	}
	if ctx == nil {
		ctx = context.Background()
	}
	eff, err := s.resolveMemoCaller(ctx, p)
	if err != nil {
		return nil, err
	}
	if !eff.IsOwner() {
		enabledOnly = true
		if !eff.AllowsNode("local") {
			return []PrecipitatedAsset{}, nil
		}
	}
	var conds []string
	var args []any
	if enabledOnly {
		conds = append(conds, "enabled=1")
	}
	ws := strings.TrimSpace(workspace)
	if !eff.IsOwner() {
		if eff.Workspace != "" {
			conds = append(conds, "(workspace='' OR workspace=?)")
			args = append(args, eff.Workspace)
		} else {
			conds = append(conds, "workspace=''")
		}
	} else if ws != "" {
		conds = append(conds, "(workspace='' OR workspace=?)")
		args = append(args, ws)
	}
	q := `SELECT ` + precipitatedAssetCols + ` FROM precipitated_assets`
	if len(conds) > 0 {
		q += " WHERE " + strings.Join(conds, " AND ")
	}
	q += " ORDER BY updated_at DESC, id ASC LIMIT 200"
	rows, err := s.DB.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []PrecipitatedAsset{}
	for rows.Next() {
		a, sErr := scanPrecipitatedAsset(rows)
		if sErr != nil {
			return nil, sErr
		}
		if assetVisibleTo(eff, a) {
			out = append(out, a)
		}
	}
	return out, rows.Err()
}
