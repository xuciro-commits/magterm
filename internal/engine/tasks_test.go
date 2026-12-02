package engine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"
)

func TestTaskQueryScopeBeforeLimitAndUnifiedOrdering(t *testing.T) {
	s, e := Open(t.TempDir())
	if e != nil {
		t.Fatal(e)
	}
	defer s.Close()
	if _, e = s.AddWorkspace(Admin, Workspace{Name: "fixture", Root: t.TempDir()}); e != nil {
		t.Fatal(e)
	}
	token, e := s.NewClient(Admin, "fixture-agent", "fixture")
	if e != nil {
		t.Fatal(e)
	}
	p, e := s.Auth(token, "")
	if e != nil {
		t.Fatal(e)
	}
	// Real active process and pending human task.
	j, e := s.Start(p, Spec{Workspace: "fixture", Command: "sleep 5"})
	if e != nil {
		t.Fatal(e)
	}
	defer s.Cancel(Admin, j.ID)
	ask, _, _, e := s.StartHumanAsk(p, HumanAskSpec{Prompt: "fixture", TTLS: 60})
	if e != nil {
		t.Fatal(e)
	}
	completed, e := s.Start(p, Spec{Workspace: "fixture", Command: "printf done"})
	if e != nil {
		t.Fatal(e)
	}
	completed, e = s.Wait(context.Background(), p, completed.ID, 3000)
	if e != nil || completed.Active() {
		t.Fatalf("real completion: %+v %v", completed, e)
	}
	// Historical records in a disposable database model the case where
	// grants narrowed after many jobs had already completed.
	tx, e := s.DB.Begin()
	if e != nil {
		t.Fatal(e)
	}
	for i := 0; i < 220; i++ {
		id := fmt.Sprintf("%032x", i+1000)
		if _, e = tx.Exec("INSERT INTO jobs(id,workspace,actor,spec,state,created,updated,node) VALUES(?,?,?,?,?,?,?,?)", id, "fixture", p.Name, `{"workspace":"fixture"}`, "succeeded", time.Now().UnixMilli()+10000+int64(i+1), time.Now().UnixMilli()+10000+int64(i+1), "other"); e != nil {
			tx.Rollback()
			t.Fatal(e)
		}
		if _, e = tx.Exec("INSERT INTO mcp_jobs(id,actor,node,capability,operation,revision,request_id,fingerprint,state,created,updated) VALUES(?,?,?,'fixture','work',1,'','','succeeded',?,?)", "mcpjob-"+id, p.Name, "other", time.Now().UnixMilli()+10000+int64(i+1), time.Now().UnixMilli()+10000+int64(i+1)); e != nil {
			tx.Rollback()
			t.Fatal(e)
		}
	}
	if e = tx.Commit(); e != nil {
		t.Fatal(e)
	}
	got, e := s.Tasks(p, TaskQuery{Limit: 2})
	if e != nil || len(got) != 2 {
		t.Fatalf("authorized tasks hidden: %v %v", got, e)
	}
	seen := map[string]bool{}
	for _, v := range got {
		seen[v.ID()] = true
		if !v.Active() || v.Node() != "local" {
			t.Fatal("incorrect scope or active ordering")
		}
	}
	if !seen[j.ID] || !seen[ask.ID] {
		t.Fatal("missing active record")
	}
	one, e := s.Tasks(p, TaskQuery{Limit: 1})
	if e != nil || len(one) != 1 || one[0].ID() != got[0].ID() {
		t.Fatal("limit not applied after merge")
	}
	raw, e := json.Marshal(got)
	if e != nil || strings.Contains(string(raw), `"Result"`) || strings.Contains(string(raw), "other") {
		t.Fatalf("metadata leakage: %s %v", raw, e)
	}
	if _, e = s.CancelTask(p, j.ID, "other"); !errors.Is(e, ErrDenied) {
		t.Fatal("wrong-node cancellation accepted", e)
	}
	if x, e := s.Job(Admin, j.ID); e != nil || x.CancelRequested {
		t.Fatal("wrong-node cancel mutated task")
	}
	if _, e = s.CancelTask(p, ask.ID, "local"); e != nil {
		t.Fatal(e)
	}
	tsk, e := s.WaitTask(context.Background(), p, ask.ID, "local", 100)
	if e != nil || tsk.Active() || tsk.RPC.State != "cancelled" {
		t.Fatalf("human cancellation: %+v %v", tsk, e)
	}
	all, e := s.Tasks(p, TaskQuery{Limit: 3})
	if e != nil || len(all) != 3 {
		t.Fatalf("authorized completed tasks hidden behind inaccessible history: %v %v", all, e)
	}
	seen = map[string]bool{}
	for _, v := range all {
		seen[v.ID()] = true
	}
	if !seen[completed.ID] || !seen[ask.ID] || !seen[j.ID] {
		t.Fatal("completed task missing")
	}
	n, _, e := s.ActiveTaskCounts(Admin)
	if e != nil || n != 1 {
		t.Fatalf("busy count: %d %v", n, e)
	}
	if e = s.Revoke(Admin, p.Name); e != nil {
		t.Fatal(e)
	}
	if _, e = s.Task(p, j.ID, "local"); !errors.Is(e, ErrDenied) {
		t.Fatal("stale process principal read succeeded", e)
	}
	if _, e = s.Tasks(p, TaskQuery{}); !errors.Is(e, ErrDenied) {
		t.Fatal("stale principal list succeeded", e)
	}
	if _, e = s.CancelTask(p, j.ID, "local"); !errors.Is(e, ErrDenied) {
		t.Fatal("stale principal cancel succeeded", e)
	}
}
