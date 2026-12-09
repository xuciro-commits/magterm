package engine

import (
	"strings"
	"sync"
	"testing"
	"time"
	"unsafe"
)

func TestRouteTraceActiveSurvivesHistoryAndFinishOnce(t *testing.T) {
	var tr RouteTrace
	id := tr.Begin("alice", "local", "exec")
	tr.Bind(id, "job-1")
	tr.Route(id, "local")
	for i := 0; i < 300; i++ {
		n := tr.Begin("alice", "local", "nodes")
		tr.Finish(n, RouteCompletion{Kind: "discover", Discovery: true, ArgumentBytes: 10, TextBytes: 20})
	}
	if r, _, ok := tr.Detail(id); !ok || r.Ended != 0 {
		t.Fatalf("lost active invocation: %+v", r)
	}
	if v := tr.Coverage(); v.Started != 301 || v.Active != 1 || v.Completed != 300 || v.EvictedCompleted != 44 {
		t.Fatal(v)
	}
	rev, wake := tr.Watch()
	c := RouteCompletion{Kind: "execute", ArgumentBytes: 30, TextBytes: 40, StructuredBytes: 12, BinaryBytes: 50, ReturnState: "succeeded", CaptureResponse: true, Response: "fixture"}
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() { defer wg.Done(); tr.Finish(id, c) }()
	}
	wg.Wait()
	select {
	case <-wake:
	case <-time.After(time.Second):
		t.Fatal("terminal revision not published")
	}
	if next, _ := tr.Watch(); next != rev+1 {
		t.Fatalf("multiple finish revisions: %d -> %d", rev, next)
	}
	r, d, ok := tr.Detail(id)
	if !ok || r.Phase != "returned" || r.Ended == 0 || r.ResponseStructuredBytes != 12 || r.ResponseBinaryBytes != 50 || d.Response != "fixture" {
		t.Fatalf("incomplete terminal projection: %+v %+v", r, d)
	}
	v := tr.Metrics()
	if v.Metrics.Calls != 301 || v.Metrics.Discover != 300 || v.Metrics.Execute != 1 || v.Active != 0 || v.EvictedCompleted != 45 || v.Metrics.ArgumentBytes != 3030 || v.Metrics.TextBytes != 6040 {
		t.Fatalf("aggregate not exact: %+v", v)
	}
	if rows := tr.SnapshotTask("alice", "local", "job-1"); len(rows) != 1 || rows[0].ID != id {
		t.Fatal(rows)
	}
	if rows := tr.SnapshotTask("bob", "local", "job-1"); len(rows) != 0 {
		t.Fatal("wrong actor")
	}
	if rows := tr.SnapshotTask("alice", "remote", "job-1"); len(rows) != 0 {
		t.Fatal("wrong node")
	}
	if m := tr.TaskMetrics("alice", "local", "job-1"); m.Metrics.Calls != 1 || m.Scope != "retained_task_calls" {
		t.Fatal(m)
	}
}

func TestRouteTracePreviewDoesNotRetainFullResponse(t *testing.T) {
	var tr RouteTrace
	id := tr.Begin("owner", "local", "exec")
	body := strings.Repeat("中", routePreviewBytes)
	tr.Finish(id, RouteCompletion{Response: body, CaptureResponse: true})
	_, preview, ok := tr.Detail(id)
	if !ok || !preview.ResponseTruncated || preview.Response != body[:routePreviewBytes-1] {
		t.Fatal("route preview changed its bound or UTF-8 boundary")
	}
	if unsafe.StringData(preview.Response) == unsafe.StringData(body) {
		t.Fatal("route preview aliases the full response")
	}
}

func TestRouteTraceResolvedNode(t *testing.T) {
	var tr RouteTrace
	id := tr.Begin("alice", "hint", "exec")
	tr.SetNode(id, "resolved")
	tr.Bind(id, "job")
	tr.Finish(id, RouteCompletion{Kind: "execute"})
	tr.SetNode(id, "other")
	if rows := tr.SnapshotTask("alice", "resolved", "job"); len(rows) != 1 {
		t.Fatal(rows)
	}
	if rows := tr.SnapshotTask("alice", "hint", "job"); len(rows) != 0 {
		t.Fatal(rows)
	}
}

func TestRouteFinishHookOnceAndOutsideLock(t *testing.T) {
	var tr RouteTrace
	id := tr.Begin("alice", "local", "exec")
	tr.Bind(id, "job-1")
	tr.BindAXScope(id, "alice#1", "scope", true, "memo", "add")
	var mu sync.Mutex
	var events []RouteFinishEvent
	tr.SetFinishHook(func(e RouteFinishEvent) {
		// Reentrant read proves the trace mutex is no longer held.
		if tr.Metrics().Metrics.Calls != 1 {
			t.Error("hook before publication")
		}
		mu.Lock()
		events = append(events, e)
		mu.Unlock()
	})
	var wg sync.WaitGroup
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			tr.Finish(id, RouteCompletion{Kind: "execute", TextBytes: 11, Failed: true, ErrClass: "internal", Response: "PRIVATE_CONTENT", CaptureResponse: true})
		}()
	}
	wg.Wait()
	if len(events) != 1 {
		t.Fatal(events)
	}
	e := events[0]
	if e.CallID != id || e.WorkerID != "alice#1" || !e.Confirmed || e.Capability != "memo" || e.Operation != "add" || e.Handle != "job-1" || !e.Failed || e.TextBytes != 11 || e.ErrClass != "internal" {
		t.Fatal(e)
	}
	tr.SetFinishHook(nil)
	tr.End(tr.Begin("alice", "local", "nodes"), false)
	if len(events) != 1 {
		t.Fatal("detached hook fired")
	}
}
