package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"magterm/internal/engine"
)

func TestIssue403SpecificPermissionFeedback(t *testing.T) {
	st, _ := openCollabTestEnv(t)
	a := reliabilityClient(t, st, "a")

	if _, err := st.AddWorkspace(engine.Admin, engine.Workspace{Name: "secret-ws", Root: t.TempDir()}); err != nil {
		t.Fatal(err)
	}
	mOtherWS, _, err := st.AddMemo(engine.Admin, engine.MemoAddInput{
		Title:     "other workspace issue",
		Workspace: "secret-ws",
	})
	if err != nil {
		t.Fatal(err)
	}

	// Reading an issue in another workspace must wrap ErrDenied AND name the missing workspace.
	_, err = st.GetMemo(a, mOtherWS.ID)
	if !errors.Is(err, engine.ErrDenied) {
		t.Fatalf("expected errors.Is(err, ErrDenied), got: %v", err)
	}
	if !strings.Contains(err.Error(), "secret-ws") {
		t.Fatalf("expected missing workspace name in 403 error, got: %v", err)
	}

	// Creating an issue in an unauthorized node must wrap ErrDenied AND name the missing node.
	_, _, err = st.AddMemo(a, engine.MemoAddInput{
		Title: "forbidden node issue",
		Node:  "edge-gpu-9",
	})
	if !errors.Is(err, engine.ErrDenied) {
		t.Fatalf("expected errors.Is(err, ErrDenied), got: %v", err)
	}
	if !strings.Contains(err.Error(), "edge-gpu-9") {
		t.Fatalf("expected missing node name in 403 error, got: %v", err)
	}
}

func TestCollabWakeManualNotifiedReasonAndRadarCooldown(t *testing.T) {
	if engine.CollabRadarCooldown != 60*time.Minute {
		t.Fatalf("expected CollabRadarCooldown=60m, got %v", engine.CollabRadarCooldown)
	}

	st, _ := openCollabTestEnv(t)
	a := reliabilityClient(t, st, "a")
	b := reliabilityClient(t, st, "b")
	da := Local(st, a)
	db := Local(st, b)
	ctxA := v2Context("a")
	ctxB := v2Context("b")

	ra := reliabilityCall(t, da, ctxA, "exec", map[string]any{"command": "true"})
	rb := reliabilityCall(t, db, ctxB, "exec", map[string]any{"command": "true"})
	aid := extractHeaderToken(ra.Text, "worker=")
	bid := extractHeaderToken(rb.Text, "worker=")

	// Send peer message from a -> b (no budget yet), then wake -> manual_notified with budget reason.
	sendRaw, _ := json.Marshal(map[string]any{
		"capability": "collab",
		"operation":  "send",
		"arguments":  map[string]any{"to": bid, "body": "ping wake reason"},
	})
	sendRep, err := da(ctxA, "exec", sendRaw)
	if err != nil {
		t.Fatalf("send failed: %v", err)
	}
	msgID := extractHeaderToken(sendRep.Text, "id=")
	wakeRaw, _ := json.Marshal(map[string]any{
		"capability": "collab",
		"operation":  "wake",
		"arguments":  map[string]any{"worker": bid, "message_id": msgID},
	})
	wakeRep1, err := da(ctxA, "exec", wakeRaw)
	if err != nil {
		t.Fatalf("wake 1 failed: %v", err)
	}
	if !strings.Contains(wakeRep1.Text, "state=manual_notified") || !strings.Contains(wakeRep1.Text, "collab/budget") {
		t.Fatalf("expected manual_notified with budget reason, got:\n%s", wakeRep1.Text)
	}

	// Grant budget, still no verified locator -> reason explains unbound/unverified locator.
	if _, err := st.SetCollabBudget(engine.Admin, aid, bid, 5, 3600); err != nil {
		t.Fatal(err)
	}
	wakeRep2, err := da(ctxA, "exec", wakeRaw)
	if err != nil {
		t.Fatalf("wake 2 failed: %v", err)
	}
	if !strings.Contains(wakeRep2.Text, "state=manual_notified") || !strings.Contains(wakeRep2.Text, "定位符") {
		t.Fatalf("expected manual_notified with locator reason, got:\n%s", wakeRep2.Text)
	}

	// Bind verified locator for a host without headless adapter -> reason names the host kind.
	if _, err := st.SetCollabLocator(engine.Admin, bid, "claude-cli", "11111111-2222-3333-4444-555555555555", true); err != nil {
		t.Fatal(err)
	}
	if reason := st.ExplainCollabWakeManualReason(bid, msgID, false); !strings.Contains(reason, "claude-cli") || !strings.Contains(reason, "适配器") {
		t.Fatalf("expected missing adapter reason for claude-cli, got: %q", reason)
	}
	_ = context.Background()
}
