package engine

import "testing"

func TestResolveTouchTargetReadOnlyDoesNotMutateWorkerState(t *testing.T) {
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

	// 1. Stateless HTTP unbound call resolves to empty target without allocating a worker.
	t0 := s.ResolveTouchTargetReadOnly(p, CollabTouchInput{StatelessHTTP: true, Tool: "exec"})
	if t0.WorkerID != "" || t0.AllocateKind != "" {
		t.Fatalf("expected unbound stateless resolution to be empty, got %+v", t0)
	}

	// 2. Checkin allocates agent#1; subsequent read-only resolution finds agent#1 without bumping CallSeq!
	w, err := s.CheckinWorker(p, "", nil, CollabCheckinSpec{StatelessHTTP: true, Role: "builder", Cwd: wsRoot, ExplicitCwd: true})
	if err != nil {
		t.Fatal(err)
	}
	beforeSeq := w.CallSeq

	t1 := s.ResolveTouchTargetReadOnly(p, CollabTouchInput{
		StatelessHTTP: true,
		ConvHandle:    w.SelfHandle(),
		Task:          "should-not-mutate",
		Tool:          "exec",
	})
	if t1.WorkerID != w.ID || !t1.ConfirmHandle {
		t.Fatalf("expected read-only target %s with ConfirmHandle=true, got %+v", w.ID, t1)
	}

	s.Collab.mu.Lock()
	live := *s.Collab.workers[w.ID]
	s.Collab.mu.Unlock()
	if live.CallSeq != beforeSeq || live.Summary == "should-not-mutate" {
		t.Fatalf("read-only target resolution mutated worker state: %+v", live)
	}
}
