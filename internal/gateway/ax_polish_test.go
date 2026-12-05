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

	// Reading an unauthorized issue must wrap ErrDenied, state missing permission category & caller's own grant,
	// and MUST NOT leak the unauthorized target's workspace name ("secret-ws").
	_, err = st.GetMemo(a, mOtherWS.ID)
	if !errors.Is(err, engine.ErrDenied) {
		t.Fatalf("expected errors.Is(err, ErrDenied), got: %v", err)
	}
	if strings.Contains(err.Error(), "secret-ws") {
		t.Fatalf("403 error must not leak unauthorized target workspace name, got: %v", err)
	}
	if !strings.Contains(err.Error(), "工作区") || !strings.Contains(err.Error(), a.Workspace) {
		t.Fatalf("expected missing permission category and caller workspace %q, got: %v", a.Workspace, err)
	}

	// Creating an issue in an unauthorized node (caller-supplied input) wraps ErrDenied and names node permission.
	_, _, err = st.AddMemo(a, engine.MemoAddInput{
		Title: "forbidden node issue",
		Node:  "edge-gpu-9",
	})
	if !errors.Is(err, engine.ErrDenied) {
		t.Fatalf("expected errors.Is(err, ErrDenied), got: %v", err)
	}
	if !strings.Contains(err.Error(), "节点") {
		t.Fatalf("expected missing node permission category in 403 error, got: %v", err)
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

	// Send peer message from a -> b (no budget yet), then wake -> manual_notified with real budget reason.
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

	// Grant budget, still no verified locator -> real locator reason from WakeCollabConversation.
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

	// Bind verified locator for claude-cli without headless adapter -> real adapter-missing reason.
	if _, err := st.SetCollabLocator(engine.Admin, bid, "claude-cli", "11111111-2222-3333-4444-555555555555", true); err != nil {
		t.Fatal(err)
	}
	wakeRep3, err := da(ctxA, "exec", wakeRaw)
	if err != nil {
		t.Fatalf("wake 3 failed: %v", err)
	}
	if !strings.Contains(wakeRep3.Text, "state=manual_notified") || !strings.Contains(wakeRep3.Text, "claude-cli") || !strings.Contains(wakeRep3.Text, "适配器") {
		t.Fatalf("expected missing adapter reason for claude-cli, got:\n%s", wakeRep3.Text)
	}
	_ = context.Background()
}
