package engine

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"testing"
)

func TestTaskCheckpointAcrossWindowAndRestart(t *testing.T) {
	dir := t.TempDir()
	s, e := Open(dir)
	if e != nil {
		t.Fatal(e)
	}
	handle := strings.Repeat("a", 32)
	for i := 0; i < 400; i++ {
		id := s.Routes.Begin("alice", "local", "io")
		s.Routes.Bind(id, handle)
		s.Routes.Finish(id, RouteCompletion{Kind: "resume", ArgumentBytes: 2, TextBytes: 3})
	}
	for _, key := range []routeTaskKey{{"bob", "local", handle}, {"alice", "remote", handle}} {
		id := s.Routes.Begin(key.actor, key.node, "exec")
		s.Routes.Bind(id, key.handle)
		s.Routes.Finish(id, RouteCompletion{Kind: "execute", ArgumentBytes: 99})
	}
	assert := func(s *Store, calls uint64) {
		t.Helper()
		v := s.Routes.TaskMetrics("alice", "local", handle)
		if v.Scope != "task_checkpointed_calls" || v.Metrics.Calls != calls || v.Metrics.ArgumentBytes != 2*calls || v.Metrics.TextBytes != 3*calls || v.Checkpoint == nil || v.Checkpoint.PendingCalls+v.Checkpoint.DurableCalls != calls || v.Checkpoint.State != "since_checkpoint_start" {
			t.Fatalf("bad checkpoint: %+v %+v", v, v.Checkpoint)
		}
		for _, k := range []routeTaskKey{{"bob", "local", handle}, {"alice", "remote", handle}} {
			if v := s.Routes.TaskMetrics(k.actor, k.node, k.handle); v.Metrics.Calls != 1 || v.Metrics.ArgumentBytes != 99 {
				t.Fatal("scope collision", v)
			}
		}
		raw, _ := json.Marshal(v)
		for _, field := range []string{"model_tokens", "model_turns", "goal_success"} {
			if !strings.Contains(string(raw), fmt.Sprintf("%q:null", field)) {
				t.Fatal("invented host telemetry", string(raw))
			}
		}
	}
	assert(s, 400)
	if s.Routes.Coverage().EvictedCompleted == 0 {
		t.Fatal("did not cross history boundary")
	}
	if e = s.Routes.checkpoint.flush(context.Background()); e != nil {
		t.Fatal(e)
	}
	assert(s, 400)
	if e = s.Close(); e != nil {
		t.Fatal(e)
	}
	s, e = Open(dir)
	if e != nil {
		t.Fatal(e)
	}
	defer s.Close()
	assert(s, 400)
	if len(s.Routes.Snapshot()) != 0 {
		t.Fatal("historical raw traces recreated")
	}
	id := s.Routes.Begin("alice", "local", "io")
	s.Routes.Bind(id, handle)
	var wg sync.WaitGroup
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			s.Routes.Finish(id, RouteCompletion{Kind: "resume", ArgumentBytes: 2, TextBytes: 3})
		}()
	}
	wg.Wait()
	assert(s, 401)
}

func TestTaskCheckpointFailedWriteRetainsAndUncleanEpoch(t *testing.T) {
	dir := t.TempDir()
	s, e := Open(dir)
	if e != nil {
		t.Fatal(e)
	}
	handle := strings.Repeat("b", 32)
	_, e = s.DB.Exec(`CREATE TRIGGER fail_metric BEFORE INSERT ON route_task_metrics BEGIN SELECT RAISE(ABORT,'injected failure'); END;`)
	if e != nil {
		t.Fatal(e)
	}
	id := s.Routes.Begin("alice", "local", "exec")
	s.Routes.Bind(id, handle)
	s.Routes.Finish(id, RouteCompletion{Kind: "execute", TextBytes: 11})
	j := s.Routes.checkpoint
	if e = j.flush(context.Background()); e == nil {
		t.Fatal("injection not exercised")
	}
	v := s.Routes.TaskMetrics("alice", "local", handle)
	if v.Metrics.Calls != 1 || v.Checkpoint.PendingCalls != 1 || v.Checkpoint.DurableCalls != 0 {
		t.Fatal(v, v.Checkpoint)
	}
	if _, e = s.DB.Exec("DROP TRIGGER fail_metric"); e != nil {
		t.Fatal(e)
	}
	if e = j.flush(context.Background()); e != nil {
		t.Fatal(e)
	}
	v = s.Routes.TaskMetrics("alice", "local", handle)
	if v.Metrics.Calls != 1 || v.Checkpoint.PendingCalls != 0 || v.Checkpoint.DurableCalls != 1 {
		t.Fatal(v, v.Checkpoint)
	}
	// An active call at shutdown is a conservative dirty epoch: its final
	// accounting cannot be known. Existing durable data stays intact.
	_ = s.Routes.Begin("alice", "local", "io")
	if e = s.Close(); e != nil {
		t.Fatal(e)
	}
	s, e = Open(dir)
	if e != nil {
		t.Fatal(e)
	}
	defer s.Close()
	v = s.Routes.TaskMetrics("alice", "local", handle)
	if v.Metrics.Calls != 1 || v.Checkpoint.UncleanEpochs != 1 || v.Checkpoint.State != "partial" {
		t.Fatal(v, v.Checkpoint)
	}
}

func TestTaskCheckpointBoundedPending(t *testing.T) {
	j := &routeCheckpoint{pending: map[routeTaskKey]RouteMetrics{}, notify: make(chan struct{}, 1)}
	for i := 0; i < routeCheckpointPendingLimit+4; i++ {
		j.add(RouteCall{Actor: "alice", Node: "local", Handle: fmt.Sprint(i), Kind: "execute"})
	}
	if len(j.pending) != routeCheckpointPendingLimit || j.dropped != 4 {
		t.Fatal(len(j.pending), j.dropped)
	}
	j.add(RouteCall{Actor: "alice", Node: "local", Handle: "0", Kind: "resume"})
	if j.pending[routeTaskKey{"alice", "local", "0"}].Calls != 2 {
		t.Fatal("existing task lost on saturation")
	}
	j.add(RouteCall{Actor: "alice", Node: "local", Handle: strings.Repeat("x", 129)})
	if j.dropped != 5 {
		t.Fatal("invalid bound key not counted", j.dropped)
	}
}
