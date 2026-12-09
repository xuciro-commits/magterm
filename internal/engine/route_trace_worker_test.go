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
	rt.End(a, false)
	_ = d // never bound: must not match any worker
	e := rt.Begin("alice", "local", "io")
	rt.BindAXScope(e, "alice#1", "scope", true, "", "")

	rows := rt.SnapshotWorker("alice", "alice#1")
	if len(rows) != 2 || rows[0].ID != a || rows[1].ID != e {
		t.Fatalf("want only calls %d and %d in order, got %+v", a, e, rows)
	}
	if rows := rt.SnapshotWorker("alice", ""); len(rows) != 0 {
		t.Fatalf("empty worker must match nothing: %+v", rows)
	}
	if rows := rt.SnapshotWorker("", "alice#1"); len(rows) != 0 {
		t.Fatalf("empty actor must match nothing: %+v", rows)
	}
}
