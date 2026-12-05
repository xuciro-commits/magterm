package gateway

import (
	"fmt"
	"strings"
	"testing"
	"time"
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

	// 3. Reading terminal status via io(stream="status") clears tracked job without redundant HUD glint.
	rBg2 := reliabilityCall(t, d, ctx, "exec", map[string]any{"command": "sleep 0.08 && exit 3", "background": true})
	bgJobID2 := extractHeaderToken(rBg2.Text, "job=")
	if bgJobID2 == "" {
		t.Fatalf("expected second background job id, got:\n%s", rBg2.Text)
	}
	rStatus := reliabilityCall(t, d, ctx, "io", map[string]any{"id": bgJobID2, "stream": "status", "yield_ms": 5000})
	if !strings.Contains(rStatus.Text, "exit=3") {
		t.Fatalf("expected exit=3 from io stream=status, got:\n%s", rStatus.Text)
	}
	rNoRepeat := reliabilityCall(t, d, ctx, "exec", map[string]any{"command": "true"})
	if strings.Contains(rNoRepeat.Text, "completed=") {
		t.Fatalf("job already observed terminal via io(stream=status) must not trigger completed=, got:\n%s", rNoRepeat.Text)
	}
}
