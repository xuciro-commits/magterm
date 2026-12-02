package engine

import (
	"context"
	"encoding/json"
	"sync/atomic"
	"testing"
	"time"
)

func TestConsoleObserverSharedAndStoppedWhenUnused(t *testing.T) {
	s, e := Open(t.TempDir())
	if e != nil {
		t.Fatal(e)
	}
	defer s.Close()
	var reads atomic.Int32
	load := func(ctx context.Context, full bool, previous map[string]json.RawMessage) map[string]json.RawMessage {
		if !full {
			return nil
		}
		reads.Add(1)
		ws, e := s.Workspaces(Admin)
		if e != nil {
			return map[string]json.RawMessage{"workspaces": json.RawMessage("null")}
		}
		b, _ := json.Marshal(ws)
		return map[string]json.RawMessage{"workspaces": b}
	}
	a, b, c := s.SubscribeConsole(load), s.SubscribeConsole(load), s.SubscribeConsole(load)
	defer a.Close()
	defer b.Close()
	defer c.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	wait := func(sub *ConsoleSubscription, revision uint64) {
		t.Helper()
		for {
			v, _, ch := sub.Snapshot()
			if v >= revision {
				return
			}
			select {
			case <-ctx.Done():
				t.Fatal("missing revision", revision)
			case <-ch:
			}
		}
	}
	wait(a, 1)
	wait(b, 1)
	wait(c, 1)
	// Give multiple data_version ticks a chance to run without writes.
	time.Sleep(1100 * time.Millisecond)
	if reads.Load() != 1 {
		t.Fatalf("idle projection scans=%d", reads.Load())
	}
	if _, e = s.AddWorkspace(Admin, Workspace{Name: "newfixture", Root: t.TempDir()}); e != nil {
		t.Fatal(e)
	}
	wait(a, 2)
	wait(b, 2)
	wait(c, 2)
	if reads.Load() != 2 {
		t.Fatalf("3 subscribers read %d projections for 2 commits", reads.Load())
	}
	a.Close()
	b.Close()
	s.ConsoleEvents.mu.Lock()
	remaining := s.ConsoleEvents.run != nil && s.ConsoleEvents.run.refs == 1
	s.ConsoleEvents.mu.Unlock()
	if !remaining {
		t.Fatal("observer lost remaining subscriber")
	}
	c.Close()
	s.ConsoleEvents.mu.Lock()
	stopped := s.ConsoleEvents.run == nil
	s.ConsoleEvents.mu.Unlock()
	if !stopped {
		t.Fatal("observer retained without subscribers")
	}
	t.Log("three subscriptions share one projection per revision; no idle rescans; final close stops observer")
}
