package gateway

import (
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"magterm/internal/engine"
)

func TestHUDCompletedJobGlintOneShot(t *testing.T) {
	st, _ := openCollabTestEnv(t)
	a := reliabilityClient(t, st, "a")
	d := Local(st, a)
	ctx := v2Context("a")

	// 1. Synchronous fast exec must NOT emit completed= in HUD on the next call.
	rSync1 := reliabilityCall(t, d, ctx, "exec", map[string]any{"command": "echo fast"})
	if strings.Contains(rSync1.Text, "completed=") {
		t.Fatalf("synchronous exec should not emit completed=, got:\n%s", rSync1.Text)
	}
	rSync2 := reliabilityCall(t, d, ctx, "exec", map[string]any{"command": "true"})
	if strings.Contains(rSync2.Text, "completed=") {
		t.Fatalf("next call after synchronous exec should not emit completed=, got:\n%s", rSync2.Text)
	}

	// 2. Background job finishes -> next ordinary exec surfaces completed=1(<id>,exit=0) ONCE.
	rBg := reliabilityCall(t, d, ctx, "exec", map[string]any{"command": "sleep 0.12 && echo done", "background": true})
	bgJobID := extractHeaderToken(rBg.Text, "job=")
	if bgJobID == "" {
		t.Fatalf("expected background job id, got:\n%s", rBg.Text)
	}
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		j, err := st.Job(a, bgJobID)
		if err == nil && !j.Active() {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}

	rGlint := reliabilityCall(t, d, ctx, "exec", map[string]any{"command": "true"})
	want := fmt.Sprintf("completed=1(%s,exit=0)", bgJobID)
	if !strings.Contains(rGlint.Text, "[ax.hud]") || !strings.Contains(rGlint.Text, want) {
		t.Fatalf("expected one-shot %q in HUD, got:\n%s", want, rGlint.Text)
	}

	// Subsequent ordinary exec must NOT repeat completed=.
	rAfter := reliabilityCall(t, d, ctx, "exec", map[string]any{"command": "true"})
	if strings.Contains(rAfter.Text, "completed=") {
		t.Fatalf("completed= glint must be one-shot, got repeat:\n%s", rAfter.Text)
	}

	// 3. Reading terminal status via io(stream="status") clears tracked job without redundant HUD glint
	//    and preserves ProcessExit on the ToolReply.
	rBg2 := reliabilityCall(t, d, ctx, "exec", map[string]any{"command": "sleep 0.08 && exit 3", "background": true})
	bgJobID2 := extractHeaderToken(rBg2.Text, "job=")
	if bgJobID2 == "" {
		t.Fatalf("expected second background job id, got:\n%s", rBg2.Text)
	}
	rStatus := reliabilityCall(t, d, ctx, "io", map[string]any{"id": bgJobID2, "stream": "status", "yield_ms": 5000})
	if !strings.Contains(rStatus.Text, "exit=3") || rStatus.ProcessExit == nil || *rStatus.ProcessExit != 3 {
		t.Fatalf("expected exit=3 and ProcessExit=3 from io stream=status, got exit=%v text:\n%s", rStatus.ProcessExit, rStatus.Text)
	}
	rNoRepeat := reliabilityCall(t, d, ctx, "exec", map[string]any{"command": "true"})
	if strings.Contains(rNoRepeat.Text, "completed=") {
		t.Fatalf("job already observed terminal via io(stream=status) must not trigger completed=, got:\n%s", rNoRepeat.Text)
	}
}

func TestHUDCompletedJobConcurrencyRevocationAndCap(t *testing.T) {
	st, wsDir := openCollabTestEnv(t)
	a := reliabilityClient(t, st, "a")
	d := Local(st, a)
	ctx := v2Context("a")

	// 1. Concurrent ordinary calls must consume a completed job strictly ONCE.
	rBg := reliabilityCall(t, d, ctx, "exec", map[string]any{"command": "sleep 0.08 && echo ok", "background": true})
	bgID := extractHeaderToken(rBg.Text, "job=")
	wid := extractHeaderToken(rBg.Text, "worker=")
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if j, err := st.Job(a, bgID); err == nil && !j.Active() {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	w := st.TouchWorker(a, engine.CollabTouchInput{CallMeta: map[string]any{"openai/session": "v2-a"}})
	var seen atomic.Int32
	var wg sync.WaitGroup
	start := make(chan struct{})
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			hud := st.ComputeWorkerHUD(a, w, nil, "")
			if len(hud.CompletedJobs) > 0 {
				seen.Add(int32(len(hud.CompletedJobs)))
			}
		}()
	}
	close(start)
	wg.Wait()
	if got := seen.Load(); got != 1 {
		t.Fatalf("expected strictly 1 concurrent consumer to see completed job, got %d", got)
	}

	// 2. Live revocation / workspace reassignment must NOT leak completed jobs.
	rBgRev := reliabilityCall(t, d, ctx, "exec", map[string]any{"command": "sleep 0.08 && echo rev", "background": true})
	revID := extractHeaderToken(rBgRev.Text, "job=")
	deadline = time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if j, err := st.Job(a, revID); err == nil && !j.Active() {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if _, err := st.AddWorkspace(engine.Admin, engine.Workspace{Name: "other-ws", Root: t.TempDir()}); err != nil {
		t.Fatal(err)
	}
	if _, err := st.DB.Exec("UPDATE clients SET workspace=? WHERE name=?", "other-ws", a.Name); err != nil {
		t.Fatal(err)
	}
	hudRevoked := st.ComputeWorkerHUD(a, w, nil, "")
	if len(hudRevoked.CompletedJobs) != 0 {
		t.Fatalf("stale workspace grant leaked completed job: %+v", hudRevoked.CompletedJobs)
	}
	if _, err := st.DB.Exec("UPDATE clients SET workspace=? WHERE name=?", a.Workspace, a.Name); err != nil {
		t.Fatal(err)
	}

	// 3. 64-job cap boundary: tracking 70 completed jobs stays bounded <=64 and pops cleanly in batched SQL.
	now := time.Now().UnixMilli()
	for i := 0; i < 70; i++ {
		jid := fmt.Sprintf("job-cap-%02d", i)
		if _, err := st.DB.Exec(`INSERT INTO jobs(id, workspace, actor, spec, state, exit_code, created, updated, mode, persistent, cwd, node) VALUES(?,?,?,?,?,?,?,?,?,?,?,?)`,
			jid, a.Workspace, a.Name, `{"command":"true"}`, "succeeded", 0, now, now, "exec", 0, wsDir, "local"); err != nil {
			t.Fatal(err)
		}
		st.BindTaskWorker(jid, wid, true, wsDir)
	}
	hudCap := st.ComputeWorkerHUD(a, w, nil, "")
	if len(hudCap.CompletedJobs) == 0 || len(hudCap.CompletedJobs) > 64 {
		t.Fatalf("expected 1..64 bounded completed jobs, got %d", len(hudCap.CompletedJobs))
	}
	if hudCap2 := st.ComputeWorkerHUD(a, w, nil, ""); len(hudCap2.CompletedJobs) != 0 {
		t.Fatalf("expected all tracked cap jobs cleared after first pop, got %d", len(hudCap2.CompletedJobs))
	}
}
