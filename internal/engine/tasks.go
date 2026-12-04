package engine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
)

// Task is a read/management view over the two existing authoritative records.
// It does not create a second lifecycle or duplicate durable state.
type Task struct {
	Process *Job
	RPC     *MCPJob
}

func IsRPCTask(id string) bool { return strings.HasPrefix(id, "mcpjob-") }
func (t Task) ID() string {
	if t.RPC != nil {
		return t.RPC.ID
	}
	return t.Process.ID
}
func (t Task) Node() string {
	if t.RPC != nil {
		return t.RPC.Node
	}
	return t.Process.Node
}
func (t Task) Active() bool {
	if t.RPC != nil {
		return t.RPC.Active()
	}
	return t.Process.Active()
}
func (t Task) Created() int64 {
	if t.RPC != nil {
		return t.RPC.Created
	}
	return t.Process.Created
}
func (t Task) Elapsed(now int64) int64 {
	end := now
	if !t.Active() {
		if t.RPC != nil {
			end = t.RPC.Updated
		} else {
			end = t.Process.Updated
		}
	}
	return max(0, end-t.Created())
}
func (t Task) Kind() string {
	if t.RPC != nil {
		if t.RPC.Capability == "human" {
			return "human"
		}
		return "mcp"
	}
	if t.Process.Persistent {
		return "session:" + t.Process.Mode
	}
	return t.Process.Mode
}

// Preserve the existing HTTP job shape; never expose stored RPC result
// payloads in list/detail metadata, or invent a process PID for an RPC.
func (t Task) MarshalJSON() ([]byte, error) {
	if t.RPC == nil {
		return json.Marshal(t.Process)
	}
	j := t.RPC
	return json.Marshal(struct {
		ID         string `json:"id"`
		Node       string `json:"node"`
		Actor      string `json:"actor"`
		Capability string `json:"capability"`
		Operation  string `json:"operation"`
		Revision   int64  `json:"revision"`
		Mode       string `json:"mode"`
		State      string `json:"state"`
		Created    int64  `json:"created"`
		Updated    int64  `json:"updated"`
		Spec       Spec   `json:"spec"`
	}{j.ID, j.Node, j.Actor, j.Capability, j.Operation, j.Revision, "mcp", j.State, j.Created, j.Updated, Spec{}})
}

type TaskQuery struct {
	Node    string
	State   string
	Active  bool
	Limit   int
	RPCOnly bool
}

func normalizeTaskQueryState(raw string) (active bool, exact string, err error) {
	s := strings.ToLower(strings.TrimSpace(raw))
	switch s {
	case "", "all", "*":
		return false, "", nil
	case "active":
		return true, "", nil
	case "starting", "running", "waiting_for_human", "succeeded", "failed", "cancelled", "timed_out", "lost", "interrupted":
		return false, s, nil
	default:
		return false, "", WithEffect(fmt.Errorf("未知的任务状态筛选：%q（支持 active|starting|running|waiting_for_human|succeeded|failed|cancelled|timed_out|lost|interrupted|all）", raw), EffectNone)
	}
}

// SQL scope is applied before LIMIT. The wildcard follows AllowsNode:
// only the first route component is used for parent/* grants.
func taskNodeScope(p Principal, node string) (string, []any) {
	expr := "COALESCE(NULLIF(node,''),'local')"
	var q string
	var args []any
	node = strings.TrimSpace(node)
	if node != "" && node != "*" {
		q += " AND " + expr + "=?"
		args = append(args, node)
	}
	if p.IsOwner() {
		return q, args
	}
	grants := p.Grants.AllowedNodes
	if grants == nil {
		grants = []string{"local"}
	}
	var conditions []string
	var vals []any
	for _, g := range grants {
		if g == "*" {
			return q, args
		}
		conditions = append(conditions, expr+"=?")
		vals = append(vals, g)
		if parent, ok := strings.CutSuffix(g, "/*"); ok {
			conditions = append(conditions, "substr("+expr+",1,instr("+expr+",'/'))=?")
			vals = append(vals, parent+"/")
		}
	}
	if len(conditions) == 0 {
		return q + " AND 0", args
	}
	return q + " AND (" + strings.Join(conditions, " OR ") + ")", append(args, vals...)
}

func (s *Store) Tasks(p Principal, q TaskQuery) ([]Task, error) {
	fresh, e := s.CurrentPrincipal(p)
	if e != nil {
		return nil, e
	}
	stActive, exactState, e := normalizeTaskQueryState(q.State)
	if e != nil {
		return nil, e
	}
	active := q.Active || stActive
	limit := q.Limit
	if limit <= 0 || limit > 200 {
		limit = 200
	}
	out := make([]Task, 0, limit)
	if !q.RPCOnly {
		jobs, e := s.listProcessTasks(fresh, q.Node, active, exactState, false, limit, false)
		if e != nil {
			return nil, e
		}
		for _, j := range jobs {
			out = append(out, Task{Process: &j})
		}
	}
	rpc, e := s.listRPCTasks(fresh, q.Node, active, exactState, limit)
	if e != nil {
		return nil, e
	}
	for _, j := range rpc {
		out = append(out, Task{RPC: &j})
	}
	sort.Slice(out, func(i, j int) bool {
		a, b := out[i], out[j]
		if a.Active() != b.Active() {
			return a.Active()
		}
		if a.Created() != b.Created() {
			return a.Created() > b.Created()
		}
		return a.ID() > b.ID()
	})
	return out[:min(limit, len(out))], nil
}
func (s *Store) Task(p Principal, id, node string) (Task, error) {
	var t Task
	if IsRPCTask(id) {
		j, e := s.MCPJob(p, id)
		if e != nil {
			return t, e
		}
		t.RPC = &j
	} else {
		j, e := s.Job(p, id)
		if e != nil {
			return t, e
		}
		t.Process = &j
	}
	if node != "" && node != t.Node() {
		return Task{}, ErrDenied
	}
	return t, nil
}
func (s *Store) CancelTask(p Principal, id, node string) (Task, error) {
	t, e := s.Task(p, id, node)
	if e != nil {
		return t, e
	}
	if t.RPC != nil {
		e = s.CancelMCPJob(p, id)
	} else {
		j, e := s.Cancel(p, id)
		return Task{Process: &j}, e
	}
	if e != nil {
		return t, e
	}
	return s.Task(p, id, node)
}
func (s *Store) WaitTask(ctx context.Context, p Principal, id, node string, waitMs int) (Task, error) {
	t, e := s.Task(p, id, node)
	if e != nil {
		return t, e
	}
	if t.RPC != nil {
		j, e := s.WaitMCPJob(ctx, p, id, waitMs)
		t.RPC = &j
		return t, e
	}
	j, e := s.Wait(ctx, p, id, waitMs)
	t.Process = &j
	return t, e
}

// Daemon-only recovery: persistent workers keep their process records,
// interrupted RPCs are never replayed, unanswered human tasks survive.
func (s *Store) RecoverTasks() error {
	if e := s.Sweep(); e != nil {
		return e
	}
	return s.RecoverMCPJobs()
}

// ActiveTaskCounts is independent of display limits and never loads job
// specifications or result payloads. Only the owner may count all activity.
func (s *Store) ActiveTaskCounts(p Principal) (jobs, sessions int, err error) {
	if !p.IsOwner() {
		return 0, 0, ErrDenied
	}
	if err = s.ExpireStaleHumanAsks(); err != nil {
		return
	}
	err = s.DB.QueryRow(`SELECT
 (SELECT count(*) FROM jobs WHERE state IN ('starting','running'))+
 (SELECT count(*) FROM mcp_jobs WHERE state IN ('running','waiting_for_human')),
 (SELECT count(*) FROM jobs WHERE persistent=1 AND state IN ('starting','running'))`).Scan(&jobs, &sessions)
	return
}

// CancelAllTasks is the owner's emergency stop for records managed by
// this Store. Transport-specific remote stops still belong to the gateway.
func (s *Store) CancelAllTasks(p Principal) error {
	if !p.IsOwner() {
		return ErrDenied
	}
	// Existing RPC invalidation also closes capability leases and pending asks.
	s.CancelMCPJobsFor("", "")
	jobs, e := s.listProcessTasks(p, "", true, "", false, 0, false)
	if e != nil {
		return e
	}
	var errs []error
	for _, j := range jobs {
		if _, e = s.Cancel(p, j.ID); e != nil {
			errs = append(errs, e)
		}
	}
	return errors.Join(errs...)
}
