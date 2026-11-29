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
	if _, err := s.AddWorkspace(engine.Admin, engine.Workspace{Name: "work", Root: wsDir, Shell: true}); err != nil {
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

	// Follow-up io with cursor and NO explicit wait_ms/yield_ms must automatically wait until completion (<1s)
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
