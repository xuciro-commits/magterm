package engine

import (
	"encoding/json"
	"strings"
)

// WorkerCallView is the bounded, display-only projection of one call attributed
// to a worker. Request fields come from the RouteTrace whitelist (env, stdin and
// arguments stay redacted there); the response is a short preview.
type WorkerCallView struct {
	ID                uint64 `json:"id"`
	Tool              string `json:"tool"`
	Capability        string `json:"capability,omitempty"`
	Operation         string `json:"operation,omitempty"`
	Node              string `json:"node,omitempty"`
	Phase             string `json:"phase"`
	Started           int64  `json:"started"`
	Ended             int64  `json:"ended,omitempty"`
	ExitCode          *int   `json:"exit_code,omitempty"`
	ReturnState       string `json:"return_state,omitempty"`
	ErrClass          string `json:"err_class,omitempty"`
	Task              string `json:"task,omitempty"`
	Command           string `json:"command,omitempty"`
	Cwd               string `json:"cwd,omitempty"`
	Response          string `json:"response,omitempty"`
	ResponseTruncated bool   `json:"response_truncated,omitempty"`
}

const workerCallResponseBudget = 4000

func requestString(req map[string]json.RawMessage, key string) string {
	raw, ok := req[key]
	if !ok {
		return ""
	}
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return s
	}
	return ""
}

func workerCallView(r RouteCall) WorkerCallView {
	d := r.Detail()
	v := WorkerCallView{
		ID: r.ID, Tool: r.Tool, Capability: r.capability, Operation: r.operation, Node: r.Node,
		Phase: r.Phase, Started: r.Started, Ended: r.Ended, ExitCode: r.ExitCode,
		ReturnState: r.ReturnState, ErrClass: r.errClass,
		Task:    requestString(d.Request, "task"),
		Command: requestString(d.Request, "command"),
		Cwd:     requestString(d.Request, "cwd"),
	}
	if v.Command == "" {
		var argv []string
		if raw, ok := d.Request["argv"]; ok && json.Unmarshal(raw, &argv) == nil {
			v.Command = strings.Join(argv, " ")
		}
	}
	v.Response, v.ResponseTruncated = tracePreview(d.Response, workerCallResponseBudget)
	v.ResponseTruncated = v.ResponseTruncated || d.ResponseTruncated
	return v
}

// WorkerCalls lists recent calls attributed to one worker, newest first. Only
// calls bound by BindAXScope are matched, so unattributed calls never appear.
func (s *Store) WorkerCalls(viewer Principal, workerID string, limit int) ([]WorkerCallView, error) {
	if !viewer.Admin {
		return nil, ErrDenied
	}
	workerID = strings.TrimSpace(workerID)
	if workerID == "" {
		return nil, ErrNotFound
	}
	s.Collab.mu.Lock()
	s.Collab.initLocked()
	w, ok := s.Collab.workers[workerID]
	actor := ""
	if ok {
		actor = w.Actor
	}
	s.Collab.mu.Unlock()
	if !ok {
		return nil, ErrNotFound
	}
	if limit <= 0 || limit > 50 {
		limit = 20
	}
	rows := s.Routes.SnapshotWorker(actor, workerID)
	out := make([]WorkerCallView, 0, min(limit, len(rows)))
	for i := len(rows) - 1; i >= 0 && len(out) < limit; i-- {
		out = append(out, workerCallView(rows[i]))
	}
	return out, nil
}
