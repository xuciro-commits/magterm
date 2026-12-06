package engine

import (
	"bytes"
	"errors"
	"os"
	"strings"
	"unicode"
	"unicode/utf8"
)

// Explicit, bounded projection of tasks already selected by Self-Context.
// The ordinary jobs and self paths never read output for this purpose.
type SelfTaskDetail struct {
	ID        string   `json:"id"`
	Cwd       string   `json:"cwd,omitempty"`
	Command   string   `json:"command_preview,omitempty"`
	ElapsedMS int64    `json:"elapsed_ms"`
	State     string   `json:"state"`
	ExitCode  *int     `json:"exit_code,omitempty"`
	Tail      []string `json:"tail,omitempty"`
	TailState string   `json:"tail_state"`
}

const (
	selfPreviewScanLimit = 256 << 10
	selfPreviewBytes     = 2048
	maxSelfTaskDetails   = 15
)

var sensitiveCommandMarkers = []string{
	"bearer", "token", "password", "secret", "private key",
	"api_key", "api-key", "apikey", "authorization", "cookie",
	"mt_", "ghp_", "github_pat_", "sk-",
}

func selfPreviewText(raw string, limit int) (string, bool) {
	if !utf8.ValidString(raw) || strings.ContainsRune(raw, 0) {
		return "", false
	}
	raw = strings.Map(func(r rune) rune {
		if r == '\n' || r == '\t' {
			return r
		}
		if unicode.IsControl(r) || unicode.Is(unicode.Cf, r) {
			return -1
		}
		return r
	}, raw)
	clean, _, e := scrubAXUserText(raw, limit)
	return clean, e == nil
}

func projectCommandPreview(spec Spec) string {
	cmd := spec.Command
	if cmd == "" {
		cmd = strings.Join(spec.Argv, " ")
	}
	lower := strings.ToLower(cmd)
	for _, marker := range sensitiveCommandMarkers {
		if strings.Contains(lower, marker) {
			return "[sensitive command omitted]"
		}
	}
	if c, ok := selfPreviewText(cmd, 120); ok {
		return strings.Join(strings.Fields(c), " ")
	}
	return ""
}

// selfTaskDetails loads durable bindings and authorized job rows in a single
// batched JOIN (eliminating N+1 queries) while re-verifying fresh grants before
// reading any log bytes.
func (s *Store) selfTaskDetails(p Principal, worker string, ids []string, now int64) []SelfTaskDetail {
	if s == nil || s.DB == nil || worker == "" || len(ids) == 0 {
		return nil
	}
	fresh, err := s.CurrentPrincipal(p)
	if err != nil {
		return nil
	}
	capped := ids[:min(maxSelfTaskDetails, len(ids))]
	validIDs := make([]string, 0, len(capped))
	seen := map[string]bool{}
	for _, id := range capped {
		if validJob.MatchString(id) && !seen[id] {
			seen[id] = true
			validIDs = append(validIDs, id)
		}
	}
	if len(validIDs) == 0 {
		return nil
	}

	placeholders := strings.TrimSuffix(strings.Repeat("?,", len(validIDs)), ",")
	args := make([]any, 0, len(validIDs)+1)
	args = append(args, worker)
	for _, id := range validIDs {
		args = append(args, id)
	}
	rows, err := s.DB.Query(
		`SELECT j.id,j.node,j.request_id,j.actor,j.spec,j.mode,j.persistent,j.pid,j.cwd,j.state,j.exit_code,j.last_exit,j.cmd_seq,j.signal,j.cols,j.rows,j.error,j.created,j.updated,j.cancel_requested,j.truncated,j.effect
		 FROM collab_task_bindings b JOIN jobs j ON j.id = b.task_id
		 WHERE b.worker_id = ? AND b.task_id IN (`+placeholders+`)`,
		args...,
	)
	if err != nil {
		return nil
	}
	byID := make(map[string]Job, len(validIDs))
	for rows.Next() {
		j, sErr := scanJob(rows)
		if sErr != nil {
			continue
		}
		if j.Actor != fresh.Name || j.Persistent || !fresh.AllowsNode(j.Node) {
			continue
		}
		if fresh.Delegated && !fresh.OwnsTask(j.Actor, j.Node) {
			continue
		}
		if !fresh.AllowsProcessTask(j.Actor, j.Node, j.Spec.Workspace) {
			continue
		}
		byID[j.ID] = j
	}
	_ = rows.Close()

	out := make([]SelfTaskDetail, 0, len(byID))
	for _, id := range capped {
		j, ok := byID[id]
		if !ok {
			continue
		}
		delete(byID, id) // emit at most once in caller's requested order
		elapsed := now - j.Created
		if !j.Active() {
			elapsed = j.Updated - j.Created
		}
		d := SelfTaskDetail{
			ID:        j.ID,
			Cwd:       j.Cwd,
			Command:   projectCommandPreview(j.Spec),
			ElapsedMS: max(0, elapsed),
			State:     j.State,
			ExitCode:  j.ExitCode,
			TailState: "unavailable",
		}
		// Recheck live revocation right before file I/O.
		if live, lErr := s.CurrentPrincipal(fresh); lErr == nil && live.AllowsNode(j.Node) && live.AllowsProcessTask(j.Actor, j.Node, j.Spec.Workspace) {
			sl, ioState := readTaskTailSlice(s.FrameLogPath(j.ID), s.LegacyLogPath(j.ID))
			if ioState != "" {
				d.TailState = ioState
			} else {
				d.Tail, d.TailState = projectTaskTailLines(sl)
			}
		}
		out = append(out, d)
	}
	return out
}

func (s *Store) selfTaskTail(p Principal, id string) ([]string, string) {
	if _, e := s.Job(p, id); e != nil {
		return nil, "unavailable"
	}
	sl, ioState := readTaskTailSlice(s.FrameLogPath(id), s.LegacyLogPath(id))
	if ioState != "" {
		return nil, ioState
	}
	return projectTaskTailLines(sl)
}

// readTaskTailSlice performs bounded file I/O only, returning a non-empty state
// string when I/O short-circuits before text projection.
func readTaskTailSlice(framePath, legacyPath string) (StreamSlice, string) {
	if _, e := os.Stat(framePath); e == nil {
		sl, er := readFramedFileBounded(framePath, -1, selfPreviewBytes, "all", selfPreviewScanLimit)
		if errors.Is(er, errPreviewScanLimit) {
			return StreamSlice{}, "large_log_use_io"
		}
		if er != nil {
			return StreamSlice{}, "unavailable"
		}
		return sl, ""
	} else if !errors.Is(e, os.ErrNotExist) {
		return StreamSlice{}, "unavailable"
	}

	f, er := os.Open(legacyPath)
	if errors.Is(er, os.ErrNotExist) {
		return StreamSlice{}, "empty"
	}
	if er != nil {
		return StreamSlice{}, "unavailable"
	}
	defer f.Close()
	st, er := f.Stat()
	if er != nil {
		return StreamSlice{}, "unavailable"
	}
	var sl StreamSlice
	sl.Cursor = max(0, st.Size()-selfPreviewBytes)
	sl.TotalSize = st.Size()
	b := make([]byte, st.Size()-sl.Cursor)
	n, _ := f.ReadAt(b, sl.Cursor)
	sl.Merged = b[:n]
	sl.NextCursor = sl.Cursor + int64(n)
	return sl, ""
}

// projectTaskTailLines is a pure deterministic projection over bounded bytes:
// strips clipped prefix -> checks binary/UTF-8 -> scrubs secrets -> extracts last 3 lines.
func projectTaskTailLines(sl StreamSlice) ([]string, string) {
	if sl.More || len(sl.Merged) > selfPreviewBytes {
		return nil, "large_frame_use_io"
	}
	if len(sl.Merged) == 0 {
		return nil, "empty"
	}
	raw := sl.Merged
	if sl.Cursor > 0 {
		if i := bytes.IndexByte(raw, '\n'); i >= 0 {
			raw = raw[i+1:]
		} else {
			return nil, "partial"
		}
	}
	if bytes.IndexByte(raw, 0) >= 0 || !utf8.Valid(raw) {
		return nil, "binary_use_io"
	}
	text, ok := selfPreviewText(string(raw), selfPreviewBytes)
	if !ok {
		return nil, "sensitive_use_io"
	}
	lines := strings.Split(text, "\n")
	result := make([]string, 0, 3)
	for i := len(lines) - 1; i >= 0 && len(result) < 3; i-- {
		l := strings.TrimSpace(lines[i])
		if l == "" {
			continue
		}
		r := []rune(l)
		if len(r) > 160 {
			l = string(r[:160]) + "…"
		}
		result = append(result, l)
	}
	for i, j := 0, len(result)-1; i < j; i, j = i+1, j-1 {
		result[i], result[j] = result[j], result[i]
	}
	if len(result) == 0 {
		return nil, "empty"
	}
	if sl.Cursor > 0 || sl.More {
		return result, "partial"
	}
	return result, "available"
}
