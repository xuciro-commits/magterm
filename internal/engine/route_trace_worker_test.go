package engine

import "testing"

func TestRouteTraceSnapshotWorkerMatchesOnlyBoundWorkerOfActor(t *testing.T) {
	var rt RouteTrace
	a := rt.Begin("alice", "local", "exec")
	b := rt.Begin("alice", "local", "exec")
	c := rt.Begin("bob", "local", "exec")
	d := rt.Begin("alice", "local", "exec")
	rt.BindAXScope(a, "alice#1", "scope", true, "memo", "add")
	rt.BindAXScope(b, "alice#2", "scope", true, "memo", "add")
	rt.BindAXScope(c, "alice#1", "scope", true, "memo", "add")
	_ = d // never bound: must not match any worker

	rows := rt.SnapshotWorker("alice", "alice#1")
	if len(rows) != 1 || rows[0].ID != a {
		t.Fatalf("want only call %d, got %+v", a, rows)
	}
	if rows := rt.SnapshotWorker("alice", ""); len(rows) != 0 {
		t.Fatalf("empty worker must match nothing: %+v", rows)
	}
	if rows := rt.SnapshotWorker("", "alice#1"); len(rows) != 0 {
		t.Fatalf("empty actor must match nothing: %+v", rows)
	}
}
