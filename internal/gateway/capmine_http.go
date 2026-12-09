package gateway

import (
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"magterm/internal/capmine"
	"magterm/internal/engine"
)

type assetUpsertRequest struct {
	ID               string          `json:"id"`
	Workspace        string          `json:"workspace,omitempty"`
	Tier             string          `json:"tier"`
	Title            string          `json:"title"`
	Summary          string          `json:"summary,omitempty"`
	CallTemplate     string          `json:"call_template"`
	Terms            json.RawMessage `json:"terms,omitempty"`
	MatchSubstrings  []string        `json:"match_substrings,omitempty"`
	ReplacesFamilies []string        `json:"replaces_families,omitempty"`
	SourceIssueID    string          `json:"source_issue_id,omitempty"`
	Enabled          *bool           `json:"enabled,omitempty"`
}

func parseFlexibleTerms(raw json.RawMessage) (string, error) {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" || trimmed == "null" {
		return "", nil
	}
	var single string
	if err := json.Unmarshal(raw, &single); err == nil {
		return strings.TrimSpace(single), nil
	}
	var list []string
	if err := json.Unmarshal(raw, &list); err == nil {
		out := make([]string, 0, len(list))
		for _, v := range list {
			if s := strings.TrimSpace(v); s != "" {
				out = append(out, s)
			}
		}
		return strings.Join(out, " "), nil
	}
	return "", errors.New("terms 必须为字符串或字符串数组")
}

func resolveMiningRepoRoot(s *engine.Store, p engine.Principal, workspace string) (string, error) {
	if workspace != "" {
		ws, err := s.Workspace(p, workspace)
		if errors.Is(err, engine.ErrNotFound) {
			return "", nil
		}
		return ws.Root, err
	}
	if wss, err := s.Workspaces(p); err == nil {
		for _, ws := range wss {
			if st, sErr := os.Stat(filepath.Join(ws.Root, "scripts")); sErr == nil && st.IsDir() {
				return ws.Root, nil
			}
		}
	}
	if cwd, err := os.Getwd(); err == nil {
		if st, sErr := os.Stat(filepath.Join(cwd, "scripts")); sErr == nil && st.IsDir() {
			return cwd, nil
		}
	}
	return "", nil
}

func handleIssueMiningHTTP(s *engine.Store, w http.ResponseWriter, r *http.Request, p engine.Principal) {
	if !p.IsOwner() {
		fail(w, engine.ErrDenied)
		return
	}
	ctx := r.Context()
	if strings.HasSuffix(r.URL.Path, "/issues/mining") {
		if r.Method != http.MethodGet {
			fail(w, errors.New("unsupported method"))
			return
		}
		ws := strings.TrimSpace(r.URL.Query().Get("workspace"))
		assetsLimit, _ := strconv.Atoi(r.URL.Query().Get("assets_limit"))
		assetsAfterID := strings.TrimSpace(r.URL.Query().Get("assets_after_id"))

		repoRoot, err := resolveMiningRepoRoot(s, p, ws)
		if err != nil {
			fail(w, err)
			return
		}
		assetPage, err := s.ListPrecipitatedAssetsPage(ctx, p, engine.PrecipitatedAssetFilter{
			Workspace: ws,
			Limit:     assetsLimit,
			AfterID:   assetsAfterID,
		})
		if err != nil {
			fail(w, err)
			return
		}
		rep, err := capmine.Mine(ctx, capmine.ScanOptions{
			DBPath:    filepath.Join(s.Dir, "magterm.db"),
			RepoRoot:  repoRoot,
			Workspace: ws,
		})
		if err != nil {
			fail(w, err)
			return
		}
		respond(w, map[string]any{
			"workspace":       ws,
			"report":          rep,
			"assets":          assetPage.Items,
			"assets_has_more": assetPage.HasMore,
			"next_after_id":   assetPage.NextAfterID,
		}, nil)
		return
	}

	assetID := strings.TrimSpace(r.PathValue("asset"))
	switch r.Method {
	case http.MethodGet:
		ws := strings.TrimSpace(r.URL.Query().Get("workspace"))
		limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
		afterID := strings.TrimSpace(r.URL.Query().Get("after_id"))
		enabledOnly := r.URL.Query().Get("enabled_only") == "1"
		page, err := s.ListPrecipitatedAssetsPage(ctx, p, engine.PrecipitatedAssetFilter{
			Workspace:   ws,
			EnabledOnly: enabledOnly,
			Limit:       limit,
			AfterID:     afterID,
		})
		respond(w, map[string]any{
			"assets":        page.Items,
			"has_more":      page.HasMore,
			"next_after_id": page.NextAfterID,
		}, err)
	case http.MethodPost:
		var req assetUpsertRequest
		if err := decode(w, r, &req); err != nil {
			fail(w, err)
			return
		}
		terms, err := parseFlexibleTerms(req.Terms)
		if err != nil {
			fail(w, engine.WithEffect(err, engine.EffectNone))
			return
		}
		asset, err := s.UpsertPrecipitatedAsset(ctx, p, engine.PrecipitatedAssetInput{
			ID:               req.ID,
			Workspace:        req.Workspace,
			Tier:             req.Tier,
			Title:            req.Title,
			Summary:          req.Summary,
			CallTemplate:     req.CallTemplate,
			Terms:            terms,
			MatchSubstrings:  req.MatchSubstrings,
			ReplacesFamilies: req.ReplacesFamilies,
			SourceIssueID:    req.SourceIssueID,
			Enabled:          req.Enabled,
		})
		respond(w, map[string]any{"asset": asset}, err)
	case http.MethodPatch:
		if assetID == "" {
			fail(w, engine.ErrNotFound)
			return
		}
		var req engine.PrecipitatedAssetPatch
		if err := decode(w, r, &req); err != nil {
			fail(w, err)
			return
		}
		asset, err := s.PatchPrecipitatedAsset(ctx, p, assetID, req)
		respond(w, map[string]any{"asset": asset}, err)
	default:
		fail(w, errors.New("unsupported method"))
	}
}
