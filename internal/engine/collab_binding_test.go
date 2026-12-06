package engine

import (
	"fmt"
	"testing"
)

func TestTaskBindingSeparatesCreateRefreshAndDeterministicEviction(t *testing.T) {
	s, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	wsRoot := t.TempDir()
	if _, err := s.AddWorkspace(Admin, Workspace{Name: "ws", Root: wsRoot}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.NewClient(Admin, "agent", "ws"); err != nil {
		t.Fatal(err)
	}
	p := Principal{Name: "agent", Workspace: "ws"}
	w1, err := s.CheckinWorker(p, "", nil, CollabCheckinSpec{StatelessHTTP: true, Role: "lead", Cwd: wsRoot, ExplicitCwd: true})
	if err != nil {
		t.Fatal(err)
	}
	w2, err := s.CheckinWorker(p, "", nil, CollabCheckinSpec{StatelessHTTP: true, Role: "peer", Cwd: wsRoot, ExplicitCwd: true})
	if err != nil {
		t.Fatal(err)
	}

	// 1. RefreshTaskWorker must NOT create an ownership row for an unbound historical task.
	if err := s.RefreshTaskWorkerErr("unbound-legacy-task", w1.ID, true, wsRoot); err != nil {
		t.Fatal(err)
	}
	var cnt int
	if err := s.DB.QueryRow(`SELECT COUNT(*) FROM collab_task_bindings WHERE task_id='unbound-legacy-task'`).Scan(&cnt); err != nil || cnt != 0 {
		t.Fatalf("refresh unexpectedly created binding: count=%d err=%v", cnt, err)
	}

	// 2. BindTaskWorker establishes ownership for w1 and prevents w2 from hijacking it.
	if err := s.BindTaskWorkerErr("owned-task-1", w1.ID, true, wsRoot); err != nil {
		t.Fatal(err)
	}
	if err := s.BindTaskWorkerErr("owned-task-1", w2.ID, true, wsRoot); err != nil {
		t.Fatal(err)
	}
	var owner string
	if err := s.DB.QueryRow(`SELECT worker_id FROM collab_task_bindings WHERE task_id='owned-task-1'`).Scan(&owner); err != nil || owner != w1.ID {
		t.Fatalf("expected owner %s, got %s (err=%v)", w1.ID, owner, err)
	}

	// 3. Deterministic FIFO eviction on byTask (cap=2048) and bgTracked (cap=64).
	for i := 0; i < collabTaskCacheCap+5; i++ {
		tid := fmt.Sprintf("fifo-task-%04d", i)
		if err := s.BindTaskWorkerErr(tid, w1.ID, true, wsRoot); err != nil {
			t.Fatal(err)
		}
	}

	s.Collab.mu.Lock()
	defer s.Collab.mu.Unlock()
	if got := len(s.Collab.byTask); got != collabTaskCacheCap {
		t.Fatalf("expected byTask len=%d, got %d", collabTaskCacheCap, got)
	}
	// Earliest entries ("owned-task-1" + "fifo-task-0000".."fifo-task-0004") must be evicted deterministically.
	if _, exists := s.Collab.byTask["owned-task-1"]; exists {
		t.Fatal("expected oldest task 'owned-task-1' to be evicted first")
	}
	for i := 0; i < 5; i++ {
		tid := fmt.Sprintf("fifo-task-%04d", i)
		if _, exists := s.Collab.byTask[tid]; exists {
			t.Fatalf("expected early task %s to be evicted", tid)
		}
	}
	newest := fmt.Sprintf("fifo-task-%04d", collabTaskCacheCap+4)
	if got := s.Collab.byTask[newest]; got != w1.ID {
		t.Fatalf("expected newest task %s to remain bound to %s, got %q", newest, w1.ID, got)
	}

	tracked := s.Collab.bgTracked[w1.ID]
	if len(tracked) != collabWorkerBgTrackCap {
		t.Fatalf("expected bgTracked len=%d, got %d", collabWorkerBgTrackCap, len(tracked))
	}
	if _, exists := tracked["fifo-task-0000"]; exists {
		t.Fatal("expected oldest bg job fifo-task-0000 to be evicted")
	}
	if _, exists := tracked[newest]; !exists {
		t.Fatalf("expected newest bg job %s to remain tracked", newest)
	}
}

func TestTaskBindingPropagatesDatabaseErrors(t *testing.T) {
	s, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	wsRoot := t.TempDir()
	if _, err := s.AddWorkspace(Admin, Workspace{Name: "ws", Root: wsRoot}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.NewClient(Admin, "agent", "ws"); err != nil {
		t.Fatal(err)
	}
	w, err := s.CheckinWorker(Principal{Name: "agent", Workspace: "ws"}, "", nil, CollabCheckinSpec{StatelessHTTP: true, Role: "worker", Cwd: wsRoot, ExplicitCwd: true})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.BindTaskWorkerErr("task-before-close", w.ID, true, wsRoot); err != nil {
		t.Fatal(err)
	}
	_ = s.Close()

	if err := s.RefreshTaskWorkerErr("task-before-close", w.ID, false, wsRoot); err == nil {
		t.Fatal("expected RefreshTaskWorkerErr to propagate closed DB error, got nil")
	}
	if err := s.BindTaskWorkerErr("task-after-close", w.ID, true, wsRoot); err == nil {
		t.Fatal("expected BindTaskWorkerErr to propagate closed DB error, got nil")
	}
}
