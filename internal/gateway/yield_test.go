package gateway

import (
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"magterm/internal/engine"
)

func TestResolveYieldMsClampsAndDeductsStartupOverhead(t *testing.T) {
	started := time.Now().Add(-2200 * time.Millisecond)
	got := resolveYieldMs(nil, nil, DefaultYieldMs, started)
	if got < 12000 || got > 13000 {
		t.Fatalf("default yield after 2.2s startup = %dms, want ~12800ms (strictly under 15s total)", got)
	}

	oo := 45000
	clamped := resolveYieldMs(&oo, nil, DefaultYieldMs, time.Now())
	if clamped > MaxMCPYieldMs || clamped < MaxMCPYieldMs-200 {
		t.Fatalf("clamped yield = %dms, want <= %dms", clamped, MaxMCPYieldMs)
	}

	zero := 0
	if z := resolveYieldMs(&zero, nil, DefaultYieldMs, time.Now()); z != 0 {
		t.Fatalf("explicit zero yield = %d, want 0", z)
	}
}

func TestExecGracefulYieldAndIOAutoFollow(t *testing.T) {
	s, err := engine.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	wsDir := t.TempDir()
	if _, err := s.AddWorkspace(engine.Admin, engine.Workspace{Name: "work", Root: wsDir}); err != nil {
		t.Fatal(err)
	}

	d := Local(s, engine.Admin)
	ctx := context.Background()

	t0 := time.Now()
	execRaw := json.RawMessage(`{"workspace":"work","command":"printf 'phase-1\\n'; sleep 0.55; printf 'phase-2\\n'","yield_ms":200}`)
	rep, err := d(ctx, "exec", execRaw)
	if err != nil {
		t.Fatalf("exec failed: %v", err)
	}
	if rep.IsError {
		t.Fatalf("yielded exec must not mark IsError=true: %s", rep.Text)
	}
	if elapsed := time.Since(t0); elapsed > 480*time.Millisecond {
		t.Fatalf("exec did not yield promptly at yield_ms=200: elapsed=%v text=%s", elapsed, rep.Text)
	}
	if !strings.Contains(rep.Text, "state=running") || !strings.Contains(rep.Text, "phase-1") {
		t.Fatalf("expected state=running and phase-1 in yielded reply, got: %s", rep.Text)
	}

	jobMatch := regexp.MustCompile(`job=([0-9a-f]+)`).FindStringSubmatch(rep.Text)
	curMatch := regexp.MustCompile(`next_cursor=([0-9]+)`).FindStringSubmatch(rep.Text)
	if len(jobMatch) != 2 || len(curMatch) != 2 {
		t.Fatalf("missing job or next_cursor in header: %s", rep.Text)
	}
	jobID := jobMatch[1]
	nextCur, _ := strconv.ParseInt(curMatch[1], 10, 64)

	ioRaw := json.RawMessage(fmt.Sprintf(`{"id":%q,"cursor":%d}`, jobID, nextCur))
	ioRep, err := d(ctx, "io", ioRaw)
	if err != nil {
		t.Fatalf("io follow-up failed: %v", err)
	}
	if !strings.Contains(ioRep.Text, "state=succeeded") || !strings.Contains(ioRep.Text, "exit=0") {
		t.Fatalf("expected io follow-up to wait for exit=0, got: %s", ioRep.Text)
	}
	if !strings.Contains(ioRep.Text, "phase-2") {
		t.Fatalf("expected phase-2 in io follow-up output, got: %s", ioRep.Text)
	}
}

func TestYieldClampedReportedAndShortCommandGraceWithQueuedMail(t *testing.T) {
	st, _ := openCollabTestEnv(t)
	a := reliabilityClient(t, st, "a")
	d := Local(st, a)
	ctx := v2Context("a")

	initRep := reliabilityCall(t, d, ctx, "exec", map[string]any{"command": "true"})
	aid := extractHeaderToken(initRep.Text, "worker=")
	if aid == "" {
		t.Fatalf("missing worker id: %s", initRep.Text)
	}

	msg, _, err := st.SendCollabMessage(engine.Admin, "owner", engine.CollabSendSpec{
		To:   aid,
		Kind: "steer",
		Body: "queued mail during short command",
	})
	if err != nil {
		t.Fatal(err)
	}

	// A ~200ms command must complete in 1 call (instead of yielding at 120ms and requiring a 2nd io call),
	// while still piggybacking the queued collab mail in the same reply.
	shortRep, err := d(ctx, "exec", json.RawMessage(`{"command":"sleep 0.2; printf 'done-in-one'"}`))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(shortRep.Text, "exit=0") || !strings.Contains(shortRep.Text, "done-in-one") {
		t.Fatalf("expected 200ms command to complete in 1 call instead of backgrounding early, got: %s", shortRep.Text)
	}
	if !strings.Contains(shortRep.Text, msg.ID) {
		t.Fatalf("expected queued mail %s piggybacked on completed short command, got: %s", msg.ID, shortRep.Text)
	}

	hi := MaxMCPYieldMs + 15000
	exact := MaxMCPYieldMs
	if got := yieldClampedMs(&hi, nil); got != MaxMCPYieldMs {
		t.Fatalf("yieldClampedMs(%d) = %d, want %d", hi, got, MaxMCPYieldMs)
	}
	if got := yieldClampedMs(&exact, nil); got != 0 {
		t.Fatalf("yieldClampedMs(%d) = %d, want 0", exact, got)
	}

	bgRep, err := d(ctx, "exec", json.RawMessage(`{"command":"sleep 2","background":true}`))
	if err != nil {
		t.Fatal(err)
	}
	jobMatch := regexp.MustCompile(`job=([0-9a-f]+)`).FindStringSubmatch(bgRep.Text)
	if len(jobMatch) != 2 {
		t.Fatalf("missing job id: %s", bgRep.Text)
	}
	jobID := jobMatch[1]
	defer func() {
		_, _ = d(ctx, "io", json.RawMessage(fmt.Sprintf(`{"id":%q,"signal":"SIGKILL","yield_ms":0}`, jobID)))
	}()

	if _, _, err := st.SendCollabMessage(engine.Admin, "owner", engine.CollabSendSpec{To: aid, Kind: "steer", Body: "wake status"}); err != nil {
		t.Fatal(err)
	}
	statusRep, err := d(ctx, "io", json.RawMessage(fmt.Sprintf(`{"id":%q,"stream":"status","yield_ms":30000}`, jobID)))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(statusRep.Text, fmt.Sprintf("yield_clamped=%d", MaxMCPYieldMs)) {
		t.Fatalf("expected yield_clamped=%d in active status reply, got: %s", MaxMCPYieldMs, statusRep.Text)
	}
}
