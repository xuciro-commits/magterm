package gateway

import (
	"bytes"
	"crypto/ecdh"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"magterm/internal/engine"
)

func makeTestWebPushKeys(t *testing.T) WebPushKeys {
	t.Helper()
	priv, err := ecdh.P256().GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	auth := make([]byte, 16)
	if _, err := rand.Read(auth); err != nil {
		t.Fatal(err)
	}
	return WebPushKeys{
		P256dh: base64.RawURLEncoding.EncodeToString(priv.PublicKey().Bytes()),
		Auth:   base64.RawURLEncoding.EncodeToString(auth),
	}
}

func TestIssue34_PerSubscriptionPushTestAndPersistentFiveMinuteReminders(t *testing.T) {
	var sub1Hits, sub2Hits atomic.Int32
	pushSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/push/dev1":
			sub1Hits.Add(1)
		case "/push/dev2":
			sub2Hits.Add(1)
		}
		w.WriteHeader(http.StatusCreated)
	}))
	defer pushSrv.Close()

	origClient := webPushHTTPClient
	webPushHTTPClient = pushSrv.Client()
	defer func() { webPushHTTPClient = origClient }()

	dir := t.TempDir()
	st, err := engine.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	closed := false
	defer func() {
		if !closed {
			st.Close()
		}
	}()

	// Fast deterministic reminder deadline (140ms standing in for 5m).
	st.OwnerReminders.SetDelayForTest(140 * time.Millisecond)

	if _, err := st.AddWorkspace(engine.Admin, engine.Workspace{Name: "main", Root: t.TempDir()}); err != nil {
		t.Fatal(err)
	}
	adminTok, err := st.AdminToken()
	if err != nil {
		t.Fatal(err)
	}
	agentP := reliabilityClient(t, st, "agent34")
	worker := st.TouchWorker(agentP, engine.CollabTouchInput{SessionKey: "sess-34", Node: "local", Tool: "exec"})

	// Two distinct subscriptions with the EXACT SAME display label ("Android 手机"):
	// targeting must bind strictly by subscription ID, never by label!
	sub1, err := UpsertWebPushSubscription(dir, "Android 手机", pushSrv.URL+"/push/dev1", makeTestWebPushKeys(t))
	if err != nil {
		t.Fatal(err)
	}
	sub2, err := UpsertWebPushSubscription(dir, "Android 手机", pushSrv.URL+"/push/dev2", makeTestWebPushKeys(t))
	if err != nil || sub2.ID == sub1.ID {
		t.Fatalf("sub2: %v %s", err, sub2.ID)
	}

	srv := httptest.NewServer(Server{Store: st, AdminToken: adminTok}.Handler())
	defer srv.Close()

	callTest := func(body string) (int, map[string]any) {
		t.Helper()
		var req *http.Request
		if body == "" {
			req, _ = http.NewRequest("POST", srv.URL+"/api/v1/web-push/test", nil)
		} else {
			req, _ = http.NewRequest("POST", srv.URL+"/api/v1/web-push/test", bytes.NewBufferString(body))
			req.Header.Set("Content-Type", "application/json")
		}
		req.Header.Set("Authorization", "Bearer "+adminTok)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		var out map[string]any
		_ = json.NewDecoder(resp.Body).Decode(&out)
		return resp.StatusCode, out
	}

	// 1. Empty JSON object {} without broadcast=true must be rejected (no accidental broadcast).
	if code, _ := callTest("{}"); code != 400 || sub1Hits.Load() != 0 || sub2Hits.Load() != 0 {
		t.Fatalf("empty JSON target must be rejected with 400 and 0 pushes, got code=%d hits=%d/%d", code, sub1Hits.Load(), sub2Hits.Load())
	}

	// 2. Single subscription test hits ONLY sub1 (even though sub2 has the identical label!) and marks display_verified=false.
	code, singleOut := callTest(`{"subscription_id":"` + sub1.ID + `"}`)
	if code != 200 || sub1Hits.Load() != 1 || sub2Hits.Load() != 0 {
		t.Fatalf("single subscription test failed: code=%d hits=%d/%d out=%+v", code, sub1Hits.Load(), sub2Hits.Load(), singleOut)
	}
	if singleOut["scope"] != "single" || singleOut["service_accepted"] != true || singleOut["display_verified"] != false {
		t.Fatalf("unexpected single test receipt: %+v", singleOut)
	}

	// 3. Explicit broadcast=true hits both subscriptions.
	code, broadOut := callTest(`{"broadcast":true}`)
	if code != 200 || sub1Hits.Load() != 2 || sub2Hits.Load() != 1 || broadOut["scope"] != "broadcast_all" {
		t.Fatalf("explicit broadcast test failed: code=%d hits=%d/%d out=%+v", code, sub1Hits.Load(), sub2Hits.Load(), broadOut)
	}

	// 4. Reminder semantics:
	// - Note A acknowledged before deadline -> 0 reminders.
	// - Question B ONLY acknowledged (not replied!) -> MUST STILL fire 1 unanswered reminder!
	// - Question C resolved before deadline -> 0 reminders.
	// - HumanAsk D answered before deadline -> 1 immediate push, 0 follow-up reminders.
	baseHits := sub1Hits.Load()
	noteA, _, err := st.SendCollabMessage(agentP, "", engine.CollabSendSpec{FromWorker: worker.ID, To: "owner", Kind: "note", Body: "已签收普通留言不提醒"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.AcknowledgeOwnerMessages(engine.Admin, []string{noteA.ID}); err != nil {
		t.Fatal(err)
	}

	qB, _, err := st.SendCollabMessage(agentP, "", engine.CollabSendSpec{FromWorker: worker.ID, To: "owner", Kind: "question", Body: "只签收未回复的问题仍需一次提醒"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.AcknowledgeOwnerMessages(engine.Admin, []string{qB.ID}); err != nil {
		t.Fatal(err)
	}

	qC, _, err := st.SendCollabMessage(agentP, "", engine.CollabSendSpec{FromWorker: worker.ID, To: "owner", Kind: "question", Body: "已线下解决的问题不提醒"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.DismissOwnerPendingReplies(engine.Admin, []string{qC.ID}); err != nil {
		t.Fatal(err)
	}

	_, askD, _, err := st.StartHumanAsk(agentP, engine.HumanAskSpec{Node: "local", Kind: "confirm", Prompt: "秒回确认单不重复提醒", TTLS: 600})
	if err != nil {
		t.Fatal(err)
	}
	_, _ = DispatchHumanAskWebPush(st, askD) // 1 immediate push
	afterImmediate := sub1Hits.Load()
	if afterImmediate != baseHits+1 {
		t.Fatalf("expected 1 immediate human.ask push, got %d -> %d", baseHits, afterImmediate)
	}
	if _, won, err := ResolveHumanAsk(st, askD.JobID, true, "ok", "console"); err != nil || !won {
		t.Fatalf("ResolveHumanAsk failed: won=%v err=%v", won, err)
	}

	// Wait past the 140ms deadline: ONLY qB (unanswered question) must fire exactly once!
	time.Sleep(320 * time.Millisecond)
	if got := sub1Hits.Load(); got != afterImmediate+1 {
		t.Fatalf("expected exactly 1 reminder push (for unanswered qB only), got %d (was %d)", got, afterImmediate)
	}
	// Verify no second reminder fires for qB.
	time.Sleep(200 * time.Millisecond)
	if got := sub1Hits.Load(); got != afterImmediate+1 {
		t.Fatalf("reminder must fire at most once, got extra pushes: %d", got)
	}

	// 5. Daemon restart recovery + anti-storm burst coalescing:
	// Schedule 3 unhandled items (unacked note + unanswered question + blocking human.ask) with a 350ms deadline,
	// close Store immediately, wait past deadline, reopen Store -> must recover and fire ONE coalesced reminder (not 3)!
	st.OwnerReminders.SetDelayForTest(350 * time.Millisecond)
	if _, _, err := st.SendCollabMessage(agentP, "", engine.CollabSendSpec{FromWorker: worker.ID, To: "owner", Kind: "note", Body: "重启前未签收留言"}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := st.SendCollabMessage(agentP, "", engine.CollabSendSpec{FromWorker: worker.ID, To: "owner", Kind: "question", Body: "重启前未回复问题"}); err != nil {
		t.Fatal(err)
	}
	if _, _, _, err := st.StartHumanAsk(agentP, engine.HumanAskSpec{Node: "local", Kind: "ask", Prompt: "重启前未处理阻塞协助", TTLS: 600}); err != nil {
		t.Fatal(err)
	}
	beforeRestart := sub1Hits.Load()
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	closed = true

	time.Sleep(420 * time.Millisecond)
	st2, err := engine.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer st2.Close()

	deadline := time.Now().Add(1500 * time.Millisecond)
	for time.Now().Before(deadline) && sub1Hits.Load() == beforeRestart {
		time.Sleep(25 * time.Millisecond)
	}
	if got := sub1Hits.Load(); got != beforeRestart+1 {
		t.Fatalf("expected 3 overdue items after restart to coalesce into 1 anti-storm push, got delta=%d", got-beforeRestart)
	}
	_, latest := currentMobileNotice(dir)
	if latest == nil || !strings.Contains(latest.Title, "3 项待处理事项") {
		t.Fatalf("expected coalesced 3-item mobile notice title, got %+v", latest)
	}
}
