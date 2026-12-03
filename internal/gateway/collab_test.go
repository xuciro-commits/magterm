package gateway

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"magterm/internal/engine"
	"magterm/internal/relay"
)

func openCollabTestEnv(t *testing.T) (*engine.Store, string) {
	t.Helper()
	dir := t.TempDir()
	st, err := engine.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	SetOSIdleEnabledForTest(st, false)

	wsDir := filepath.Join(t.TempDir(), "proj")
	if err := os.MkdirAll(wsDir, 0700); err != nil {
		t.Fatal(err)
	}
	if _, err := st.AddWorkspace(engine.Admin, engine.Workspace{Name: "main", Root: wsDir}); err != nil {
		t.Fatal(err)
	}
	return st, wsDir
}

func extractHeaderToken(text, prefix string) string {
	for _, line := range strings.Split(text, "\n") {
		for _, tok := range strings.Fields(line) {
			if after, ok := strings.CutPrefix(tok, prefix); ok {
				return after
			}
		}
	}
	return ""
}

func TestC01_ThreeTierWorkerIdentityAndRelaySessionSplit(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// Spin up real #pk_ HTTPS Public Relay + Gateway + MCPIngressManager
	tlsDir := filepath.Join(t.TempDir(), "relay-tls")
	mTLS, err := relay.OpenManagedTLS(tlsDir)
	if err != nil {
		t.Fatal(err)
	}
	hub := relay.NewHub()
	relaySrv := httptest.NewUnstartedServer(hub.HTTPHandler("test"))
	relaySrv.Listener = tls.NewListener(relaySrv.Listener, mTLS.Config())
	relaySrv.Start()
	defer relaySrv.Close()
	pinnedRelay := strings.Replace(relaySrv.URL, "http:", "https:", 1) + "#" + mTLS.Pin()

	st, _ := openCollabTestEnv(t)
	if err := st.SetRelayAddress(pinnedRelay); err != nil {
		t.Fatal(err)
	}
	adminTok, err := st.AdminToken()
	if err != nil {
		t.Fatal(err)
	}
	emb := NewEmbeddedRelay(st.Dir)
	defer emb.Close()
	mgr := NewMCPIngressManager(st, "", 18781, emb)
	defer mgr.Close()
	srv := httptest.NewServer(Server{
		Store:         st,
		AdminToken:    adminTok,
		EmbeddedRelay: emb,
		MCPIngress:    mgr,
	}.Handler())
	defer srv.Close()
	mgr.handler = NewScopedMCPHandlerWithHook(st, srv.URL, mgr.Reconcile)
	emb.BindScopedMCP(mgr.handler)
	mgr.Start(ctx)

	chatTok, err := st.NewClientWithGrants(engine.Admin, "chatgpt", "main", engine.ClientGrants{
		AllowPTY:           true,
		AllowedNodes:       []string{"*"},
		AllowRemoteIngress: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.NewClientWithGrants(engine.Admin, "claude-code", "main", engine.DefaultClientGrants()); err != nil {
		t.Fatal(err)
	}
	mgr.Reconcile()

	deadline := time.Now().Add(4 * time.Second)
	for time.Now().Before(deadline) {
		if hub.OnlineMCPIngresses() == 1 && mgr.Status().Bridges[0].Online {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	if hub.OnlineMCPIngresses() != 1 {
		t.Fatalf("expected MCP ingress online on relay")
	}
	mcpURL := mgr.Status().Bridges[0].BaseURL + "/" + chatTok
	hc := &http.Client{
		Timeout:   10 * time.Second,
		Transport: &http.Transport{TLSClientConfig: &tls.Config{InsecureSkipVerify: true}},
	}

	postRelayMCP := func(sessID, body string) (string, string) {
		req, e := http.NewRequest(http.MethodPost, mcpURL, strings.NewReader(body))
		if e != nil {
			t.Fatal(e)
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json, text/event-stream")
		if sessID != "" {
			req.Header.Set("Mcp-Session-Id", sessID)
		}
		resp, e := hc.Do(req)
		if e != nil {
			t.Fatal(e)
		}
		defer resp.Body.Close()
		raw, _ := io.ReadAll(resp.Body)
		if resp.StatusCode != 200 {
			t.Fatalf("MCP HTTP %d: %s", resp.StatusCode, string(raw))
		}
		return resp.Header.Get("Mcp-Session-Id"), string(raw)
	}

	// Tier 2a: Two concurrent ChatGPT tabs initialize over the same Public Relay URL and get distinct Mcp-Session-Id
	sidTab1, _ := postRelayMCP("", `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-11-25","capabilities":{},"clientInfo":{"name":"chatgpt-tab1","version":"1.0"}}}`)
	sidTab2, _ := postRelayMCP("", `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-11-25","capabilities":{},"clientInfo":{"name":"chatgpt-tab2","version":"1.0"}}}`)
	if !strings.HasPrefix(sidTab1, "mcs_") || !strings.HasPrefix(sidTab2, "mcs_") || sidTab1 == sidTab2 {
		t.Fatalf("expected two distinct stateless Mcp-Session-Id headers across relay, got %q and %q", sidTab1, sidTab2)
	}

	_, _ = postRelayMCP(sidTab1, `{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"exec","arguments":{"command":"printf TAB1"}}}`)
	_, _ = postRelayMCP(sidTab2, `{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"exec","arguments":{"command":"printf TAB2"}}}`)

	// Tier 2b: Two local stdio processes under claude-code get distinct X-Magterm-Worker-Session IDs
	claudeP := engine.Principal{Name: "claude-code", Workspace: "main", Grants: engine.DefaultClientGrants()}
	disp := Local(st, claudeP)
	if _, err := disp(engine.WithCollabSession(ctx, "stdio_proc_a"), "exec", json.RawMessage(`{"command":"printf CLAUDE_A"}`)); err != nil {
		t.Fatal(err)
	}
	if _, err := disp(engine.WithCollabSession(ctx, "stdio_proc_b"), "exec", json.RawMessage(`{"command":"printf CLAUDE_B"}`)); err != nil {
		t.Fatal(err)
	}

	board, err := st.CollabBoard(engine.Admin, true, 10)
	if err != nil {
		t.Fatal(err)
	}
	gotIDs := map[string]bool{}
	for _, w := range board.Workers {
		gotIDs[w.ID] = true
	}
	for _, want := range []string{"chatgpt#1", "chatgpt#2", "claude-code#1", "claude-code#2"} {
		if !gotIDs[want] {
			t.Fatalf("expected worker %s in board, got %+v", want, board.Workers)
		}
	}

	// Targeted owner mail to chatgpt#2 must ONLY be delivered to Tab 2, never leaked to Tab 1!
	if _, _, err := st.SendCollabMessage(engine.Admin, "owner", engine.CollabSendSpec{
		To:   "chatgpt#2",
		Body: "只发给第二个会话窗口的口信",
	}); err != nil {
		t.Fatal(err)
	}
	_, outTab1 := postRelayMCP(sidTab1, `{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"exec","arguments":{"command":"printf TAB1_NEXT"}}}`)
	if strings.Contains(outTab1, "只发给第二个会话窗口的口信") {
		t.Fatalf("mail for chatgpt#2 leaked into chatgpt#1: %s", outTab1)
	}
	_, outTab2 := postRelayMCP(sidTab2, `{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"exec","arguments":{"command":"printf TAB2_NEXT"}}}`)
	if !strings.Contains(outTab2, "只发给第二个会话窗口的口信") || !strings.Contains(outTab2, "to=chatgpt#2") {
		t.Fatalf("expected chatgpt#2 to receive targeted mail, got: %s", outTab2)
	}

	// Tier 3: Session handle inheritance when subsequent call omits transport session header
	sessRep, err := disp(engine.WithCollabSession(ctx, "stdio_proc_b"), "session", json.RawMessage(`{"action":"open"}`))
	if err != nil {
		t.Fatal(err)
	}
	sessID := extractHeaderToken(sessRep.Text, "session=")
	if _, _, err := st.SendCollabMessage(engine.Admin, "owner", engine.CollabSendSpec{
		To:   "claude-code#2",
		Body: "通过持久终端句柄继承身份投递",
	}); err != nil {
		t.Fatal(err)
	}
	ioRaw, _ := json.Marshal(map[string]any{"id": sessID, "stdin": "printf HI\n", "wait_ms": 150})
	ioRep, err := disp(ctx, "io", ioRaw) // no WithCollabSession -> inherits claude-code#2 via sessID!
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(ioRep.Text, "通过持久终端句柄继承身份投递") {
		t.Fatalf("expected Tier-3 session handle inheritance to deliver mail to claude-code#2, got: %s", ioRep.Text)
	}
	_, _ = disp(ctx, "session", json.RawMessage(`{"action":"close","id":"`+sessID+`"}`))
}

func TestC02_ClientCollabGrantIsolationAndOwnerOverride(t *testing.T) {
	st, _ := openCollabTestEnv(t)
	ctx := context.Background()

	if _, err := st.NewClientWithGrants(engine.Admin, "chatgpt", "main", engine.DefaultClientGrants()); err != nil {
		t.Fatal(err)
	}
	isolatedGrants := engine.DefaultClientGrants()
	isolatedGrants.DisallowCollab = true
	isoTok, err := st.NewClientWithGrants(engine.Admin, "gemini", "main", isolatedGrants)
	if err != nil {
		t.Fatal(err)
	}
	isoP, err := st.Auth(isoTok, "")
	if err != nil {
		t.Fatal(err)
	}
	if isoP.AllowsCollab() {
		t.Fatalf("expected gemini AllowsCollab() == false")
	}
	chatP := engine.Principal{Name: "chatgpt", Workspace: "main", Grants: engine.DefaultClientGrants()}

	// 1. Isolated client cannot call collab/board, collab/checkin, or collab/send
	for _, op := range []string{"board", "checkin", "send"} {
		_, err := Local(st, isoP)(engine.WithCollabSession(ctx, "s_gem"), "exec", json.RawMessage(`{"capability":"collab","operation":"`+op+`","arguments":{"to":"chatgpt","body":"hi"}}`))
		if err == nil {
			t.Fatalf("expected DisallowCollab client to be denied collab.%s", op)
		}
	}

	// 2. Peer client cannot send direct message to isolated client, nor leak broadcast '*' to it
	if _, err := Local(st, chatP)(engine.WithCollabSession(ctx, "s_chat"), "exec", json.RawMessage(`{"capability":"collab","operation":"send","arguments":{"to":"gemini","body":"peer direct"}}`)); err == nil {
		t.Fatalf("expected peer send to DisallowCollab target to fail")
	}
	if _, err := Local(st, chatP)(engine.WithCollabSession(ctx, "s_chat"), "exec", json.RawMessage(`{"capability":"collab","operation":"send","arguments":{"to":"*","body":"peer broadcast"}}`)); err != nil {
		t.Fatal(err)
	}
	repPeer, err := Local(st, isoP)(engine.WithCollabSession(ctx, "s_gem"), "exec", json.RawMessage(`{"command":"printf GEM_CLEAN"}`))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(repPeer.Text, "peer broadcast") {
		t.Fatalf("peer broadcast leaked to DisallowCollab client: %s", repPeer.Text)
	}

	// 3. Owner message STILL delivers unconditionally to DisallowCollab client!
	if _, _, err := st.SendCollabMessage(engine.Admin, "owner", engine.CollabSendSpec{
		To:   "gemini",
		Body: "主人最高指令不受跨AI开关限制",
	}); err != nil {
		t.Fatal(err)
	}
	repOwner, err := Local(st, isoP)(engine.WithCollabSession(ctx, "s_gem"), "exec", json.RawMessage(`{"command":"printf GEM_OWNER"}`))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(repOwner.Text, "主人最高指令不受跨AI开关限制") || !strings.Contains(repOwner.Text, "from=owner") {
		t.Fatalf("expected owner message to deliver to DisallowCollab client, got: %s", repOwner.Text)
	}
}

func TestC03_LiveWorkerBadgesCheckinAliasAndIdleFold(t *testing.T) {
	st, wsDir := openCollabTestEnv(t)
	ctx := context.Background()
	if _, err := st.NewClientWithGrants(engine.Admin, "codex", "main", engine.DefaultClientGrants()); err != nil {
		t.Fatal(err)
	}
	codexP := engine.Principal{Name: "codex", Workspace: "main", Grants: engine.DefaultClientGrants()}
	disp := Local(st, codexP)

	// Auto-synthesized badge from plain exec: codex#1 · proj
	if _, err := disp(engine.WithCollabSession(ctx, "s_c1"), "exec", json.RawMessage(`{"command":"go test ./..."}`)); err != nil {
		t.Fatal(err)
	}
	b1, err := st.CollabBoard(engine.Admin, false, 0)
	if err != nil || len(b1.Workers) != 1 {
		t.Fatalf("expected 1 active worker, got %+v (err=%v)", b1.Workers, err)
	}
	if b1.Workers[0].DisplayTitle != "codex#1 · "+filepath.Base(wsDir) || b1.Workers[0].LastCommand != "go test ./..." {
		t.Fatalf("unexpected auto badge: %+v", b1.Workers[0])
	}

	// Self-declared role & claims via collab.checkin
	if _, err := disp(engine.WithCollabSession(ctx, "s_c1"), "exec", json.RawMessage(`{"capability":"collab","operation":"checkin","arguments":{"role":"后端开发","summary":"重构网关信箱","claims":["internal/gateway/collab.go"]}}`)); err != nil {
		t.Fatal(err)
	}
	b2, _ := st.CollabBoard(engine.Admin, false, 0)
	if b2.Workers[0].DisplayTitle != "codex#1 · 后端开发" || len(b2.Workers[0].Claims) != 1 {
		t.Fatalf("unexpected checkin badge: %+v", b2.Workers[0])
	}

	// Owner alias overrides role in DisplayTitle
	if _, err := st.SetWorkerOwnerAlias("codex#1", "主刀架构"); err != nil {
		t.Fatal(err)
	}
	b3, _ := st.CollabBoard(engine.Admin, false, 0)
	if b3.Workers[0].DisplayTitle != "codex#1 · 主刀架构" {
		t.Fatalf("expected owner alias in DisplayTitle, got %q", b3.Workers[0].DisplayTitle)
	}

	// Simulate >15m silence -> folded out when include_idle=false, visible when include_idle=true
	st.BackdateWorkerSeenForTest("codex#1", 16*time.Minute)
	bFolded, _ := st.CollabBoard(engine.Admin, false, 0)
	if len(bFolded.Workers) != 0 {
		t.Fatalf("expected >15m silent worker with 0 queued mail to fold out, got %+v", bFolded.Workers)
	}
	bAll, _ := st.CollabBoard(engine.Admin, true, 0)
	if len(bAll.Workers) != 1 || bAll.Workers[0].State != "idle" {
		t.Fatalf("expected include_idle=true to return idle worker, got %+v", bAll.Workers)
	}
}

func TestC04_CollisionRadarSingleShotAndCooldown(t *testing.T) {
	st, wsDir := openCollabTestEnv(t)
	ctx := context.Background()
	for _, name := range []string{"chatgpt", "claude-code"} {
		if _, err := st.NewClientWithGrants(engine.Admin, name, "main", engine.DefaultClientGrants()); err != nil {
			t.Fatal(err)
		}
	}
	chatP := engine.Principal{Name: "chatgpt", Workspace: "main", Grants: engine.DefaultClientGrants()}
	claudeP := engine.Principal{Name: "claude-code", Workspace: "main", Grants: engine.DefaultClientGrants()}

	if _, err := Local(st, chatP)(engine.WithCollabSession(ctx, "s1"), "exec", json.RawMessage(`{"capability":"collab","operation":"checkin","arguments":{"role":"前端","claims":["app.js"]}}`)); err != nil {
		t.Fatal(err)
	}
	if _, err := Local(st, chatP)(engine.WithCollabSession(ctx, "s1"), "exec", json.RawMessage(`{"command":"ls"}`)); err != nil {
		t.Fatal(err)
	}

	// First command by claude-code in same workspace triggers [magterm.radar] once
	r1, err := Local(st, claudeP)(engine.WithCollabSession(ctx, "s2"), "exec", json.RawMessage(`{"command":"pwd"}`))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(r1.Text, "[magterm.radar]") || !strings.Contains(r1.Text, "chatgpt#1(前端)") || !strings.Contains(r1.Text, wsDir) {
		t.Fatalf("expected collision radar on first shared-cwd command, got: %s", r1.Text)
	}

	// Immediate second command in same cwd must NOT spam [magterm.radar] again
	r2, err := Local(st, claudeP)(engine.WithCollabSession(ctx, "s2"), "exec", json.RawMessage(`{"command":"pwd"}`))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(r2.Text, "[magterm.radar]") {
		t.Fatalf("expected collision radar cooldown to suppress duplicate banner, got: %s", r2.Text)
	}
}

func TestC05_PersistentMailboxImmediateCommitAndAbortRollback(t *testing.T) {
	st, _ := openCollabTestEnv(t)
	ctx := context.Background()
	if _, err := st.NewClientWithGrants(engine.Admin, "chatgpt", "main", engine.DefaultClientGrants()); err != nil {
		t.Fatal(err)
	}
	chatP := engine.Principal{Name: "chatgpt", Workspace: "main", Grants: engine.DefaultClientGrants()}
	disp := Local(st, chatP)

	msg, _, err := st.SendCollabMessage(engine.Admin, "owner", engine.CollabSendSpec{
		To:   "chatgpt",
		Body: "两阶段投递防丢信测试",
	})
	if err != nil {
		t.Fatal(err)
	}

	// 1. Simulate aborted RPC mid-flight: ClaimPiggybackEnvelope + RollbackInflightMessages on canceled ctx
	w := st.TouchWorker(chatP, engine.CollabTouchInput{SessionKey: "s_ack", Node: "local", Tool: "exec"})
	claimed, _ := st.ClaimPiggybackEnvelope(chatP, w, false)
	if len(claimed) != 1 || claimed[0].ID != msg.ID {
		t.Fatalf("expected 1 claimed message, got %+v", claimed)
	}
	abortedCtx, cancel := context.WithCancel(ctx)
	cancel()
	finalizeClaimedDelivery(abortedCtx, st, w.ID, claimed)
	boardRequeued, _ := st.CollabBoard(engine.Admin, true, 5)
	if boardRequeued.Messages[0].State != "queued" {
		t.Fatalf("expected canceled RPC to rollback inflight -> queued immediately, got %s", boardRequeued.Messages[0].State)
	}

	// 2. Normal completed RPC commits queued -> delivered immediately on the SAME call (no stuck 待领取!)
	rep1, err := disp(engine.WithCollabSession(ctx, "s_ack"), "exec", json.RawMessage(`{"command":"printf STEP1"}`))
	if err != nil || !strings.Contains(rep1.Text, "两阶段投递防丢信测试") {
		t.Fatalf("Call 1 did not piggyback mail: err=%v text=%s", err, rep1.Text)
	}
	boardDone, _ := st.CollabBoard(engine.Admin, true, 5)
	if boardDone.Messages[0].State != "delivered" || boardDone.Messages[0].DeliveredAt == 0 || boardDone.Messages[0].DeliveredWorker != "chatgpt#1" {
		t.Fatalf("expected completed RPC to mark message 'delivered' immediately, got %+v", boardDone.Messages[0])
	}

	// 3. Subsequent call never repeats an already delivered message
	rep2, err := disp(engine.WithCollabSession(ctx, "s_ack"), "exec", json.RawMessage(`{"command":"printf STEP2"}`))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(rep2.Text, "两阶段投递防丢信测试") {
		t.Fatalf("Call 2 should not re-deliver already delivered message: %s", rep2.Text)
	}
}

func TestC06_ZeroPollutionEnvelopeCursorAndBinarySafety(t *testing.T) {
	st, _ := openCollabTestEnv(t)
	ctx := context.Background()
	for _, name := range []string{"chatgpt", "gemini"} {
		if _, err := st.NewClientWithGrants(engine.Admin, name, "main", engine.DefaultClientGrants()); err != nil {
			t.Fatal(err)
		}
	}
	chatP := engine.Principal{Name: "chatgpt", Workspace: "main", Grants: engine.DefaultClientGrants()}
	gemP := engine.Principal{Name: "gemini", Workspace: "main", Grants: engine.DefaultClientGrants()}
	chatDisp := Local(st, chatP)

	// Emit deterministic 11 bytes: "ALPHA\nBETA\n" via non-PTY exec
	execRep, err := chatDisp(engine.WithCollabSession(ctx, "s_zero"), "exec", json.RawMessage(`{"command":"printf 'ALPHA\\nBETA\\n'"}`))
	if err != nil {
		t.Fatal(err)
	}
	jobID := extractHeaderToken(execRep.Text, "job=")
	if jobID == "" {
		t.Fatalf("missing job= in %q", execRep.Text)
	}

	// Queue both a peer message and an owner message (owner must sort first!)
	if _, _, err := st.SendCollabMessage(gemP, "", engine.CollabSendSpec{
		FromWorker: "gemini#1",
		To:         "chatgpt#1",
		Kind:       "contract",
		Body:       "接口字段已定稿为 snake_case",
	}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := st.SendCollabMessage(engine.Admin, "owner", engine.CollabSendSpec{
		To:   "chatgpt#1",
		Body: "顺便把错误码加上中文提示",
	}); err != nil {
		t.Fatal(err)
	}

	// 1. Binary / base64 call MUST NOT consume or pollute output!
	b64Rep, err := chatDisp(engine.WithCollabSession(ctx, "s_zero"), "io", json.RawMessage(`{"id":"`+jobID+`","cursor":0,"encoding":"base64","wait_ms":50}`))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(b64Rep.Text, "[magterm.mail") {
		t.Fatalf("base64 response must never be polluted by text mail banner: %s", b64Rep.Text)
	}
	b64Str := extractHeaderToken(b64Rep.Text, "stdout_base64=")
	rawBytes, err := base64.StdEncoding.DecodeString(b64Str)
	if err != nil || string(rawBytes) != "ALPHA\nBETA\n" {
		t.Fatalf("expected exact 11 stdout bytes 'ALPHA\\nBETA\\n', got %q (err=%v, text=%s)", string(rawBytes), err, b64Rep.Text)
	}

	b64Next := extractHeaderToken(b64Rep.Text, "next_cursor=")
	if b64Next == "" || b64Next == "0" {
		t.Fatalf("expected non-zero next_cursor on base64 read, got %q", b64Next)
	}

	// 2. UTF-8 text io(cursor=0) prepends [magterm.mail] (owner before peer) ABOVE status header,
	// while underlying job stream and next_cursor remain byte-exact with zero offset shift!
	txtRep, err := chatDisp(engine.WithCollabSession(ctx, "s_zero"), "io", json.RawMessage(`{"id":"`+jobID+`","cursor":0,"wait_ms":50}`))
	if err != nil {
		t.Fatal(err)
	}
	wantHdr := "state=succeeded exit=0 cursor=0 next_cursor=" + b64Next
	ownerIdx := strings.Index(txtRep.Text, "from=owner")
	peerIdx := strings.Index(txtRep.Text, "from=peer:gemini#1")
	hdrIdx := strings.Index(txtRep.Text, wantHdr)
	if ownerIdx < 0 || peerIdx < 0 || hdrIdx < 0 || !(ownerIdx < peerIdx && peerIdx < hdrIdx) {
		t.Fatalf("expected owner mail -> peer mail -> exact %s header, got:\n%s", wantHdr, txtRep.Text)
	}
	_, rawSlice, err := st.ReadJobStream(chatP, jobID, 0, 4096, "all")
	if err != nil || string(rawSlice.Stdout) != "ALPHA\nBETA\n" {
		t.Fatalf("underlying stdout stream polluted: stdout=%q err=%v", string(rawSlice.Stdout), err)
	}
	if hdr := statusHeaderLine(txtRep.Text); !strings.HasPrefix(hdr, wantHdr) {
		t.Fatalf("statusHeaderLine failed to strip envelope: %q", hdr)
	}
}

func TestC07_Sub100msEarlyWakeupWithoutKillingProcess(t *testing.T) {
	st, _ := openCollabTestEnv(t)
	ctx := context.Background()
	if _, err := st.NewClientWithGrants(engine.Admin, "chatgpt", "main", engine.DefaultClientGrants()); err != nil {
		t.Fatal(err)
	}
	chatP := engine.Principal{Name: "chatgpt", Workspace: "main", Grants: engine.DefaultClientGrants()}
	disp := Local(st, chatP)

	// Touch worker once so chatgpt#1 exists
	_, _ = disp(engine.WithCollabSession(ctx, "s_wake"), "exec", json.RawMessage(`{"command":"true"}`))

	type callRes struct {
		rep     ToolReply
		err     error
		elapsed time.Duration
	}
	resCh := make(chan callRes, 1)
	go func() {
		t0 := time.Now()
		rep, cErr := disp(engine.WithCollabSession(ctx, "s_wake"), "exec", json.RawMessage(`{"command":"sleep 2 && printf STILL_ALIVE_OK","yield_ms":6000}`))
		resCh <- callRes{rep: rep, err: cErr, elapsed: time.Since(t0)}
	}()

	// Synchronize on the actual waiter rather than assuming process startup
	// and SQLite work always finish within 120ms on a busy host.
	deadline := time.Now().Add(3 * time.Second)
	for !st.HasOrdinaryCollabWaiter("chatgpt#1") {
		if time.Now().After(deadline) {
			t.Fatal("exec did not register its wake channel")
		}
		time.Sleep(5 * time.Millisecond)
	}
	sendT0 := time.Now()
	_, dState, err := st.SendCollabMessage(engine.Admin, "owner", engine.CollabSendSpec{
		To:   "chatgpt#1",
		Body: "趁你跑长任务顺风捎句话，立刻唤醒但别杀进程！",
	})
	if err != nil {
		t.Fatal(err)
	}
	if dState != "woke_waiter" {
		t.Fatalf("expected delivery_state='woke_waiter' when exec is waiting, got %q", dState)
	}

	res := <-resCh
	wakeLatency := time.Since(sendT0)
	if res.err != nil {
		t.Fatalf("early-woken exec returned error: %v", res.err)
	}
	if wakeLatency > 350*time.Millisecond {
		t.Fatalf("expected early wakeup under 350ms, took %v (total elapsed %v)", wakeLatency, res.elapsed)
	}
	if !strings.Contains(res.rep.Text, "趁你跑长任务顺风捎句话") || !strings.Contains(res.rep.Text, "state=running") {
		t.Fatalf("expected woken exec to carry mail + state=running, got:\n%s", res.rep.Text)
	}

	// Verify background process was NOT interrupted and finishes cleanly with STILL_ALIVE_OK!
	jobID := extractHeaderToken(res.rep.Text, "job=")
	ioRep, err := disp(engine.WithCollabSession(ctx, "s_wake"), "io", json.RawMessage(`{"id":"`+jobID+`","cursor":0,"wait_ms":2500}`))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(ioRep.Text, "STILL_ALIVE_OK") || !strings.Contains(ioRep.Text, "state=succeeded") {
		t.Fatalf("background process should complete uninterrupted with STILL_ALIVE_OK, got:\n%s", ioRep.Text)
	}
}

func TestC08_CollabCapabilityFiveOpsAndCatalogStability(t *testing.T) {
	st, _ := openCollabTestEnv(t)
	ctx := context.Background()
	for _, name := range []string{"master", "worker"} {
		if _, err := st.NewClientWithGrants(engine.Admin, name, "main", engine.DefaultClientGrants()); err != nil {
			t.Fatal(err)
		}
	}
	masterP := engine.Principal{Name: "master", Workspace: "main", Grants: engine.DefaultClientGrants()}
	workerP := engine.Principal{Name: "worker", Workspace: "main", Grants: engine.DefaultClientGrants()}

	// Strictly 5 top-level MCP primitives preserved
	mcpSrv := StoreMCP(st, masterP, Local(st, masterP))
	tools := mcpSrv.Tools()
	if len(tools) != 5 {
		t.Fatalf("expected strictly 5 top-level MCP primitives, got %d", len(tools))
	}

	// Worker enters standby via exec(capability="collab", operation="wait")
	waitDone := make(chan ToolReply, 1)
	go func() {
		rep, _ := Local(st, workerP)(engine.WithCollabSession(ctx, "s_w1"), "exec", json.RawMessage(`{"capability":"collab","operation":"wait","yield_ms":5000}`))
		waitDone <- rep
	}()
	time.Sleep(80 * time.Millisecond)

	// Master inspects board -> sees worker#1 in 'listening' state, then dispatches task
	boardRep, err := Local(st, masterP)(engine.WithCollabSession(ctx, "s_m1"), "exec", json.RawMessage(`{"capability":"collab","operation":"board"}`))
	if err != nil || !strings.Contains(boardRep.Text, "worker=worker#1") || !strings.Contains(boardRep.Text, "state=listening") {
		t.Fatalf("expected master board to show worker#1 state=listening, got err=%v text=%s", err, boardRep.Text)
	}

	t0 := time.Now()
	sendRep, err := Local(st, masterP)(engine.WithCollabSession(ctx, "s_m1"), "exec", json.RawMessage(`{"capability":"collab","operation":"send","arguments":{"to":"worker#1","kind":"task","body":"请执行前端构建检查"}}`))
	if err != nil || !strings.Contains(sendRep.Text, "delivery=woke_waiter") {
		t.Fatalf("expected master send to report delivery=woke_waiter, got err=%v text=%s", err, sendRep.Text)
	}

	wRep := <-waitDone
	if time.Since(t0) > 250*time.Millisecond {
		t.Fatalf("expected collab.wait to wake within 250ms, took %v", time.Since(t0))
	}
	if !strings.Contains(wRep.Text, "state=received") || !strings.Contains(wRep.Text, "请执行前端构建检查") {
		t.Fatalf("unexpected collab.wait wakeup reply: %s", wRep.Text)
	}

	// Timeout lifecycle: when wait window expires, unreg() runs before reply and returns state=timeout (not listening)
	tRep, err := Local(st, workerP)(engine.WithCollabSession(ctx, "s_w1"), "exec", json.RawMessage(`{"capability":"collab","operation":"wait","yield_ms":60}`))
	if err != nil || !strings.Contains(tRep.Text, "state=timeout") {
		t.Fatalf("expected wait expiry to return state=timeout, got err=%v text=%s", err, tRep.Text)
	}
	bAfter, _ := Local(st, masterP)(engine.WithCollabSession(ctx, "s_m1"), "exec", json.RawMessage(`{"capability":"collab","operation":"board"}`))
	if strings.Contains(bAfter.Text, "state=listening") {
		t.Fatalf("expected worker#1 to exit listening after wait timeout, got: %s", bAfter.Text)
	}
}

func TestC09_PeerLoopBreakerAndOwnerReset(t *testing.T) {
	st, _ := openCollabTestEnv(t)
	for _, name := range []string{"agent-a", "agent-b"} {
		if _, err := st.NewClientWithGrants(engine.Admin, name, "main", engine.DefaultClientGrants()); err != nil {
			t.Fatal(err)
		}
	}
	pA := engine.Principal{Name: "agent-a", Workspace: "main", Grants: engine.DefaultClientGrants()}
	pB := engine.Principal{Name: "agent-b", Workspace: "main", Grants: engine.DefaultClientGrants()}

	// The configured idle-hop budget succeeds without new execution evidence
	for i := 1; i <= engine.CollabMaxPeerHops; i++ {
		sender, target := pA, "agent-b"
		if i%2 == 0 {
			sender, target = pB, "agent-a"
		}
		msg, _, err := st.SendCollabMessage(sender, "", engine.CollabSendSpec{
			To:   target,
			Kind: "reply",
			Body: "ping-pong",
		})
		if err != nil {
			t.Fatalf("expected hop %d to succeed, got error: %v", i, err)
		}
		if msg.Hop != i {
			t.Fatalf("expected hop=%d, got %d", i, msg.Hop)
		}
	}

	// The next idle hop MUST be blocked by the loop breaker!
	if _, _, err := st.SendCollabMessage(pA, "", engine.CollabSendSpec{
		To:   "agent-b",
		Kind: "reply",
		Body: "收到，谢谢！",
	}); err == nil || !strings.Contains(err.Error(), "上限") {
		t.Fatalf("expected 9th consecutive peer hop to trigger loop breaker, got err=%v", err)
	}

	// Owner steps in with a steering message -> resets hop budget back to 1!
	time.Sleep(2 * time.Millisecond)
	if _, _, err := st.SendCollabMessage(engine.Admin, "owner", engine.CollabSendSpec{
		To:   "agent-a",
		Body: "继续对齐第二阶段部署脚本",
	}); err != nil {
		t.Fatal(err)
	}
	time.Sleep(2 * time.Millisecond)
	resetMsg, _, err := st.SendCollabMessage(pA, "", engine.CollabSendSpec{
		To:   "agent-b",
		Kind: "task",
		Body: "主人发话了，开始第二阶段",
	})
	if err != nil || resetMsg.Hop != 1 {
		t.Fatalf("expected owner message to reset peer hop back to 1, got hop=%d err=%v", resetMsg.Hop, err)
	}
}

func TestC10_AdminHTTPMobileCompanionAndSSESeq(t *testing.T) {
	st, _ := openCollabTestEnv(t)
	adminTok, _ := st.AdminToken()
	if _, err := st.NewClientWithGrants(engine.Admin, "chatgpt", "main", engine.DefaultClientGrants()); err != nil {
		t.Fatal(err)
	}
	chatP := engine.Principal{Name: "chatgpt", Workspace: "main", Grants: engine.DefaultClientGrants()}
	_, _ = Local(st, chatP)(engine.WithCollabSession(context.Background(), "s_http"), "exec", json.RawMessage(`{"command":"printf READY"}`))

	srv := httptest.NewServer(Server{
		Store:      st,
		AdminToken: adminTok,
	}.Handler())
	defer srv.Close()

	seqBefore, _ := st.CollabBoardWatch()

	// 1. Admin PATCH worker alias + POST /api/v1/collab/send + GET /api/v1/collab/board
	adminReq := func(method, path, body string) (int, map[string]any) {
		var rdr io.Reader
		if body != "" {
			rdr = bytes.NewBufferString(body)
		}
		req, _ := http.NewRequest(method, srv.URL+path, rdr)
		req.Header.Set("Authorization", "Bearer "+adminTok)
		req.Header.Set("Content-Type", "application/json")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		var out map[string]any
		_ = json.NewDecoder(resp.Body).Decode(&out)
		return resp.StatusCode, out
	}

	code, _ := adminReq(http.MethodPatch, "/api/v1/collab/workers/chatgpt%231", `{"owner_alias":"桌面主会话"}`)
	if code != 200 {
		t.Fatalf("PATCH worker alias failed: %d", code)
	}
	code, sendOut := adminReq(http.MethodPost, "/api/v1/collab/send", `{"to":"chatgpt#1","body":"来自电脑管理面板的顺风口信"}`)
	if code != 200 || sendOut["ok"] != true {
		t.Fatalf("POST /api/v1/collab/send failed: %d %+v", code, sendOut)
	}

	seqAfter, _ := st.CollabBoardWatch()
	if seqAfter <= seqBefore {
		t.Fatalf("expected CollabBoardWatch seq to advance for SSE push (%d -> %d)", seqBefore, seqAfter)
	}

	// 2. Pair a Mobile Companion device and test /m/api/status + /m/api/collab/send
	_ = st.SetRelayAddress("https://mcp.msru.cn")
	_, mobAdmin := adminReq(http.MethodGet, "/api/v1/mobile-remote", "")
	pin := mobAdmin["pin_code"].(string)

	pairResp, err := http.Post(srv.URL+"/m/api/pair", "application/json", strings.NewReader(`{"code":"`+pin+`","label":"Ciro iPhone"}`))
	if err != nil {
		t.Fatal(err)
	}
	var pairData map[string]any
	_ = json.NewDecoder(pairResp.Body).Decode(&pairData)
	pairResp.Body.Close()
	mobTok := pairData["token"].(string)

	mobReq := func(method, path, body string) (int, map[string]any) {
		var rdr io.Reader
		if body != "" {
			rdr = bytes.NewBufferString(body)
		}
		req, _ := http.NewRequest(method, srv.URL+path, rdr)
		req.Header.Set("Authorization", "Bearer "+mobTok)
		req.Header.Set("Content-Type", "application/json")
		resp, e := http.DefaultClient.Do(req)
		if e != nil {
			t.Fatal(e)
		}
		defer resp.Body.Close()
		var out map[string]any
		_ = json.NewDecoder(resp.Body).Decode(&out)
		return resp.StatusCode, out
	}

	mCode, mStatus := mobReq(http.MethodGet, "/m/api/status?lite=1", "")
	if mCode != 200 || len(mStatus["workers"].([]any)) == 0 {
		t.Fatalf("expected /m/api/status to include active workers, got %d %+v", mCode, mStatus)
	}
	mSendCode, _ := mobReq(http.MethodPost, "/m/api/collab/send", `{"to":"chatgpt#1","body":"来自手机随身遥控的顺风口信"}`)
	if mSendCode != 200 {
		t.Fatalf("POST /m/api/collab/send failed: %d", mSendCode)
	}

	// Verify chatgpt#1 receives BOTH desktop ("主人电脑") and mobile ("主人手机") owner messages!
	rep, err := Local(st, chatP)(engine.WithCollabSession(context.Background(), "s_http"), "exec", json.RawMessage(`{"command":"printf GOT_BOTH"}`))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(rep.Text, "主人电脑·最高指令") || !strings.Contains(rep.Text, "来自电脑管理面板的顺风口信") ||
		!strings.Contains(rep.Text, "主人手机·最高指令") || !strings.Contains(rep.Text, "来自手机随身遥控的顺风口信") {
		t.Fatalf("expected both desktop and mobile owner messages in envelope, got:\n%s", rep.Text)
	}
}

func TestC11_FourLayerSessionIdentityReplyDisambiguationAndCleanup(t *testing.T) {
	st, _ := openCollabTestEnv(t)
	ctx := context.Background()
	for _, name := range []string{"chatgpt", "gemini"} {
		if _, err := st.NewClientWithGrants(engine.Admin, name, "main", engine.DefaultClientGrants()); err != nil {
			t.Fatal(err)
		}
	}
	chatP := engine.Principal{Name: "chatgpt", Workspace: "main", Grants: engine.DefaultClientGrants()}
	gemP := engine.Principal{Name: "gemini", Workspace: "main", Grants: engine.DefaultClientGrants()}
	chatDisp := Local(st, chatP)
	gemDisp := Local(st, gemP)

	// 1. Tier 1 Native Conversation ID (_meta["openai/session"]) survives connection disconnect/reconnect
	metaConv1 := map[string]any{"openai/session": "anon_conv_111", "openai/locale": "zh-CN"}
	metaConv2 := map[string]any{"openai/session": "anon_conv_222"}
	c1a, err := chatDisp(engine.WithCollabCallMeta(engine.WithCollabSession(ctx, "mux_a"), metaConv1), "exec", json.RawMessage(`{"command":"printf C1A"}`))
	if err != nil || !strings.Contains(c1a.Text, "worker=chatgpt#1") || strings.Contains(c1a.Text, "handle=") {
		t.Fatalf("expected native session chatgpt#1 without handle prompt, got err=%v text=%s", err, c1a.Text)
	}
	st.CollabConnDisconnect("chatgpt", "mux_a")
	// Reconnect on brand-new mux_b with same openai/session -> MUST stay chatgpt#1!
	c1b, err := chatDisp(engine.WithCollabCallMeta(engine.WithCollabSession(ctx, "mux_b"), metaConv1), "exec", json.RawMessage(`{"command":"printf C1B"}`))
	if err != nil || !strings.Contains(c1b.Text, "worker=chatgpt#1") {
		t.Fatalf("expected native openai/session reconnect to keep chatgpt#1, got err=%v text=%s", err, c1b.Text)
	}
	// Parallel ChatGPT conversation gets chatgpt#2
	c2, err := chatDisp(engine.WithCollabCallMeta(engine.WithCollabSession(ctx, "mux_c"), metaConv2), "exec", json.RawMessage(`{"command":"printf C2"}`))
	if err != nil || !strings.Contains(c2.Text, "worker=chatgpt#2") {
		t.Fatalf("expected second openai/session to get chatgpt#2, got err=%v text=%s", err, c2.Text)
	}

	// 2. Tier 2 Handle Continuity vs Strict Connection Isolation (no blind unread-mail transfer!)
	g1a, err := gemDisp(engine.WithCollabSession(ctx, "stdio_proc1"), "exec", json.RawMessage(`{"command":"printf G1A"}`))
	if err != nil || !strings.Contains(g1a.Text, "worker=gemini#1") {
		t.Fatalf("expected gemini#1 on first stdio_proc1, got err=%v text=%s", err, g1a.Text)
	}
	gem1Handle := extractHeaderToken(g1a.Text, "handle=")
	if !strings.HasPrefix(gem1Handle, "ch_") {
		t.Fatalf("expected ch_ handle on non-native worker header, got %q in %s", gem1Handle, g1a.Text)
	}
	// Send mail to gemini#1, then disconnect stdio_proc1 -> gemini#1 becomes offline
	peerMsg, _, err := st.SendCollabMessage(chatP, "", engine.CollabSendSpec{
		FromWorker: "chatgpt#1",
		To:         "gemini#1",
		Kind:       "question",
		Body:       "请确认 Magterm v1.2.8 四层会话身份字段名",
	})
	if err != nil {
		t.Fatal(err)
	}
	st.CollabConnDisconnect("gemini", "stdio_proc1")
	boardOff, _ := st.CollabBoard(engine.Admin, true, 10)
	foundOff := false
	for _, w := range boardOff.Workers {
		if w.ID == "gemini#1" && w.State == "offline" {
			foundOff = true
		}
	}
	if !foundOff {
		t.Fatalf("expected gemini#1 state='offline' after stdio disconnect, got %+v", boardOff.Workers)
	}
	if len(boardOff.ObservedMeta) == 0 || !boardOff.ObservedMeta[0].HasNativeSession || boardOff.ObservedMeta[0].NativeSessionKey != "openai/session" {
		t.Fatalf("expected ObservedMeta to capture openai/session, got %+v", boardOff.ObservedMeta)
	}

	// A DIFFERENT Gemini conversation opens stdio_proc2 WITHOUT handle -> MUST become gemini#2 and NEVER steal gemini#1's mail!
	g2, err := gemDisp(engine.WithCollabSession(ctx, "stdio_proc2"), "exec", json.RawMessage(`{"command":"printf G2_OTHER_PROJECT"}`))
	if err != nil || !strings.Contains(g2.Text, "worker=gemini#2") {
		t.Fatalf("expected unproven new connection to allocate gemini#2, got err=%v text=%s", err, g2.Text)
	}
	if strings.Contains(g2.Text, "四层会话身份字段名") {
		t.Fatalf("CRITICAL CROSS-TALK: gemini#1 mail leaked into unproven gemini#2 connection! %s", g2.Text)
	}

	// Original Gemini conversation spawns stdio_proc3 and echoes its handle -> resumes gemini#1 and receives its mail!
	g1b, err := gemDisp(engine.WithCollabSession(ctx, "stdio_proc3"), "exec", json.RawMessage(`{"command":"printf G1_RESUMED","handle":"`+gem1Handle+`"}`))
	if err != nil || !strings.Contains(g1b.Text, "worker=gemini#1") || !strings.Contains(g1b.Text, "四层会话身份字段名") {
		t.Fatalf("expected handle=%s on new stdio_proc3 to resume gemini#1 and claim mail, got err=%v text=%s", gem1Handle, err, g1b.Text)
	}

	// 3. Reject manual From spoofing & ambiguous client-level To when >=2 workers are online
	if _, err := gemDisp(engine.WithCollabSession(ctx, "stdio_proc3"), "exec", json.RawMessage(`{"capability":"collab","operation":"send","handle":"`+gem1Handle+`","arguments":{"from":"chatgpt#1","to":"chatgpt#1","body":"spoof"}}`)); err == nil || !strings.Contains(err.Error(), "禁止手动指定") {
		t.Fatalf("expected manual from spoofing to be rejected, got err=%v", err)
	}
	if _, err := gemDisp(engine.WithCollabSession(ctx, "stdio_proc3"), "exec", json.RawMessage(`{"capability":"collab","operation":"send","handle":"`+gem1Handle+`","arguments":{"to":"chatgpt","body":"ambiguous"}}`)); err == nil || !strings.Contains(err.Error(), "独立对话工位") {
		t.Fatalf("expected client-level to='chatgpt' with 2 active workers to require disambiguation, got err=%v", err)
	}

	// 4. Piggybacked reply_to + reply_body auto-routes to chatgpt#1, inherits thread, and marks original 'replied'
	gReply, err := gemDisp(engine.WithCollabSession(ctx, "stdio_proc3"), "exec", json.RawMessage(`{"command":"printf DONE","handle":"`+gem1Handle+`","reply_to":"`+peerMsg.ID+`","reply_body":"已确认为 identity_kind 与 handle"}`))
	if err != nil || !strings.Contains(gReply.Text, "[magterm.reply ") || !strings.Contains(gReply.Text, "to=chatgpt#1") {
		t.Fatalf("expected piggybacked reply banner to chatgpt#1, got err=%v text=%s", err, gReply.Text)
	}
	boardReplied, _ := st.CollabBoard(engine.Admin, true, 10)
	var origAfter *engine.CollabMessage
	for i := range boardReplied.Messages {
		if boardReplied.Messages[i].ID == peerMsg.ID {
			origAfter = &boardReplied.Messages[i]
		}
	}
	if origAfter == nil || origAfter.State != "replied" || origAfter.RepliedByID == "" {
		t.Fatalf("expected original peer message state='replied', got %+v", origAfter)
	}

	// 5. Owner sends message -> AI replies via collab/reply -> auto-routes to owner!
	ownerMsg, _, err := st.SendCollabMessage(engine.Admin, "owner", engine.CollabSendSpec{
		To:   "gemini#1",
		Body: "做完后顺手回复我一下进度",
	})
	if err != nil {
		t.Fatal(err)
	}
	_, _ = gemDisp(engine.WithCollabSession(ctx, "stdio_proc3"), "exec", json.RawMessage(`{"command":"true","handle":"`+gem1Handle+`"}`))
	repToOwner, err := gemDisp(engine.WithCollabSession(ctx, "stdio_proc3"), "exec", json.RawMessage(`{"capability":"collab","operation":"reply","handle":"`+gem1Handle+`","arguments":{"reply_to":"`+ownerMsg.ID+`","body":"报告主人，全部单测已绿"}}`))
	if err != nil || !strings.Contains(repToOwner.Text, "to=owner") || !strings.Contains(repToOwner.Text, "delivery=delivered_owner") {
		t.Fatalf("expected collab/reply to owner message to auto-route to=owner, got err=%v text=%s", err, repToOwner.Text)
	}

	// 6. Prune idle/offline badges & ResetCollabState
	st.CollabConnDisconnect("gemini", "stdio_proc2")
	removed, err := st.PruneCollabWorkers(true)
	if err != nil || removed < 1 {
		t.Fatalf("expected PruneCollabWorkers to remove offline gemini#2, got removed=%d err=%v", removed, err)
	}
	if err := st.ResetCollabState(); err != nil {
		t.Fatal(err)
	}
	afterReset, err := gemDisp(engine.WithCollabSession(ctx, "stdio_fresh"), "exec", json.RawMessage(`{"command":"printf FRESH"}`))
	if err != nil || !strings.Contains(afterReset.Text, "worker=gemini#1") {
		t.Fatalf("expected ResetCollabState to restart worker numbering cleanly at gemini#1, got err=%v text=%s", err, afterReset.Text)
	}
}
