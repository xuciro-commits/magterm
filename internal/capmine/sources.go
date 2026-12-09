package capmine

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"magterm/internal/engine"
)

type observationSources struct {
	catalog      dbCatalogSnapshot
	assets       []TrackedAsset
	bindings     map[string]string
	mcpCount     *int
	mcpJobs      []rawMCPJobRow
	routeSummary *RouteMetricsSummary
	routeRows    []rawRouteTaskMetric
	unavailable  []string
}

// Missing tables are a legacy snapshot limitation, not a query failure.
func tableExists(ctx context.Context, tx *sql.Tx, name string) (bool, error) {
	var n int
	err := tx.QueryRowContext(ctx, "SELECT count(*) FROM sqlite_master WHERE type='table' AND name=?", name).Scan(&n)
	return n > 0, err
}
func loadObservationSources(ctx context.Context, tx *sql.Tx, opts ScanOptions) (observationSources, error) {
	out := observationSources{catalog: dbCatalogSnapshot{suppressed: map[string]string{}}, bindings: map[string]string{}}
	for _, source := range []struct {
		name string
		load func() error
	}{
		{"collab_task_bindings", func() error {
			rows, err := tx.QueryContext(ctx, "SELECT task_id, worker_id FROM collab_task_bindings WHERE worker_id <> ''")
			if err != nil {
				return err
			}
			defer rows.Close()
			for rows.Next() {
				var task, worker string
				if err := rows.Scan(&task, &worker); err != nil {
					return err
				}
				if task != "" && worker != "" {
					out.bindings[task] = worker
				}
			}
			return rows.Err()
		}},
		{"mcp_jobs", func() error {
			cnt, items, err := loadMCPJobsSource(ctx, tx, opts)
			if err != nil {
				return err
			}
			out.mcpCount = cnt
			out.mcpJobs = items
			return nil
		}},
		{"route_task_metrics", func() error {
			sum, rows, err := loadRouteTaskMetricsSource(ctx, tx, opts, out.bindings)
			if err != nil {
				return err
			}
			out.routeSummary = sum
			out.routeRows = rows
			return nil
		}},
		{"memos", func() error { return loadSuppressions(ctx, tx, opts.Workspace, out.catalog.suppressed) }},
	} {
		exists, err := tableExists(ctx, tx, source.name)
		if err != nil {
			return out, err
		}
		if !exists {
			out.unavailable = append(out.unavailable, source.name)
			continue
		}
		if err := source.load(); err != nil {
			return out, fmt.Errorf("read observation source %s: %w", source.name, err)
		}
	}
	out.assets = opts.KnownAssets
	if out.assets == nil {
		exists, err := tableExists(ctx, tx, "precipitated_assets")
		if err != nil {
			return out, err
		}
		if exists {
			assets, err := engine.ReadActivePrecipitatedAssets(ctx, tx, opts.Workspace)
			if err != nil {
				return out, fmt.Errorf("read observation source precipitated_assets: %w", err)
			}
			out.assets = make([]TrackedAsset, 0, len(assets))
			for _, a := range assets {
				out.assets = append(out.assets, TrackedAsset{
					ID: a.ID, Workspace: a.Workspace, Tier: a.Tier,
					MatchSubstrings: a.MatchSubstrings, ReplacesFamilies: a.ReplacesFamilies,
					RegisteredAtMs: a.CreatedAt,
				})
			}
		} else {
			out.unavailable = append(out.unavailable, "precipitated_assets")
		}
	}
	if opts.RepoRoot != "" {
		entries, err := os.ReadDir(filepath.Join(opts.RepoRoot, "scripts"))
		if errors.Is(err, os.ErrNotExist) {
			out.unavailable = append(out.unavailable, "repo_scripts")
		} else if err != nil {
			return out, err
		}
		for _, e := range entries {
			name := e.Name()
			if !e.IsDir() && (strings.HasSuffix(name, ".mjs") || strings.HasSuffix(name, ".sh")) && !strings.HasSuffix(name, ".test.mjs") {
				out.catalog.repoScripts = append(out.catalog.repoScripts, name)
			}
		}
	} else {
		out.unavailable = append(out.unavailable, "repo_scripts")
	}
	return out, nil
}
func loadSuppressions(ctx context.Context, tx *sql.Tx, workspace string, out map[string]string) error {
	q := "SELECT seq, issue_meta FROM memos WHERE issue_meta <> '{}'"
	var args []any
	if ws := strings.TrimSpace(workspace); ws != "" {
		q += " AND (workspace = '' OR workspace = ?)"
		args = append(args, ws)
	}
	rows, err := tx.QueryContext(ctx, q+" ORDER BY seq", args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var seq int64
		var raw string
		if err := rows.Scan(&seq, &raw); err != nil {
			return err
		}
		var meta struct {
			ReviewState          string `json:"review_state"`
			CandidateFingerprint string `json:"candidate_fingerprint"`
			CloseReason          string `json:"close_reason"`
		}
		if err := json.Unmarshal([]byte(raw), &meta); err != nil {
			return fmt.Errorf("decode issue #%d metadata: %w", seq, err)
		}
		if meta.CandidateFingerprint != "" && (meta.ReviewState == "rejected" || meta.ReviewState == "deferred" || meta.CloseReason == "not_planned" || meta.CloseReason == "duplicate") {
			out[meta.CandidateFingerprint] = fmt.Sprintf("#%d", seq)
		}
	}
	return rows.Err()
}
