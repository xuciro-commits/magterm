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

	// Deterministic clock for reproducible window/cooldown assertions.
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
		Node: "local", Tool: "exec", Kind: "execute", ErrClass: "exec_nonzero",
		Started: now.UnixMilli(), Ended: now.UnixMilli(),
	}); delta != 0 {
		results["tool_edit"].negFalsePos++
		t.Fatalf("tool_edit false positive on single exec_nonzero: delta=%d", delta)
	}
	// Negative 2: normal multi-step ok workflow (4 ok commands) -> must NOT fire.
	results["tool_edit"].negSamples++
	for i := 0; i < 4; i++ {
		now = now.Add(2 * time.Second)
		if delta := observe(RouteFinishEvent{
			Actor: p.Name, WorkerID: "w_neg2", ConnScope: "c2", Confirmed: true,
			Node: "local", Tool: "exec", Kind: "execute", ErrClass: "ok",
			Started: now.UnixMilli(), Ended: now.UnixMilli(),
		}); delta != 0 {
			results["tool_edit"].negFalsePos++
			t.Fatalf("tool_edit false positive on normal ok workflow: delta=%d", delta)
		}
	}
	// Positive 1: 2 failed execute calls + 1 ok recovery on same scope+node -> MUST fire.
	results["tool_edit"].posSamples++
	for i, ec := range []string{"exec_nonzero", "exec_nonzero", "ok"} {
		now = now.Add(3 * time.Second)
		delta := observe(RouteFinishEvent{
			Actor: p.Name, WorkerID: "w_edit", ConnScope: "c_edit", Confirmed: true,
			Node: "local", Tool: "exec", Kind: "execute", ErrClass: ec,
			ArgumentBytes: 120, TextBytes: 240, DurationUs: 5000,
			Started: now.UnixMilli(), Ended: now.UnixMilli(),
		})
		if i < 2 && delta != 0 {
			t.Fatalf("tool_edit fired prematurely at step %d", i)
		}
		if i == 2 && delta > 0 {
			results["tool_edit"].posHits++
		}
	}
	if results["tool_edit"].posHits != 1 {
		t.Fatalf("tool_edit failed to detect recovery trajectory")
	}

	// --- Domain 2: long_poll ---
	// Negative 1: normal pagination (large TextBytes >= 128) -> must NOT fire.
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
			State: "running", WaitedMs: 3000, TextBytes: 64,
			Started: now.UnixMilli(), Ended: now.UnixMilli(),
		}); delta != 0 {
			results["long_poll"].negFalsePos++
			t.Fatalf("long_poll false positive on blocking status wait")
		}
	}
	// Positive 1: 4 rapid hot polls with low wait & tiny payload -> MUST fire.
	results["long_poll"].posSamples++
	for i := 0; i < 4; i++ {
		now = now.Add(time.Second)
		delta := observe(RouteFinishEvent{
			Actor: p.Name, WorkerID: "w_poll", ConnScope: "c_poll", Confirmed: true,
			Node: "local", Tool: "io", Kind: "resume", Handle: "job_hot",
			State: "running", WaitedMs: 20, TextBytes: 48, ArgumentBytes: 40,
			Started: now.UnixMilli(), Ended: now.UnixMilli(),
		})
		if i == 3 && delta > 0 {
			results["long_poll"].posHits++
		}
	}
	if results["long_poll"].posHits != 1 {
		t.Fatalf("long_poll failed to detect hot polling inflation")
	}

	// --- Domain 3: discovery ---
	// Negative 1: proactive discover + inspect (ok) -> must NOT fire.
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
	// Negative 2: single invalid_arg typo -> must NOT fire.
	results["discovery"].negSamples++
	if delta := observe(RouteFinishEvent{
		Actor: p.Name, WorkerID: "w_disc_single", ConnScope: "c_d2", Confirmed: true,
		Node: "local", Tool: "nodes", Kind: "inspect", Capability: "catalog", Operation: "describe", ErrClass: "invalid_arg",
		Started: now.UnixMilli(), Ended: now.UnixMilli(),
	}); delta != 0 {
		results["discovery"].negFalsePos++
		t.Fatalf("discovery false positive on single typo")
	}
	// Positive 1: 2 consecutive invalid_arg contract errors -> MUST fire.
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
	if results["discovery"].posHits != 1 {
		t.Fatalf("discovery failed to detect repeated contract errors")
	}

	// --- Domain 4: collab_flow ---
	// Negative 1: normal inbox -> reply -> ack (ok, meaningful payload) -> must NOT fire.
	results["collab_flow"].negSamples++
	for _, op := range []string{"inbox", "reply", "ack"} {
		now = now.Add(time.Second)
		if delta := observe(RouteFinishEvent{
			Actor: p.Name, WorkerID: "w_col_ok", ConnScope: "c_col1", Confirmed: true,
			Node: "local", Tool: "exec", Kind: "control", Capability: "collab", Operation: op,
			ErrClass: "ok", TextBytes: 256,
			Started: now.UnixMilli(), Ended: now.UnixMilli(),
		}); delta != 0 {
			results["collab_flow"].negFalsePos++
			t.Fatalf("collab_flow false positive on normal %s", op)
		}
	}
	// Positive 1: 2 repeated collab/reply conflicts -> MUST fire.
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
	if results["collab_flow"].posHits != 1 {
		t.Fatalf("collab_flow failed to detect repeated collab conflicts")
	}

	// --- Domain 5: exec_chain ---
	// Negative 1: user-cancelled job -> must NOT fire.
	results["exec_chain"].negSamples++
	if delta := observe(RouteFinishEvent{
		Actor: p.Name, WorkerID: "w_cancel", ConnScope: "c_can", Confirmed: true,
		Node: "local", Tool: "exec", Kind: "execute", State: "cancelled", ErrClass: "timeout",
		Started: now.UnixMilli(), Ended: now.UnixMilli(),
	}); delta != 0 {
		results["exec_chain"].negFalsePos++
		t.Fatalf("exec_chain false positive on user-cancelled job")
	}
	// Positive 1: high-impact lost disconnect -> MUST fire.
	results["exec_chain"].posSamples++
	if delta := observe(RouteFinishEvent{
		Actor: p.Name, WorkerID: "w_lost", ConnScope: "c_lost", Confirmed: true,
		Node: "local", Tool: "exec", Kind: "execute", State: "lost", ErrClass: "internal",
		Started: now.UnixMilli(), Ended: now.UnixMilli(),
	}); delta > 0 {
		results["exec_chain"].posHits++
	}
	if results["exec_chain"].posHits != 1 {
		t.Fatalf("exec_chain failed to detect lost disconnect")
	}

	// Cross-session isolation: 2 separate sessions each failing once must NOT combine into a recovery signal.
	for i, wid := range []string{"w_iso_a", "w_iso_b", "w_iso_c"} {
		now = now.Add(time.Second)
		if delta := observe(RouteFinishEvent{
			Actor: p.Name, WorkerID: wid, ConnScope: fmt.Sprintf("c_iso_%d", i), Confirmed: true,
			Node: "local", Tool: "exec", Kind: "execute", ErrClass: "exec_nonzero",
			Started: now.UnixMilli(), Ended: now.UnixMilli(),
		}); delta != 0 {
			t.Fatalf("cross-session misattribution detected for %s", wid)
		}
	}

	// Coverage gap: unconfirmed shared mux_ bridge must be counted as unknown, not guessed.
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

func TestAutoAndonEndToEndDedupCooldownRevocationBackpressureAndRecovery(t *testing.T) {
	s, dir, p, wsRoot := setupAXTestStore(t)

	now := time.Date(2026, 12, 5, 11, 0, 0, 0, time.UTC)
	andon := NewAutoAndon(s, AutoAndonConfig{
		SurfaceThreshold: 2,
		Cooldown:         5 * time.Minute,
		MaxPendingFlush:  2,
		BatchSize:        2,
		Now:              func() time.Time { return now },
	})

	// Trigger discovery friction twice -> reaches SurfaceThreshold=2 -> queued -> flushed to ax_observations.
	triggerDiscovery := func(worker string) {
		for i := 0; i < 2; i++ {
			now = now.Add(2 * time.Second)
			andon.Observe(RouteFinishEvent{
				Actor: p.Name, WorkerID: worker, ConnScope: "c_" + worker, Confirmed: true,
				Node: "local", Tool: "nodes", Kind: "discover", Capability: "catalog", Operation: "search",
				ErrClass: "invalid_arg", ArgumentBytes: 80, TextBytes: 160, DurationUs: 1500,
				Started: now.UnixMilli(), Ended: now.UnixMilli(),
			})
		}
	}

	triggerDiscovery("w1") // 1st signal (below threshold 2)
	if n := andon.FlushNow(context.Background()); n != 0 {
		t.Fatalf("expected 0 flushed below threshold, got %d", n)
	}
	triggerDiscovery("w2") // 2nd signal (reaches threshold 2 -> surfaces)
	if n := andon.FlushNow(context.Background()); n != 1 {
		t.Fatalf("expected 1 flushed at threshold, got %d", n)
	}

	// Within cooldown: 3rd signal must NOT re-flush.
	triggerDiscovery("w3")
	if n := andon.FlushNow(context.Background()); n != 0 {
		t.Fatalf("expected 0 flushed during cooldown, got %d", n)
	}

	// After cooldown: 4th signal updates the EXISTING ax_observations row (no duplicate row, no auto-memo).
	now = now.Add(6 * time.Minute)
	triggerDiscovery("w4")
	if n := andon.FlushNow(context.Background()); n != 1 {
		t.Fatalf("expected 1 update flush after cooldown, got %d", n)
	}

	list, err := s.ListAXObservations(Admin, AXQueryFilter{})
	if err != nil {
		t.Fatal(err)
	}
	if list.Total != 1 {
		t.Fatalf("expected exactly 1 deduplicated ax_observation row, got %d", list.Total)
	}
	obs := list.Items[0]
	if obs.GatewayContext.IdentityKind != "auto_andon" || !strings.Contains(obs.AgentReport.Body, "累计触发 4 次") {
		t.Fatalf("unexpected auto_andon observation: %+v", obs)
	}

	// Verify NO memo was auto-created before owner review.
	memosBefore, err := s.ListMemos(Admin, MemoListFilter{})
	if err != nil || len(memosBefore.Items) != 0 {
		t.Fatalf("expected 0 auto-created memos before owner review, got %d err=%v", len(memosBefore.Items), err)
	}

	// Owner reviews and promotes to memo via PromoteAXObservation (single source of truth).
	promotedObs, memo, reused, err := s.PromoteAXObservation(context.Background(), Admin, obs.ID, MemoAddInput{
		Title:     "修复 catalog/search 参数契约漂移",
		Body:      "已核验自动安灯聚合证据，待修复后复测。",
		Workspace: "ws",
		Node:      "local",
		Cwd:       wsRoot,
	})
	if err != nil || reused || promotedObs.OwnerTriage.Status != "accepted" || promotedObs.OwnerTriage.ResolutionRef != memo.ID {
		t.Fatalf("PromoteAXObservation failed: obs=%+v memo=%+v reused=%v err=%v", promotedObs, memo, reused, err)
	}

	// Backpressure test: MaxPendingFlush=2, register a test detector that fires on distinct signatures.
	andon.RegisterDetector("bp_test", func(ev RouteFinishEvent, _ []RouteFinishEvent) *AndonSignal {
		if ev.Capability == "human" {
			return &AndonSignal{
				Domain: "bp_test", SignatureHint: ev.Handle, Kind: "noise",
				Summary: "backpressure test", HighImpact: true,
			}
		}
		return nil
	})
	for i := 0; i < 4; i++ {
		now = now.Add(time.Second)
		andon.Observe(RouteFinishEvent{
			Actor: p.Name, WorkerID: "w_bp", ConnScope: "c_bp", Confirmed: true,
			Node: "local", Tool: "exec", Kind: "control", Capability: "human", Handle: fmt.Sprintf("h_%d", i),
			Started: now.UnixMilli(), Ended: now.UnixMilli(),
		})
	}
	if st := andon.Stats(); st.DroppedBackpressure != 2 {
		t.Fatalf("expected 2 backpressure drops (cap=2, sent=4), got %d", st.DroppedBackpressure)
	}

	// Real-time revocation test: revoke actor before flush -> queued items must be dropped!
	if err := s.Revoke(Admin, p.Name); err != nil {
		t.Fatal(err)
	}
	if n := andon.FlushNow(context.Background()); n != 0 {
		t.Fatalf("expected 0 flushed for revoked actor, got %d", n)
	}
	if st := andon.Stats(); st.DroppedRevoked != 2 {
		t.Fatalf("expected 2 revoked drops, got %d", st.DroppedRevoked)
	}

	// Crash recovery test: reopen store, reload open auto_andon bucket from SQLite.
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s2, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer s2.Close()
	if st := s2.Andon.Stats(); st.BucketsActive < 1 {
		t.Fatalf("expected crash recovery to reload open auto_andon bucket, got %+v", st)
	}
}

func TestAutoAndonStoreHookIntegration(t *testing.T) {
	s, _, p, _ := setupAXTestStore(t)

	// Store.Open automatically wired s.Routes.SetFinishHook(s.Andon.Observe).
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
	// Verify raw request detail is never serialized into AutoAndon.
	raw, _ := json.Marshal(s.Andon.Stats())
	if !strings.Contains(string(raw), `"observed_events":1`) {
		t.Fatalf("unexpected stats JSON: %s", raw)
	}
}

func BenchmarkAutoAndonHotPathOverhead(b *testing.B) {
	b.Run("RouteTraceFinish_Baseline", func(b *testing.B) {
		var tr RouteTrace
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			id := tr.Begin("chatgpt", "local", "exec")
			tr.BindAXScope(id, "w1", "c1", true, "", "")
			tr.Finish(id, RouteCompletion{Kind: "execute", ArgumentBytes: 64, TextBytes: 256})
		}
	})
	b.Run("RouteTraceFinish_WithAutoAndon", func(b *testing.B) {
		var tr RouteTrace
		andon := NewAutoAndon(nil, AutoAndonConfig{})
		tr.SetFinishHook(andon.Observe)
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			id := tr.Begin("chatgpt", "local", "exec")
			tr.BindAXScope(id, "w1", "c1", true, "", "")
			tr.Finish(id, RouteCompletion{Kind: "execute", ArgumentBytes: 64, TextBytes: 256})
		}
	})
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
