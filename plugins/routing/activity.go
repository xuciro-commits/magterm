package routing

import (
	"encoding/json"
	"magterm/internal/engine"
	"net/http"
	"strconv"
	"strings"
)

type activityTask struct {
	ID          string `json:"id"`
	Actor       string `json:"actor"`
	Worker      string `json:"worker,omitempty"`
	WorkerLabel string `json:"worker_label,omitempty"`
	Node        string `json:"node"`
	Command     string `json:"command"`
	Task        string `json:"task,omitempty"`
	Cwd         string `json:"cwd"`
	State       string `json:"state"`
	Created     int64  `json:"created"`
	Updated     int64  `json:"updated"`
	Exit        *int   `json:"exit,omitempty"`
	Persistent  bool   `json:"persistent,omitempty"`
	PID         int    `json:"pid,omitempty"`
}
type activityRow struct {
	engine.RouteCall
	Worker      string `json:"worker,omitempty"`
	WorkerLabel string `json:"worker_label,omitempty"`
	Command     string `json:"command,omitempty"`
	Cwd         string `json:"cwd,omitempty"`
	Action      string `json:"action,omitempty"`
	Task        string `json:"task,omitempty"`
	Done        string `json:"done,omitempty"`
	TimeoutS    *int64 `json:"timeout_s,omitempty"`
	YieldMs     *int64 `json:"yield_ms,omitempty"`
}

func intArg(d engine.RouteDetail, k string) *int64 {
	var v int64
	if json.Unmarshal(d.Request[k], &v) != nil {
		return nil
	}
	return &v
}

func strArg(d engine.RouteDetail, k string) string {
	var v string
	_ = json.Unmarshal(d.Request[k], &v)
	return v
}
func commandArg(d engine.RouteDetail) string {
	if v := strArg(d, "command"); v != "" {
		return v
	}
	var argv []string
	if json.Unmarshal(d.Request["argv"], &argv) == nil && len(argv) > 0 {
		return strings.Join(argv, " ")
	}
	if v := strArg(d, "capability"); v != "" {
		return v + " / " + strArg(d, "operation")
	}
	return ""
}
func activity(store *engine.Store, w http.ResponseWriter, r *http.Request) {
	tasks, err := store.Tasks(engine.Admin, engine.TaskQuery{Limit: 200})
	if err != nil {
		http.Error(w, "读取任务失败", 500)
		return
	}
	var pins []string
	if raw := r.URL.Query().Get("pins"); len(raw) <= 8192 && json.Unmarshal([]byte(raw), &pins) == nil {
		seen := map[string]bool{}
		for _, t := range tasks {
			seen[t.ID()] = true
		}
		for _, key := range pins[:min(len(pins), 32)] {
			var fields []string
			if json.Unmarshal([]byte(key), &fields) != nil || len(fields) != 3 || seen[fields[2]] || strings.HasPrefix(fields[2], "call:") {
				continue
			}
			t, e := store.Task(engine.Admin, fields[2], fields[1])
			if e != nil {
				continue
			}
			tasks = append(tasks, t)
			seen[t.ID()] = true
		}
	}
	taskIDs := make([]string, 0, len(tasks))
	for _, t := range tasks {
		taskIDs = append(taskIDs, t.ID())
	}
	taskWorkers := store.TaskWorkers(taskIDs)
	playerLabels := store.WorkerPlayerLabels()

	jobs := make([]activityTask, 0, len(tasks))
	for _, t := range tasks {
		wid := taskWorkers[t.ID()]
		j := activityTask{
			ID:          t.ID(),
			Worker:      wid,
			WorkerLabel: playerLabels[wid],
			Node:        t.Node(),
			Created:     t.Created(),
		}
		if p := t.Process; p != nil {
			j.Actor, j.Cwd, j.State, j.Updated, j.Exit, j.Persistent = p.Actor, p.Cwd, p.State, p.Updated, p.ExitCode, p.Persistent
			j.PID = p.PID
			j.Task = strings.TrimSpace(p.Spec.Label)
			j.Command = p.Spec.Command
			if j.Command == "" {
				j.Command = strings.Join(p.Spec.Argv, " ")
			}
			if j.Persistent && j.Command == "" {
				j.Command = p.Spec.InitialCommand
			}
		} else {
			j.Actor, j.State, j.Updated = t.RPC.Actor, t.RPC.State, t.RPC.Updated
			j.Command = t.RPC.Capability + " / " + t.RPC.Operation
		}
		if len(j.Command) > 8192 {
			j.Command = j.Command[:8192] + "…"
		}
		jobs = append(jobs, j)
	}
	rows := store.Routes.Snapshot()
	calls := make([]activityRow, 0, len(rows))
	for _, row := range rows {
		d := row.Detail()
		wid := row.WorkerID()
		calls = append(calls, activityRow{
			RouteCall:   row,
			Worker:      wid,
			WorkerLabel: playerLabels[wid],
			Command:     commandArg(d),
			Cwd:         strArg(d, "cwd"),
			Action:      strArg(d, "action"),
			Task:        strArg(d, "task"),
			Done:        strArg(d, "done"),
			TimeoutS:    intArg(d, "timeout_s"),
			YieldMs:     intArg(d, "yield_ms"),
		})
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	_ = json.NewEncoder(w).Encode(map[string]any{"calls": calls, "jobs": jobs, "metrics": store.Routes.Metrics(), "coverage": store.Routes.Coverage()})
}
func jobCalls(store *engine.Store, w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSpace(r.PathValue("id"))
	if id == "" {
		http.NotFound(w, r)
		return
	}
	node := strings.TrimSpace(r.URL.Query().Get("node"))
	actor := strings.TrimSpace(r.URL.Query().Get("actor"))
	rows := store.Routes.SnapshotTask(actor, node, id)
	playerLabels := store.WorkerPlayerLabels()
	calls := make([]activityRow, 0, len(rows))
	for _, row := range rows {
		d := row.Detail()
		wid := row.WorkerID()
		calls = append(calls, activityRow{
			RouteCall:   row,
			Worker:      wid,
			WorkerLabel: playerLabels[wid],
			Command:     commandArg(d),
			Cwd:         strArg(d, "cwd"),
			Action:      strArg(d, "action"),
			Task:        strArg(d, "task"),
			Done:        strArg(d, "done"),
			TimeoutS:    intArg(d, "timeout_s"),
			YieldMs:     intArg(d, "yield_ms"),
		})
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"calls":        calls,
		"task_metrics": store.Routes.TaskMetrics(actor, node, id),
		"coverage":     store.Routes.Coverage(),
	})
}
func callDetail(store *engine.Store, w http.ResponseWriter, r *http.Request) {
	id, e := strconv.ParseUint(r.PathValue("id"), 10, 64)
	if e != nil {
		http.NotFound(w, r)
		return
	}
	row, d, ok := store.Routes.Detail(id)
	if !ok || strconv.FormatInt(row.Started, 10) != r.URL.Query().Get("started") {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	_ = json.NewEncoder(w).Encode(d)
}
func jobOutput(store *engine.Store, w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	cursor, e := strconv.ParseInt(r.URL.Query().Get("cursor"), 10, 64)
	if e != nil || cursor < 0 {
		cursor = 0
	}
	j, sl, e := store.ReadJobStream(engine.Admin, id, cursor, 64<<10, "all")
	if e != nil || j.Actor != r.URL.Query().Get("actor") || j.Node != r.URL.Query().Get("node") {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	_ = json.NewEncoder(w).Encode(map[string]any{"stdout": string(sl.Stdout), "stderr": string(sl.Stderr), "next_cursor": sl.NextCursor, "more": sl.More, "state": j.State})
}
