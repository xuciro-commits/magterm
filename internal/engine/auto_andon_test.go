package engine

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestAutoAndonFiveDomainsPositiveNegativeMatrix(t *testing.T) {
	s, _, p, _ := setupAXTestStore(t)

	now := time.Date(2026, 12, 5, 10, 0, 0, 0, time.UTC)
	andon := NewAutoAndon(s, AutoAndonConfig{
		SurfaceThreshold: 2,
		Cooldown:         10 * time.Minute,
		Now:              func() time.Time { return now },
	})

	type domainMatrix struct {
		domain      string
		posSamples  int
		posHits     int
		negSamples  int
		negFalsePos int
	}
	results := map[string]*domainMatrix{}
	for _, d := range []string{"tool_edit", "long_poll", "discovery", "collab_flow", "exec_chain"} {
		results[d] = &domainMatrix{domain: d}
	}

	observe := func(ev RouteFinishEvent) uint64 {
		before := andon.Stats().SignalsDetected
		andon.Observe(ev)
		return andon.Stats().SignalsDetected - before
	}

	// --- Domain 1: tool_edit ---
	// Negative 1: single expected exec_nonzero (e.g. grep exit 1) -> must NOT fire.
	results["tool_edit"].negSamples++
	if delta := observe(RouteFinishEvent{
		Actor: p.Name, WorkerID: "w_neg1", ConnScope: "c1", Confirmed: true,
		Node: "local", Tool: "exec", Kind: "execute", ErrClass: "exec_nonzero", ArgumentBytes: 64,
		Started: now.UnixMilli(), Ended: now.UnixMilli(),
	}); delta != 0 {
		results["tool_edit"].negFalsePos++
		t.Fatalf("tool_edit false positive on single exec_nonzero: delta=%d", delta)
	}
	// Negative 2: 4 consecutive short grep/test non-zero exits (ArgumentBytes=64) -> must NOT infer edit friction!
	results["tool_edit"].negSamples++
	for i := 0; i < 4; i++ {
		now = now.Add(2 * time.Second)
		if delta := observe(RouteFinishEvent{
			Actor: p.Name, WorkerID: "w_grep", ConnScope: "c_grep", Confirmed: true,
			Node: "local", Tool: "exec", Kind: "execute", ErrClass: "exec_nonzero", ArgumentBytes: 64,
			Started: now.UnixMilli(), Ended: now.UnixMilli(),
		}); delta != 0 {
			results["tool_edit"].negFalsePos++
			t.Fatalf("tool_edit false positive on repeated short grep/test non-zero: step=%d", i)
		}
	}
	// Negative 3: normal multi-step ok workflow (4 ok commands) -> must NOT fire.
	results["tool_edit"].negSamples++
	for i := 0; i < 4; i++ {
		now = now.Add(2 * time.Second)
		if delta := observe(RouteFinishEvent{
			Actor: p.Name, WorkerID: "w_neg2", ConnScope: "c2", Confirmed: true,
			Node: "local", Tool: "exec", Kind: "execute", ErrClass: "ok", ArgumentBytes: 512,
			Started: now.UnixMilli(), Ended: now.UnixMilli(),
		}); delta != 0 {
			results["tool_edit"].negFalsePos++
			t.Fatalf("tool_edit false positive on normal ok workflow: delta=%d", delta)
		}
	}
	// Positive 1: 2 heavy-payload (ArgumentBytes >= 256) failed execute calls + 1 ok recovery -> MUST fire once (no overlap double-count).
	results["tool_edit"].posSamples++
	for i, ec := range []string{"exec_nonzero", "exec_nonzero", "ok"} {
		now = now.Add(3 * time.Second)
		delta := observe(RouteFinishEvent{
			Actor: p.Name, WorkerID: "w_edit", ConnScope: "c_edit", Confirmed: true,
			Node: "local", Tool: "exec", Kind: "execute", ErrClass: ec,
			ArgumentBytes: 380, TextBytes: 240, DurationUs: 5000,
			Started: now.UnixMilli(), Ended: now.UnixMilli(),
		})
		if i < 2 && delta != 0 {
			t.Fatalf("tool_edit fired prematurely at step %d", i)
		}
		if i == 2 && delta > 0 {
			results["tool_edit"].posHits++
		}
	}
	// Immediately following ok call MUST NOT double-count the already-consumed failure window!
	now = now.Add(2 * time.Second)
	if delta := observe(RouteFinishEvent{
		Actor: p.Name, WorkerID: "w_edit", ConnScope: "c_edit", Confirmed: true,
		Node: "local", Tool: "exec", Kind: "execute", ErrClass: "ok", ArgumentBytes: 380,
		Started: now.UnixMilli(), Ended: now.UnixMilli(),
	}); delta != 0 {
		t.Fatalf("tool_edit double-counted overlapping window on subsequent ok call")
	}

	// Negative 4: spaced-out (>45s apart) heavy-payload non-zero exits (normal long compile/test) -> must NOT fire.
	results["tool_edit"].negSamples++
	for i := 0; i < 3; i++ {
		now = now.Add(50 * time.Second)
		if delta := observe(RouteFinishEvent{
			Actor: p.Name, WorkerID: "w_slow_heavy", ConnScope: "c_sh", Confirmed: true,
			Node: "local", Tool: "exec", Kind: "execute", ErrClass: "exec_nonzero", ArgumentBytes: 400,
			Started: now.UnixMilli(), Ended: now.UnixMilli(),
		}); delta != 0 {
			results["tool_edit"].negFalsePos++
			t.Fatalf("tool_edit false positive on spaced-out heavy commands")
		}
	}

	// --- Domain 2: long_poll ---
	// Negative 1: short incremental pages (TextBytes = 400 > 320) -> must NOT fire.
	results["long_poll"].negSamples++
	for i := 0; i < 5; i++ {
		now = now.Add(time.Second)
		if delta := observe(RouteFinishEvent{
			Actor: p.Name, WorkerID: "w_short_page", ConnScope: "c_sp", Confirmed: true,
			Node: "local", Tool: "io", Kind: "resume", Handle: "job_short_page",
			State: "running", WaitedMs: 10, TextBytes: 400,
			Started: now.UnixMilli(), Ended: now.UnixMilli(),
		}); delta != 0 {
			results["long_poll"].negFalsePos++
			t.Fatalf("long_poll false positive on short incremental page")
		}
	}
	// Negative 2: normal pagination (large TextBytes >= 512) -> must NOT fire.
	results["long_poll"].negSamples++
	for i := 0; i < 5; i++ {
		now = now.Add(time.Second)
		if delta := observe(RouteFinishEvent{
			Actor: p.Name, WorkerID: "w_page", ConnScope: "c_page", Confirmed: true,
			Node: "local", Tool: "io", Kind: "resume", Handle: "job_page",
			State: "running", WaitedMs: 10, TextBytes: 2048,
			Started: now.UnixMilli(), Ended: now.UnixMilli(),
		}); delta != 0 {
			results["long_poll"].negFalsePos++
			t.Fatalf("long_poll false positive on normal pagination")
		}
	}
	// Negative 2: proper blocking wait (WaitedMs >= 500) -> must NOT fire.
	results["long_poll"].negSamples++
	for i := 0; i < 5; i++ {
		now = now.Add(2 * time.Second)
		if delta := observe(RouteFinishEvent{
			Actor: p.Name, WorkerID: "w_wait", ConnScope: "c_wait", Confirmed: true,
			Node: "local", Tool: "io", Kind: "resume", Handle: "job_wait",
			State: "running", WaitedMs: 3000, TextBytes: 220,
			Started: now.UnixMilli(), Ended: now.UnixMilli(),
		}); delta != 0 {
			results["long_poll"].negFalsePos++
			t.Fatalf("long_poll false positive on blocking status wait")
		}
	}
	// Positive 1: 4 rapid hot polls with realistic Magterm ~220B header-only responses and low wait -> MUST fire.
	results["long_poll"].posSamples++
	for i := 0; i < 4; i++ {
		now = now.Add(time.Second)
		delta := observe(RouteFinishEvent{
			Actor: p.Name, WorkerID: "w_poll", ConnScope: "c_poll", Confirmed: true,
			Node: "local", Tool: "io", Kind: "resume", Handle: "job_hot",
			State: "running", WaitedMs: 20, TextBytes: 220, ArgumentBytes: 40,
			Started: now.UnixMilli(), Ended: now.UnixMilli(),
		})
		if i == 3 && delta > 0 {
			results["long_poll"].posHits++
		}
	}

	// --- Domain 3: discovery ---
	results["discovery"].negSamples++
	for _, op := range []string{"discover", "inspect"} {
		now = now.Add(time.Second)
		if delta := observe(RouteFinishEvent{
			Actor: p.Name, WorkerID: "w_disc_ok", ConnScope: "c_d1", Confirmed: true,
			Node: "local", Tool: "nodes", Kind: op, Capability: "catalog", Operation: op, ErrClass: "ok",
			Started: now.UnixMilli(), Ended: now.UnixMilli(),
		}); delta != 0 {
			results["discovery"].negFalsePos++
			t.Fatalf("discovery false positive on normal %s", op)
		}
	}
	results["discovery"].negSamples++
	if delta := observe(RouteFinishEvent{
		Actor: p.Name, WorkerID: "w_disc_single", ConnScope: "c_d2", Confirmed: true,
		Node: "local", Tool: "nodes", Kind: "inspect", Capability: "catalog", Operation: "describe", ErrClass: "invalid_arg",
		Started: now.UnixMilli(), Ended: now.UnixMilli(),
	}); delta != 0 {
		results["discovery"].negFalsePos++
		t.Fatalf("discovery false positive on single typo")
	}
	results["discovery"].posSamples++
	for i := 0; i < 2; i++ {
		now = now.Add(5 * time.Second)
		delta := observe(RouteFinishEvent{
			Actor: p.Name, WorkerID: "w_disc_pos", ConnScope: "c_d3", Confirmed: true,
			Node: "local", Tool: "nodes", Kind: "discover", Capability: "catalog", Operation: "search", ErrClass: "invalid_arg",
			Started: now.UnixMilli(), Ended: now.UnixMilli(),
		})
		if i == 1 && delta > 0 {
			results["discovery"].posHits++
		}
	}

	// --- Domain 4: collab_flow ---
	results["collab_flow"].negSamples++
	for _, op := range []string{"inbox", "reply", "ack"} {
		now = now.Add(time.Second)
		if delta := observe(RouteFinishEvent{
			Actor: p.Name, WorkerID: "w_col_ok", ConnScope: "c_col1", Confirmed: true,
			Node: "local", Tool: "exec", Kind: "control", Capability: "collab", Operation: op,
			ErrClass: "ok", TextBytes: 320,
			Started: now.UnixMilli(), Ended: now.UnixMilli(),
		}); delta != 0 {
			results["collab_flow"].negFalsePos++
			t.Fatalf("collab_flow false positive on normal %s", op)
		}
	}
	results["collab_flow"].posSamples++
	for i := 0; i < 2; i++ {
		now = now.Add(4 * time.Second)
		delta := observe(RouteFinishEvent{
			Actor: p.Name, WorkerID: "w_col_pos", ConnScope: "c_col2", Confirmed: true,
			Node: "local", Tool: "exec", Kind: "control", Capability: "collab", Operation: "reply",
			ErrClass: "conflict",
			Started:  now.UnixMilli(), Ended: now.UnixMilli(),
		})
		if i == 1 && delta > 0 {
			results["collab_flow"].posHits++
		}
	}

	// --- Domain 5: exec_chain ---
	results["exec_chain"].negSamples++
	if delta := observe(RouteFinishEvent{
		Actor: p.Name, WorkerID: "w_cancel", ConnScope: "c_can", Confirmed: true,
		Node: "local", Tool: "exec", Kind: "execute", State: "cancelled", ErrClass: "timeout",
		Started: now.UnixMilli(), Ended: now.UnixMilli(),
	}); delta != 0 {
		results["exec_chain"].negFalsePos++
		t.Fatalf("exec_chain false positive on user-cancelled job")
	}
	// Positive 1: high-impact lost disconnect -> MUST surface with HONEST count=1 (never fabricated count=2).
	results["exec_chain"].posSamples++
	if delta := observe(RouteFinishEvent{
		Actor: p.Name, WorkerID: "w_lost", ConnScope: "c_lost", Confirmed: true,
		Node: "local", Tool: "exec", Kind: "execute", State: "lost", ErrClass: "internal",
		Started: now.UnixMilli(), Ended: now.UnixMilli(),
	}); delta > 0 {
		results["exec_chain"].posHits++
	}
	if n := andon.FlushNow(context.Background()); n != 1 {
		t.Fatalf("expected high-impact lost to flush immediately, got %d", n)
	}
	list, err := s.ListAXObservations(Admin, AXQueryFilter{})
	if err != nil || list.Total != 1 {
		t.Fatalf("expected 1 persisted lost observation, got total=%d err=%v", list.Total, err)
	}
	if !strings.Contains(list.Items[0].AgentReport.Body, "累计触发 1 次") {
		t.Fatalf("high-impact lost fabricated count instead of honest count=1: %s", list.Items[0].AgentReport.Body)
	}

	// Cross-session isolation + coverage gap check.
	for i, wid := range []string{"w_iso_a", "w_iso_b", "w_iso_c"} {
		now = now.Add(time.Second)
		if delta := observe(RouteFinishEvent{
			Actor: p.Name, WorkerID: wid, ConnScope: fmt.Sprintf("c_iso_%d", i), Confirmed: true,
			Node: "local", Tool: "exec", Kind: "execute", ErrClass: "exec_nonzero", ArgumentBytes: 400,
			Started: now.UnixMilli(), Ended: now.UnixMilli(),
		}); delta != 0 {
			t.Fatalf("cross-session misattribution detected for %s", wid)
		}
	}
	beforeGap := andon.Stats().CoverageGapUnknown
	observe(RouteFinishEvent{
		Actor: p.Name, WorkerID: "", ConnScope: "mux_shared", Confirmed: false,
		Node: "local", Tool: "exec", Kind: "execute", State: "lost",
		Started: now.UnixMilli(), Ended: now.UnixMilli(),
	})
	if andon.Stats().CoverageGapUnknown != beforeGap+1 {
		t.Fatalf("expected CoverageGapUnknown to increment on unconfirmed mux_ bridge")
	}

	for _, d := range []string{"tool_edit", "long_poll", "discovery", "collab_flow", "exec_chain"} {
		m := results[d]
		t.Logf("domain=%s pos=%d/%d neg_fp=%d/%d", m.domain, m.posHits, m.posSamples, m.negFalsePos, m.negSamples)
		if m.posHits != m.posSamples || m.negFalsePos != 0 {
			t.Fatalf("matrix failure for %s: %+v", d, m)
		}
	}
}

func TestAutoAndonIncrementalMergeEvictionNodeRevocationAndRequeue(t *testing.T) {
	s, dir, p, wsRoot := setupAXTestStore(t)

	// Add a second registered node to verify real node persistence & node-grant revocation.
	if _, err := s.AddNode(Admin, NodeCreate{Name: "edge1", Label: "Edge 1", Mode: "ssh", SSHTarget: "user@example.com"}); err != nil {
		t.Fatal(err)
	}
	if err := s.EditClientWithGrants(Admin, p.Name, p.Name, "ws", &ClientGrants{
		AllowPTY:     true,
		AllowedNodes: []string{"local", "edge1"},
	}); err != nil {
		t.Fatal(err)
	}

	now := time.Date(2026, 12, 5, 11, 0, 0, 0, time.UTC)
	andon := NewAutoAndon(s, AutoAndonConfig{
		SurfaceThreshold: 2,
		Cooldown:         5 * time.Minute,
		MaxPendingFlush:  4,
		BatchSize:        2,
		MaxFlushRetries:  2,
		Now:              func() time.Time { return now },
	})

	triggerDiscovery := func(worker, node string) {
		for i := 0; i < 2; i++ {
			now = now.Add(2 * time.Second)
			andon.Observe(RouteFinishEvent{
				Actor: p.Name, WorkerID: worker, ConnScope: "c_" + worker, Confirmed: true,
				Node: node, Tool: "nodes", Kind: "discover", Capability: "catalog", Operation: "search",
				ErrClass: "invalid_arg", ArgumentBytes: 80, TextBytes: 160, DurationUs: 1500,
				Started: now.UnixMilli(), Ended: now.UnixMilli(),
			})
		}
	}

	// 1) Trigger twice on edge1 -> flushes deltaCount=2.
	triggerDiscovery("w1", "edge1")
	triggerDiscovery("w2", "edge1")
	if n := andon.FlushNow(context.Background()); n != 1 {
		t.Fatalf("expected 1 flushed at threshold, got %d", n)
	}

	// 2) Simulate in-memory bucket eviction, then trigger 2 more times on edge1 after cooldown.
	// Incremental DB merge MUST produce count=4 (2 + 2), NOT overwrite with 2!
	andon.mu.Lock()
	andon.buckets = make(map[string]*andonBucket)
	andon.mu.Unlock()
	now = now.Add(6 * time.Minute)
	triggerDiscovery("w3", "edge1")
	triggerDiscovery("w4", "edge1")
	if n := andon.FlushNow(context.Background()); n != 1 {
		t.Fatalf("expected 1 incremental merge flush after eviction, got %d", n)
	}

	list, err := s.ListAXObservations(Admin, AXQueryFilter{})
	if err != nil || list.Total != 1 {
		t.Fatalf("expected 1 deduplicated row, got total=%d err=%v", list.Total, err)
	}
	obs := list.Items[0]
	if obs.GatewayContext.Node != "edge1" || !strings.Contains(obs.AgentReport.Body, "累计触发 4 次") {
		t.Fatalf("expected real node edge1 and incremental count 4, got node=%s body=%s", obs.GatewayContext.Node, obs.AgentReport.Body)
	}

	// 3) Owner promotes to memo (no auto-memo beforehand).
	memosBefore, err := s.ListMemos(Admin, MemoListFilter{})
	if err != nil || len(memosBefore.Items) != 0 {
		t.Fatalf("expected 0 auto-created memos, got %d err=%v", len(memosBefore.Items), err)
	}
	promotedObs, memo, reused, err := s.PromoteAXObservation(context.Background(), Admin, obs.ID, MemoAddInput{
		Title: "修复 catalog/search 参数契约漂移", Body: "核验安灯证据", Workspace: "ws", Node: "edge1", Cwd: wsRoot,
	})
	if err != nil || reused || promotedObs.OwnerTriage.Status != "accepted" || promotedObs.OwnerTriage.ResolutionRef != memo.ID {
		t.Fatalf("PromoteAXObservation failed: %+v %+v %v %v", promotedObs, memo, reused, err)
	}

	// 4) FlushNow canceled-context requeue test: queued items MUST NOT be lost on timeout!
	andon.RegisterDetector("requeue_test", func(ev RouteFinishEvent, _ []RouteFinishEvent) *AndonSignal {
		if ev.Capability == "human" {
			return &AndonSignal{Domain: "requeue_test", SignatureHint: ev.Handle, Kind: "noise", Summary: "requeue", HighImpact: true}
		}
		return nil
	})
	for i := 0; i < 3; i++ {
		now = now.Add(time.Second)
		andon.Observe(RouteFinishEvent{
			Actor: p.Name, WorkerID: "w_rq", ConnScope: "c_rq", Confirmed: true,
			Node: "edge1", Tool: "exec", Kind: "control", Capability: "human", Handle: fmt.Sprintf("rq_%d", i),
			Started: now.UnixMilli(), Ended: now.UnixMilli(),
		})
	}
	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	if n := andon.FlushNow(canceledCtx); n != 0 {
		t.Fatalf("expected 0 flushed under canceled ctx, got %d", n)
	}
	stAfterCancel := andon.Stats()
	if stAfterCancel.PendingFlush != 3 || stAfterCancel.FlushRequeued < 2 {
		t.Fatalf("expected all 3 items preserved via bounded requeue, got %+v", stAfterCancel)
	}

	// 5) Real-time node grant revocation (client NOT revoked, only edge1 removed from AllowedNodes!).
	if err := s.EditClientWithGrants(Admin, p.Name, p.Name, "ws", &ClientGrants{
		AllowPTY:     true,
		AllowedNodes: []string{"local"},
	}); err != nil {
		t.Fatal(err)
	}
	if n := andon.FlushNow(context.Background()); n != 0 {
		t.Fatalf("expected 0 flushed after edge1 grant revoked, got %d", n)
	}
	if st := andon.Stats(); st.DroppedRevoked != 3 {
		t.Fatalf("expected 3 dropped due to node grant revocation, got %+v", st)
	}

	// 6) Crash recovery reloads real node ("edge1") and real persisted count (4).
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s2, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer s2.Close()
	s2.Andon.mu.Lock()
	bKey, _ := autoAndonKeys(p.Name, "edge1", "discovery", "catalog/search:invalid_arg")
	reloaded := s2.Andon.buckets[bKey]
	s2.Andon.mu.Unlock()
	if reloaded == nil || reloaded.node != "edge1" || reloaded.totalCount != 4 {
		t.Fatalf("expected crash recovery to restore real node edge1 & count 4, got %+v", reloaded)
	}
}

func TestAutoAndonStoreHookIntegration(t *testing.T) {
	s, _, p, _ := setupAXTestStore(t)

	var called atomic.Int64
	s.Andon.RegisterDetector("hook_probe", func(ev RouteFinishEvent, _ []RouteFinishEvent) *AndonSignal {
		called.Add(1)
		return nil
	})
	id := s.Routes.Begin(p.Name, "local", "exec")
	s.Routes.BindAXScope(id, "w_hook", "c_hook", true, "collab", "board")
	s.Routes.Finish(id, RouteCompletion{Kind: "control", ArgumentBytes: 32, TextBytes: 64})
	if called.Load() != 1 {
		t.Fatalf("expected Store RouteTrace finish hook to invoke AutoAndon.Observe once, got %d", called.Load())
	}
	raw, _ := json.Marshal(s.Andon.Stats())
	if !strings.Contains(string(raw), `"observed_events":1`) {
		t.Fatalf("unexpected stats JSON: %s", raw)
	}
}

func TestAutoAndonBucketHardCapInFlightUnsentEvictionAndTransientSQL(t *testing.T) {
	s, _, p, _ := setupAXTestStore(t)
	now := time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)
	andon := NewAutoAndon(s, AutoAndonConfig{
		MaxBuckets:       2,
		MaxPendingFlush:  4,
		SurfaceThreshold: 2,
		MaxFlushRetries:  2,
		Now:              func() time.Time { return now },
	})
	andon.RegisterDetector("cap_test", func(ev RouteFinishEvent, _ []RouteFinishEvent) *AndonSignal {
		if ev.Capability == "human" {
			return &AndonSignal{
				Domain: "cap_test", SignatureHint: ev.Handle, Kind: "noise",
				Summary: "cap test", HighImpact: ev.Operation == "ask",
			}
		}
		return nil
	})

	// 1) Fill 2 buckets, both queued (HighImpact -> immediately queued). 3rd distinct bucket MUST be dropped without exceeding MaxBuckets=2.
	for i := 0; i < 2; i++ {
		now = now.Add(time.Second)
		andon.Observe(RouteFinishEvent{
			Actor: p.Name, WorkerID: "w_cap", ConnScope: "c_cap", Confirmed: true,
			Node: "local", Tool: "exec", Kind: "control", Capability: "human", Operation: "ask",
			Handle: fmt.Sprintf("q_%d", i), Started: now.UnixMilli(), Ended: now.UnixMilli(),
		})
	}
	now = now.Add(time.Second)
	andon.Observe(RouteFinishEvent{
		Actor: p.Name, WorkerID: "w_cap", ConnScope: "c_cap", Confirmed: true,
		Node: "local", Tool: "exec", Kind: "control", Capability: "human", Operation: "ask",
		Handle: "q_overflow", Started: now.UnixMilli(), Ended: now.UnixMilli(),
	})
	st := andon.Stats()
	if st.BucketsActive != 2 || st.DroppedBucketCapacity != 1 {
		t.Fatalf("expected hard cap BucketsActive=2 and DroppedBucketCapacity=1, got %+v", st)
	}

	// 2) Flush the 2 queued buckets, then insert 2 unqueued unsent-delta buckets + evict 1 -> EvictedUnsentDelta must increment.
	if n := andon.FlushNow(context.Background()); n != 2 {
		t.Fatalf("expected 2 flushed, got %d", n)
	}
	andon.mu.Lock()
	andon.buckets = make(map[string]*andonBucket)
	andon.mu.Unlock()
	for i := 0; i < 3; i++ {
		now = now.Add(time.Second)
		andon.Observe(RouteFinishEvent{
			Actor: p.Name, WorkerID: "w_cap", ConnScope: "c_cap", Confirmed: true,
			Node: "local", Tool: "exec", Kind: "control", Capability: "human", Operation: "confirm",
			Handle: fmt.Sprintf("u_%d", i), Started: now.UnixMilli(), Ended: now.UnixMilli(),
		})
	}
	st2 := andon.Stats()
	if st2.BucketsActive != 2 || st2.EvictedUnsentDelta != 1 {
		t.Fatalf("expected BucketsActive=2 and EvictedUnsentDelta=1, got %+v", st2)
	}

	// 3) Transient SQL error (closed DB) MUST increment FlushFailed & requeue, NEVER DroppedRevoked.
	now = now.Add(time.Second)
	andon.Observe(RouteFinishEvent{
		Actor: p.Name, WorkerID: "w_cap", ConnScope: "c_cap", Confirmed: true,
		Node: "local", Tool: "exec", Kind: "control", Capability: "human", Operation: "ask",
		Handle: "sql_err_case", Started: now.UnixMilli(), Ended: now.UnixMilli(),
	})
	_ = s.DB.Close()
	if n := andon.FlushNow(context.Background()); n != 0 {
		t.Fatalf("expected 0 flushed on closed DB, got %d", n)
	}
	st3 := andon.Stats()
	if st3.FlushFailed == 0 || st3.DroppedRevoked != 0 {
		t.Fatalf("transient SQL error misclassified as revoked: %+v", st3)
	}
}

func BenchmarkComputeWorkerHUD(b *testing.B) {
	dir := b.TempDir()
	s, err := Open(dir)
	if err != nil {
		b.Fatal(err)
	}
	defer s.Close()
	wsRoot := b.TempDir()
	if _, err := s.AddWorkspace(Admin, Workspace{Name: "ws", Root: wsRoot}); err != nil {
		b.Fatal(err)
	}
	tok, err := s.NewClientWithGrants(Admin, "gemini", "ws", DefaultClientGrants())
	if err != nil {
		b.Fatal(err)
	}
	p, err := s.Auth(tok, "")
	if err != nil {
		b.Fatal(err)
	}
	s.CollabConnHeartbeat(p.Name, "c_bench")
	w := s.TouchWorker(p, CollabTouchInput{SessionKey: "c_bench", Cwd: wsRoot, ExplicitCwd: true, Task: "bench"})
	for i := 0; i < 10; i++ {
		_, _, _ = s.SendCollabMessage(Admin, "owner", CollabSendSpec{To: w.ID, Kind: "task", Body: fmt.Sprintf("task %d", i)})
	}
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_ = s.ComputeWorkerHUD(p, w, nil, "")
	}
}
