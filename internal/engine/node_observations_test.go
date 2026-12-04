package engine

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestFleetSharesActualProbeAndInvalidatesConfig(t *testing.T) {
	s, e := Open(t.TempDir())
	if e != nil {
		t.Fatal(e)
	}
	defer s.Close()
	var runtimes, workspaces atomic.Int32
	release := make(chan struct{})
	remote := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/runtime":
			runtimes.Add(1)
			select {
			case <-release:
			case <-r.Context().Done():
				return
			}
			fmt.Fprint(w, `{"hostname":"fixture","os":"linux"}`)
		case "/api/v1/workspaces":
			workspaces.Add(1)
			fmt.Fprint(w, `[{"name":"remote","root":"/tmp"}]`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer remote.Close()
	n, e := s.AddNode(Admin, NodeCreate{Name: "observed", Mode: "direct", URL: remote.URL, Token: "fixture-only"})
	if e != nil {
		t.Fatal(e)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	var wg sync.WaitGroup
	for i := 0; i < 20; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			v, e := s.FleetViews(ctx, Admin, "")
			if e != nil || len(v) != 2 || !v[1].Online || v[1].ObservedAt == 0 {
				t.Errorf("invalid observation: %v", e)
			}
		}()
	}
	for {
		s.nodeObservations.mu.Lock()
		f := s.nodeObservations.entries[n.Name]
		ready := f != nil && f.waiters == 20
		s.nodeObservations.mu.Unlock()
		if ready {
			break
		}
		select {
		case <-ctx.Done():
			close(release)
			wg.Wait()
			t.Fatal("waiters did not coalesce")
		case <-time.After(time.Millisecond):
		}
	}
	close(release)
	wg.Wait()
	if runtimes.Load() != 1 || workspaces.Load() != 1 {
		t.Fatalf("20 fleet reads made %d runtime, %d workspace requests", runtimes.Load(), workspaces.Load())
	}
	// Three independent subsequent console reads use the same short-lived fact.
	for i := 0; i < 3; i++ {
		if _, e = s.FleetViews(ctx, Admin, ""); e != nil {
			t.Fatal(e)
		}
	}
	if runtimes.Load() != 1 {
		t.Fatal("warm observation re-probed")
	}
	fresh, e := s.UpdateNode(Admin, n.Name, NodeCreate{Mode: "direct", URL: remote.URL, Label: "new label"})
	if e != nil {
		t.Fatal(e)
	}
	v := s.observedNode(ctx, fresh, false)
	if !v.Online || v.Label != "new label" || runtimes.Load() != 2 {
		t.Fatal("configuration did not invalidate observation")
	}
	if v = s.observedNode(ctx, n, false); !v.Stale || v.Online {
		t.Fatal("stale config reported online")
	}
	t.Log("20 simultaneous + 3 warm fleet reads: 1 runtime and 1 workspace; config update triggers fresh observation")
}

func TestObservationCancellationDoesNotPoisonOtherWaiters(t *testing.T) {
	var cache observationCache[Node, int]
	n := Node{Name: "fixture", Identity: "test"}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	first, stop := context.WithCancel(ctx)
	defer stop()
	var calls atomic.Int32
	release := make(chan struct{})
	load := func(work context.Context) (int, time.Duration, error) {
		calls.Add(1)
		select {
		case <-release:
			return 42, time.Second, nil
		case <-work.Done():
			return 0, 0, work.Err()
		}
	}
	done := make(chan error, 1)
	go func() { _, e := cache.get(first, n.Name, n, false, load); done <- e }()
	result := make(chan int, 1)
	go func() {
		v, e := cache.get(ctx, n.Name, n, false, load)
		if e != nil {
			t.Error(e)
		}
		result <- v
	}()
	for {
		cache.mu.Lock()
		f := cache.entries[n.Name]
		ready := f != nil && f.waiters == 2
		cache.mu.Unlock()
		if ready {
			break
		}
		select {
		case <-ctx.Done():
			t.Fatal("no shared flight")
		case <-time.After(time.Millisecond):
		}
	}
	stop()
	if e := <-done; e != context.Canceled {
		t.Fatal(e)
	}
	close(release)
	if v := <-result; v != 42 || calls.Load() != 1 {
		t.Fatal("shared flight cancelled")
	}
	cache.invalidate("", true)
	if _, e := cache.get(ctx, n.Name, n, false, load); e == nil {
		t.Fatal("closed cache accepted new probe")
	}
}

func TestSharedRelayHealth(t *testing.T) {
	s, e := Open(t.TempDir())
	if e != nil {
		t.Fatal(e)
	}
	defer s.Close()
	var calls atomic.Int32
	h := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		fmt.Fprint(w, `{"status":"ok","online_agents":3}`)
	}))
	defer h.Close()
	var wg sync.WaitGroup
	for i := 0; i < 3; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			v := s.ObserveRelayHealth(context.Background(), h.URL)
			if !v.Online || v.OnlineAgents != 3 {
				t.Error("bad health view")
			}
		}()
	}
	wg.Wait()
	if calls.Load() != 1 {
		t.Fatalf("three health consumers called %d times", calls.Load())
	}
}

func TestRemoteResponseInvalidatesOnlyNegativeObservation(t *testing.T) {
	s, e := Open(t.TempDir())
	if e != nil {
		t.Fatal(e)
	}
	defer s.Close()
	var online atomic.Bool
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/runtime" {
			calls.Add(1)
			if !online.Load() {
				http.Error(w, "offline", 503)
				return
			}
			fmt.Fprint(w, `{"hostname":"fixture"}`)
			return
		}
		fmt.Fprint(w, `[]`)
	}))
	defer srv.Close()
	n, e := s.AddNode(Admin, NodeCreate{Name: "wake", Mode: "direct", URL: srv.URL, Token: "fixture-only"})
	if e != nil {
		t.Fatal(e)
	}
	ctx := context.Background()
	if s.observedNode(ctx, n, false).Online {
		t.Fatal("expected negative probe")
	}
	online.Store(true)
	if s.observedNode(ctx, n, false).Online {
		t.Fatal("expected cached negative observation")
	}
	s.NoteRemoteNodeResponse(n.Name)
	if !s.observedNode(ctx, n, false).Online {
		t.Fatal("real response must invalidate negative cache")
	}
	s.NoteRemoteNodeResponse(n.Name)
	if !s.observedNode(ctx, n, false).Online || calls.Load() != 2 {
		t.Fatal("positive cache must remain intact")
	}
}
