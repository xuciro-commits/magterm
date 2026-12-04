package routing

import (
	"encoding/json"
	"magterm/internal/engine"
	"net/http"
	"strconv"
	"strings"
)

type activityTask struct {
	ID         string `json:"id"`
	Actor      string `json:"actor"`
	Node       string `json:"node"`
	Command    string `json:"command"`
	Cwd        string `json:"cwd"`
	State      string `json:"state"`
	Created    int64  `json:"created"`
	Updated    int64  `json:"updated"`
	Exit       *int   `json:"exit,omitempty"`
	Persistent bool   `json:"persistent,omitempty"`
}
type activityRow struct {
	engine.RouteCall
	Command string `json:"command,omitempty"`
	Cwd     string `json:"cwd,omitempty"`
	Action  string `json:"action,omitempty"`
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
	jobs := make([]activityTask, 0, len(tasks))
	for _, t := range tasks {
		j := activityTask{ID: t.ID(), Node: t.Node(), Created: t.Created()}
		if p := t.Process; p != nil {
			j.Actor, j.Cwd, j.State, j.Updated, j.Exit, j.Persistent = p.Actor, p.Cwd, p.State, p.Updated, p.ExitCode, p.Persistent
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
	// Read the volatile route snapshot after the task query, minimizing the
	// interval in which a newly created task lacks its bound invocation.
	rows := store.Routes.Snapshot()
	calls := make([]activityRow, 0, len(rows))
	for _, row := range rows {
		_, d, _ := store.Routes.Detail(row.ID)
		calls = append(calls, activityRow{row, commandArg(d), strArg(d, "cwd"), strArg(d, "action")})
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	_ = json.NewEncoder(w).Encode(map[string]any{"calls": calls, "jobs": jobs})
}
func callDetail(store *engine.Store, w http.ResponseWriter, r *http.Request) {
	id, e := strconv.ParseUint(r.PathValue("id"), 10, 64)
	if e != nil {
		http.NotFound(w, r)
		return
	}
	row, d, ok := store.Routes.Detail(id)
	// started guards against ID reuse after daemon restart.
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
