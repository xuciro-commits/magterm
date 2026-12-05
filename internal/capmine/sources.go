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
)

type observationSources struct {
	catalog     dbCatalogSnapshot
	bindings    map[string]string
	mcpCount    *int
	unavailable []string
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
			q := "SELECT count(*) FROM mcp_jobs WHERE 1=1"
			var args []any
			if opts.SinceMs > 0 {
				q += " AND created >= ?"
				args = append(args, opts.SinceMs)
			}
			if opts.UntilMs > 0 {
				q += " AND created < ?"
				args = append(args, opts.UntilMs)
			}
			var n int
			if err := tx.QueryRowContext(ctx, q, args...).Scan(&n); err != nil {
				return err
			}
			out.mcpCount = &n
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
