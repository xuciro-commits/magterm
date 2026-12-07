package engine

import (
	"database/sql"
	"encoding/json"
	"errors"
	"sort"
	"strconv"
	"strings"
	"time"
)

const (
	workerCallStreamBudget = 16384
	workerCallTextLimit    = 8192
	workerCallMoreBudget   = 32768
)

// WorkerCallCard is the per-worker command/invocation card projection aligned
// with Desktop Command Cards: parameter-only header fields, input command, and
// separated stdout / stderr streams (including in-progress calls).
type WorkerCallCard struct {
	Key        string `json:"key"`
	ID         string `json:"id,omitempty"`
	CallID     uint64 `json:"call_id,omitempty"`
	Node       string `json:"node"`
	Tool       string `json:"tool,omitempty"`
	Capability string `json:"capability,omitempty"`
	Operation  string `json:"operation,omitempty"`
	Task       string `json:"task,omitempty"`
	Done       string `json:"done,omitempty"`
	Cwd        string `json:"cwd,omitempty"`
	TimeoutS   *int64 `json:"timeout_s,omitempty"`
	YieldMs    *int64 `json:"yield_ms,omitempty"`
	Command    string `json:"command,omitempty"`
	State      string `json:"state"`
	Active     bool   `json:"active"`
	ExitCode   *int   `json:"exit_code,omitempty"`
	Started    int64  `json:"started"`
	Ended      int64  `json:"ended,omitempty"`
	DurationMs int64  `json:"duration_ms"`
	Stdout     string `json:"stdout,omitempty"`
	Stderr     string `json:"stderr,omitempty"`
	NextCursor int64  `json:"next_cursor,omitempty"`
	More       bool   `json:"more,omitempty"`
	Truncated  bool   `json:"truncated,omitempty"`
}

type WorkerCallOutputChunk struct {
	Stdout     string `json:"stdout"`
	Stderr     string `json:"stderr"`
	NextCursor int64  `json:"next_cursor"`
	More       bool   `json:"more"`
	State      string `json:"state"`
	Active     bool   `json:"active"`
	ExitCode   *int   `json:"exit_code,omitempty"`
}

func normCallNode(node string) string {
	node = strings.TrimSpace(node)
	if node == "" {
		return "local"
	}
	return node
}

func reqStringField(req map[string]json.RawMessage, key string) string {
	raw, ok := req[key]
	if !ok {
		return ""
	}
	var s string
	if json.Unmarshal(raw, &s) != nil || s == "[无效类型，未记录]" || s == "[内容过长，未保留]" || s == "[未记录]" {
		return ""
	}
	return s
}

func reqIntField(req map[string]json.RawMessage, key string) *int64 {
	raw, ok := req[key]
	if !ok {
		return nil
	}
	var n int64
	if json.Unmarshal(raw, &n) != nil || n <= 0 {
		return nil
	}
	return &n
}

func commandFromRoute(r RouteCall, d RouteDetail) string {
	if cmd := reqStringField(d.Request, "command"); cmd != "" {
		return cmd
	}
	var argv []string
	if raw, ok := d.Request["argv"]; ok && json.Unmarshal(raw, &argv) == nil && len(argv) > 0 {
		return strings.Join(argv, " ")
	}
	capName := r.capability
	if capName == "" {
		capName = reqStringField(d.Request, "capability")
	}
	opName := r.operation
	if opName == "" {
		opName = reqStringField(d.Request, "operation")
	}
	if capName != "" {
		if opName != "" {
			return capName + " / " + opName
		}
		return capName
	}
	act := reqStringField(d.Request, "action")
	if act != "" && r.Tool != "" {
		return r.Tool + " · " + act
	}
	return r.Tool
}

func stripPiggybackBanners(raw string, keepCollab bool) string {
	if raw == "" {
		return ""
	}
	var lines []string
	inMail := false
	for _, line := range strings.Split(raw, "\n") {
		if !keepCollab {
			if strings.HasPrefix(line, "[magterm.mail ") {
				inMail = true
				continue
			}
			if inMail {
				if strings.HasPrefix(line, "[/magterm.mail]") {
					inMail = false
				}
				continue
			}
		}
		if strings.HasPrefix(line, "[magterm.radar]") || strings.HasPrefix(line, "[magterm.control]") || strings.HasPrefix(line, "[magterm.interaction]") {
			continue
		}
		lines = append(lines, line)
	}
	return strings.TrimRight(strings.Join(lines, "\n"), "\n")
}

func isProcessHeaderLine(line string) bool {
	return strings.HasPrefix(line, "exit=") ||
		strings.HasPrefix(line, "state=running ") ||
		strings.HasPrefix(line, "state=starting ") ||
		strings.HasPrefix(line, "session=")
}

func splitTraceResponseStreams(r RouteCall, d RouteDetail) (stdout, stderr string, truncated bool) {
	raw := stripPiggybackBanners(d.Response, r.capability == "collab")
	if raw == "" {
		return "", "", d.ResponseTruncated
	}
	isProc := (r.Tool == "exec" && r.capability == "") || r.Tool == "session" || r.Tool == "io"
	if isProc {
		first, rest, hasNL := strings.Cut(raw, "\n")
		if isProcessHeaderLine(first) {
			if !hasNL {
				return "", "", d.ResponseTruncated
			}
			raw = rest
		}
		if strings.HasPrefix(raw, "[stderr]\n") {
			errOut, tr := tracePreview(strings.TrimPrefix(raw, "[stderr]\n"), workerCallTextLimit)
			return "", errOut, d.ResponseTruncated || tr
		}
		if idx := strings.Index(raw, "\n[stderr]\n"); idx >= 0 {
			stdOut, tr1 := tracePreview(raw[:idx], workerCallTextLimit)
			errOut, tr2 := tracePreview(raw[idx+len("\n[stderr]\n"):], workerCallTextLimit)
			return stdOut, errOut, d.ResponseTruncated || tr1 || tr2
		}
		if r.Phase == "failed" && r.ExitCode == nil {
			errOut, tr := tracePreview(raw, workerCallTextLimit)
			return "", errOut, d.ResponseTruncated || tr
		}
		stdOut, tr := tracePreview(raw, workerCallTextLimit)
		return stdOut, "", d.ResponseTruncated || tr
	}
	if r.Phase == "failed" {
		errOut, tr := tracePreview(raw, workerCallTextLimit)
		return "", errOut, d.ResponseTruncated || tr
	}
	stdOut, tr := tracePreview(raw, workerCallTextLimit)
	return stdOut, "", d.ResponseTruncated || tr
}

func (s *Store) resolveWorkerActor(workerID string) (string, bool) {
	s.Collab.mu.Lock()
	s.Collab.initLocked()
	if w, ok := s.Collab.workers[workerID]; ok && w != nil && w.DismissedAt == 0 {
		actor := w.Actor
		s.Collab.mu.Unlock()
		return actor, actor != ""
	}
	s.Collab.mu.Unlock()
	if s.DB == nil {
		return "", false
	}
	var actor string
	if err := s.DB.QueryRow(`SELECT actor FROM collab_workers WHERE id=? AND dismissed_at=0`, workerID).Scan(&actor); err == nil && actor != "" {
		return actor, true
	}
	return "", false
}

// WorkerCalls returns recent command/invocation cards attributed strictly to one
// worker, combining durable SQLite task bindings (jobs + mcp_jobs, surviving
// gateway restarts) with live RouteTrace records (including in-progress calls).
func (s *Store) WorkerCalls(viewer Principal, workerID string, limit int) ([]WorkerCallCard, error) {
	if !viewer.Admin {
		return nil, ErrDenied
	}
	workerID = strings.TrimSpace(workerID)
	if workerID == "" {
		return nil, ErrNotFound
	}
	actor, ok := s.resolveWorkerActor(workerID)
	if !ok {
		return nil, ErrNotFound
	}
	if limit <= 0 || limit > 50 {
		limit = 30
	}

	type cardEntry struct {
		card     WorkerCallCard
		localJob *Job
	}
	byKey := make(map[string]*cardEntry, limit*2)
	dbLimit := limit * 2

	// 1. Durable bound process jobs in SQLite (survives daemon reload/upgrade).
	if s.DB != nil {
		rows, err := s.DB.Query(
			`SELECT j.`+strings.ReplaceAll(jobCols, ",", ",j.")+`,b.task_title,b.done_criteria,b.yield_ms
			 FROM collab_task_bindings b JOIN jobs j ON j.id = b.task_id
			 WHERE b.worker_id = ? AND j.actor = ?
			 ORDER BY (j.persistent = 0 AND j.state IN ('starting','running','waiting_for_human')) DESC, j.created DESC, j.id DESC
			 LIMIT ?`,
			workerID, actor, dbLimit,
		)
		if err == nil {
			for rows.Next() {
				var j Job
				var rawSpec, taskTitle, doneCriteria string
				var code, lastExit sql.NullInt64
				var yieldMs int64
				sErr := rows.Scan(
					&j.ID, &j.Node, &j.RequestID, &j.Actor, &rawSpec, &j.Mode, &j.Persistent, &j.PID, &j.Cwd,
					&j.State, &code, &lastExit, &j.CmdSeq, &j.Signal, &j.Cols, &j.Rows,
					&j.Error, &j.Created, &j.Updated, &j.CancelRequested, &j.Truncated, &j.Effect,
					&taskTitle, &doneCriteria, &yieldMs,
				)
				if sErr != nil {
					continue
				}
				_ = json.Unmarshal([]byte(rawSpec), &j.Spec)
				if taskTitle == "" {
					taskTitle = strings.TrimSpace(j.Spec.Label)
				}
				if code.Valid {
					n := int(code.Int64)
					j.ExitCode = &n
				}
				if lastExit.Valid {
					n := int(lastExit.Int64)
					j.LastExit = &n
				}
				node := normCallNode(j.Node)
				key := "job:" + node + ":" + j.ID
				cmd := j.Spec.Command
				if cmd == "" && len(j.Spec.Argv) > 0 {
					cmd = strings.Join(j.Spec.Argv, " ")
				}
				if cmd == "" && j.Persistent {
					cmd = j.Spec.InitialCommand
				}
				cmd, _ = tracePreview(cmd, workerCallTextLimit)

				active := !j.Persistent && j.Active()
				state := j.State
				if j.Persistent && j.Active() {
					state = "succeeded"
				}
				exitPtr := j.ExitCode
				if exitPtr == nil && j.Persistent && j.LastExit != nil {
					exitPtr = j.LastExit
				}
				var timeoutPtr, yieldPtr *int64
				if j.Spec.TimeoutS > 0 && !j.Spec.NoTimeout {
					ts := int64(j.Spec.TimeoutS)
					timeoutPtr = &ts
				}
				if yieldMs > 0 {
					ym := yieldMs
					yieldPtr = &ym
				}
				ended := int64(0)
				if !active {
					ended = j.Updated
				}
				tool := "exec"
				if j.Persistent {
					tool = "session"
				}
				jc := j
				byKey[key] = &cardEntry{
					card: WorkerCallCard{
						Key:      key,
						ID:       j.ID,
						Node:     node,
						Tool:     tool,
						Task:     taskTitle,
						Done:     doneCriteria,
						Cwd:      j.Cwd,
						TimeoutS: timeoutPtr,
						YieldMs:  yieldPtr,
						Command:  cmd,
						State:    state,
						Active:   active,
						ExitCode: exitPtr,
						Started:  j.Created,
						Ended:    ended,
					},
					localJob: &jc,
				}
			}
			_ = rows.Close()
		}

		// 2. Durable bound RPC/MCP jobs (cua-driver, human/ask, etc.).
		mRows, mErr := s.DB.Query(
			`SELECT m.id,m.actor,m.node,m.capability,m.operation,m.state,m.created,m.updated,m.result,m.error,b.task_title,b.done_criteria,b.yield_ms
			 FROM collab_task_bindings b JOIN mcp_jobs m ON m.id = b.task_id
			 WHERE b.worker_id = ? AND m.actor = ?
			 ORDER BY (m.state IN ('running','waiting_for_human')) DESC, m.created DESC, m.id DESC
			 LIMIT ?`,
			workerID, actor, dbLimit,
		)
		if mErr == nil {
			for mRows.Next() {
				var id, mActor, mNode, capName, opName, state, errText, taskTitle, doneCriteria string
				var created, updated, yieldMs int64
				var result []byte
				if mRows.Scan(&id, &mActor, &mNode, &capName, &opName, &state, &created, &updated, &result, &errText, &taskTitle, &doneCriteria, &yieldMs) != nil {
					continue
				}
				node := normCallNode(mNode)
				key := "job:" + node + ":" + id
				active := state == "running" || state == StateWaitingForHuman
				ended := int64(0)
				if !active {
					ended = updated
				}
				cmd := capName
				if opName != "" {
					cmd = capName + " / " + opName
				}
				var yieldPtr *int64
				if yieldMs > 0 {
					ym := yieldMs
					yieldPtr = &ym
				}
				stdOut, tr1 := tracePreview(string(result), workerCallTextLimit)
				stdErr, tr2 := tracePreview(errText, workerCallTextLimit)
				byKey[key] = &cardEntry{
					card: WorkerCallCard{
						Key:        key,
						ID:         id,
						Node:       node,
						Tool:       "exec",
						Capability: capName,
						Operation:  opName,
						Task:       taskTitle,
						Done:       doneCriteria,
						YieldMs:    yieldPtr,
						Command:    cmd,
						State:      state,
						Active:     active,
						Started:    created,
						Ended:      ended,
						Stdout:     stdOut,
						Stderr:     stdErr,
						Truncated:  tr1 || tr2,
					},
				}
			}
			_ = mRows.Close()
		}
	}

	// 3. Merge live RouteTrace calls (surfaces in-progress calls & non-job calls,
	// and folds exec + io continuations on the same task handle into one card).
	traceRows := s.Routes.SnapshotWorker(actor, workerID)
	for _, r := range traceRows {
		d := r.Detail()
		node := normCallNode(r.Node)
		key := "call:" + strconv.FormatUint(r.ID, 10)
		isSessionCmd := r.Tool == "session" && reqStringField(d.Request, "action") == "exec"
		if r.Handle != "" && !isSessionCmd {
			key = "job:" + node + ":" + r.Handle
		}
		entry, exists := byKey[key]
		if !exists {
			entry = &cardEntry{
				card: WorkerCallCard{
					Key:        key,
					ID:         r.Handle,
					CallID:     r.ID,
					Node:       node,
					Tool:       r.Tool,
					Capability: r.capability,
					Operation:  r.operation,
					Started:    r.Started,
				},
			}
			byKey[key] = entry
		}
		c := &entry.card
		if r.ID > c.CallID {
			c.CallID = r.ID
		}
		if r.Started > 0 && (c.Started == 0 || r.Started < c.Started) {
			c.Started = r.Started
		}
		if c.Tool == "" {
			c.Tool = r.Tool
		}
		if c.Capability == "" {
			c.Capability = r.capability
			if c.Capability == "" {
				c.Capability = reqStringField(d.Request, "capability")
			}
		}
		if c.Operation == "" {
			c.Operation = r.operation
			if c.Operation == "" {
				c.Operation = reqStringField(d.Request, "operation")
			}
		}
		if c.Task == "" {
			c.Task = reqStringField(d.Request, "task")
		}
		if c.Done == "" {
			c.Done = reqStringField(d.Request, "done")
		}
		if c.Cwd == "" {
			c.Cwd = reqStringField(d.Request, "cwd")
		}
		if c.TimeoutS == nil {
			c.TimeoutS = reqIntField(d.Request, "timeout_s")
		}
		if c.YieldMs == nil {
			if ym := reqIntField(d.Request, "yield_ms"); ym != nil {
				c.YieldMs = ym
			} else {
				c.YieldMs = reqIntField(d.Request, "wait_ms")
			}
		}
		if c.Command == "" {
			cmd, _ := tracePreview(commandFromRoute(r, d), workerCallTextLimit)
			c.Command = cmd
		}

		if r.Ended == 0 {
			// Call is actively executing right now!
			c.Active = true
			if c.State == "" || c.State == "returned" || c.State == "succeeded" {
				c.State = "running"
			}
			c.Ended = 0
		} else if entry.localJob == nil {
			if r.Ended > c.Ended && !c.Active {
				c.Ended = r.Ended
			}
			if r.ExitCode != nil {
				v := *r.ExitCode
				c.ExitCode = &v
			}
			switch {
			case r.ReturnState == "starting" || r.ReturnState == "running" || r.ReturnState == StateWaitingForHuman:
				c.State = r.ReturnState
				c.Active = true
				c.Ended = 0
			case r.Phase == "failed" || r.ReturnState == "failed":
				c.State = "failed"
				c.Active = false
			case r.ExitCode != nil && *r.ExitCode != 0:
				c.State = "failed"
				c.Active = false
			case r.ExitCode != nil && *r.ExitCode == 0:
				c.State = "succeeded"
				c.Active = false
			default:
				if r.ReturnState != "" {
					c.State = r.ReturnState
				} else if c.State == "" {
					c.State = "returned"
				}
				c.Active = false
			}
			outStr, errStr, trunc := splitTraceResponseStreams(r, d)
			if outStr != "" {
				c.Stdout = outStr
			}
			if errStr != "" {
				c.Stderr = errStr
			}
			if trunc {
				c.Truncated = true
			}
		}
	}

	entries := make([]*cardEntry, 0, len(byKey))
	for _, e := range byKey {
		entries = append(entries, e)
	}
	sort.Slice(entries, func(i, j int) bool {
		a, b := entries[i].card, entries[j].card
		if a.Active != b.Active {
			return a.Active
		}
		ta := max(a.Ended, a.Started)
		tb := max(b.Ended, b.Started)
		if ta != tb {
			return ta > tb
		}
		if a.CallID != b.CallID {
			return a.CallID > b.CallID
		}
		return a.Key > b.Key
	})
	if len(entries) > limit {
		entries = entries[:limit]
	}

	now := time.Now().UnixMilli()
	out := make([]WorkerCallCard, 0, len(entries))
	for _, e := range entries {
		c := e.card
		if e.localJob != nil {
			j := *e.localJob
			if _, sl, err := s.ReadJobStream(Admin, j.ID, 0, workerCallStreamBudget, "all"); err == nil {
				if j.Mode == "pty" {
					sOut, tr := tracePreview(string(sl.Merged), workerCallTextLimit)
					c.Stdout = sOut
					c.Stderr = ""
					c.Truncated = c.Truncated || tr || sl.More || j.Truncated
				} else {
					sOut, tr1 := tracePreview(string(sl.Stdout), workerCallTextLimit)
					sErr, tr2 := tracePreview(string(sl.Stderr), workerCallTextLimit)
					c.Stdout = sOut
					c.Stderr = sErr
					if c.Stderr == "" && j.Error != "" {
						c.Stderr = j.Error
					}
					c.Truncated = c.Truncated || tr1 || tr2 || sl.More || j.Truncated
				}
				c.NextCursor = sl.NextCursor
				c.More = sl.More
			} else if c.Stderr == "" && j.Error != "" {
				c.Stderr = j.Error
			}
		}
		if c.Active {
			c.DurationMs = max(0, now-c.Started)
		} else if c.Ended >= c.Started && c.Started > 0 {
			c.DurationMs = c.Ended - c.Started
		}
		out = append(out, c)
	}
	return out, nil
}

// WorkerCallOutput reads incremental separated stdout / stderr stream bytes for a
// task bound to workerID so long outputs on the mobile card back can load more.
func (s *Store) WorkerCallOutput(viewer Principal, workerID, jobID string, cursor int64) (WorkerCallOutputChunk, error) {
	if !viewer.Admin {
		return WorkerCallOutputChunk{}, ErrDenied
	}
	workerID = strings.TrimSpace(workerID)
	jobID = strings.TrimSpace(jobID)
	if workerID == "" || jobID == "" || s.DB == nil {
		return WorkerCallOutputChunk{}, ErrNotFound
	}
	actor, ok := s.resolveWorkerActor(workerID)
	if !ok {
		return WorkerCallOutputChunk{}, ErrNotFound
	}
	var boundActor string
	err := s.DB.QueryRow(
		`SELECT j.actor FROM collab_task_bindings b JOIN jobs j ON j.id = b.task_id WHERE b.worker_id = ? AND b.task_id = ?`,
		workerID, jobID,
	).Scan(&boundActor)
	if errors.Is(err, sql.ErrNoRows) || boundActor != actor {
		return WorkerCallOutputChunk{}, ErrNotFound
	}
	if err != nil {
		return WorkerCallOutputChunk{}, err
	}
	if cursor < 0 {
		cursor = 0
	}
	j, sl, err := s.ReadJobStream(Admin, jobID, cursor, workerCallMoreBudget, "all")
	if err != nil {
		return WorkerCallOutputChunk{}, err
	}
	stdout := string(sl.Stdout)
	stderr := string(sl.Stderr)
	if j.Mode == "pty" {
		stdout = string(sl.Merged)
		stderr = ""
	}
	return WorkerCallOutputChunk{
		Stdout:     strings.ToValidUTF8(stdout, ""),
		Stderr:     strings.ToValidUTF8(stderr, ""),
		NextCursor: sl.NextCursor,
		More:       sl.More,
		State:      j.State,
		Active:     !j.Persistent && j.Active(),
		ExitCode:   j.ExitCode,
	}, nil
}
