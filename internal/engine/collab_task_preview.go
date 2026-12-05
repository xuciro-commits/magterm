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

const selfPreviewScanLimit = 256 << 10
const selfPreviewBytes = 2048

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

func (s *Store) selfTaskDetails(p Principal, worker string, ids []string, now int64) []SelfTaskDetail {
	out := make([]SelfTaskDetail, 0, min(15, len(ids)))
	for _, id := range ids[:min(15, len(ids))] {
		// Verify the durable binding again. Actor or cwd is not an identity.
		var bound string
		if e := s.DB.QueryRow("SELECT worker_id FROM collab_task_bindings WHERE task_id=?", id).Scan(&bound); e != nil || bound != worker {
			continue
		}
		j, e := s.Job(p, id)
		if e != nil || j.Actor != p.Name || j.Persistent {
			continue
		}
		elapsed := now - j.Created
		if !j.Active() {
			elapsed = j.Updated - j.Created
		}
		d := SelfTaskDetail{ID: id, Cwd: j.Cwd, ElapsedMS: max(0, elapsed), State: j.State, ExitCode: j.ExitCode, TailState: "unavailable"}
		cmd := j.Spec.Command
		if cmd == "" {
			cmd = strings.Join(j.Spec.Argv, " ")
		}
		// Commands can contain credentials embedded in escaped shell literals.
		// Do not render argument previews for obvious credential-bearing commands.
		lower := strings.ToLower(cmd)
		sensitive := false
		for _, marker := range []string{"bearer", "token", "password", "secret", "private key", "api_key", "api-key", "apikey", "authorization", "cookie", "mt_", "ghp_", "github_pat_", "sk-"} {
			if strings.Contains(lower, marker) {
				sensitive = true
				break
			}
		}
		if sensitive {
			d.Command = "[sensitive command omitted]"
		} else if c, ok := selfPreviewText(cmd, 120); ok {
			d.Command = strings.Join(strings.Fields(c), " ")
		}
		d.Tail, d.TailState = s.selfTaskTail(p, id)
		out = append(out, d)
	}
	return out
}

func (s *Store) selfTaskTail(p Principal, id string) ([]string, string) {
	// Recheck authorization before reading any bytes, including after revocation.
	if _, e := s.Job(p, id); e != nil {
		return nil, "unavailable"
	}
	path := s.FrameLogPath(id)
	var sl StreamSlice
	if _, e := os.Stat(path); e == nil {
		var er error
		sl, er = readFramedFileBounded(path, -1, selfPreviewBytes, "all", selfPreviewScanLimit)
		if errors.Is(er, errPreviewScanLimit) {
			return nil, "large_log_use_io"
		}
		if er != nil {
			return nil, "unavailable"
		}
	} else if errors.Is(e, os.ErrNotExist) {
		// Legacy logs have direct byte offsets and no frame-scan cost.
		f, er := os.Open(s.LegacyLogPath(id))
		if errors.Is(er, os.ErrNotExist) {
			return nil, "empty"
		}
		if er != nil {
			return nil, "unavailable"
		}
		defer f.Close()
		st, er := f.Stat()
		if er != nil {
			return nil, "unavailable"
		}
		sl.Cursor = max(0, st.Size()-selfPreviewBytes)
		sl.TotalSize = st.Size()
		b := make([]byte, st.Size()-sl.Cursor)
		n, _ := f.ReadAt(b, sl.Cursor)
		sl.Merged = b[:n]
		sl.NextCursor = sl.Cursor + int64(n)
	} else {
		return nil, "unavailable"
	}
	if sl.More || len(sl.Merged) > selfPreviewBytes {
		return nil, "large_frame_use_io"
	}
	if len(sl.Merged) == 0 {
		return nil, "empty"
	}
	// Discard a clipped first line before UTF-8 validation (legacy byte offsets
	// can land inside a multibyte code point).
	if sl.Cursor > 0 {
		if i := bytes.IndexByte(sl.Merged, '\n'); i >= 0 {
			sl.Merged = sl.Merged[i+1:]
		} else {
			return nil, "partial"
		}
	}
	if bytes.IndexByte(sl.Merged, 0) >= 0 || !utf8.Valid(sl.Merged) {
		return nil, "binary_use_io"
	}
	// A clipped prefix cannot be represented as a complete line. Known
	// credential patterns are scrubbed, not a guarantee of secret detection.
	text, ok := selfPreviewText(string(sl.Merged), selfPreviewBytes)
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
	state := "available"
	if sl.Cursor > 0 || sl.More {
		state = "partial"
	}
	if len(result) == 0 {
		state = "empty"
	}
	return result, state
}
