package gateway

import (
	"context"
	"crypto/ecdh"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"magterm/internal/engine"
)

func buildFakeCuaBinary(t *testing.T, dir string) string {
	t.Helper()
	script := filepath.Join(dir, "fake-cua.py")
	code := `#!/usr/bin/env python3
import json, sys, time

for raw in sys.stdin:
    raw = raw.strip()
    if not raw:
        continue
    msg = json.loads(raw)
    mid = msg.get("id")
    method = msg.get("method", "")
    if method == "initialize":
        resp = {
            "jsonrpc": "2.0", "id": mid,
            "result": {
                "protocolVersion": "2024-11-05",
                "capabilities": {"tools": {}},
                "serverInfo": {"name": "cua-driver", "version": "0.68.0"}
            }
        }
        sys.stdout.write(json.dumps(resp) + "\n")
        sys.stdout.flush()
    elif method == "tools/list":
        resp = {
            "jsonrpc": "2.0", "id": mid,
            "result": {"tools": [
                {"name": "observe", "description": "observe screen", "inputSchema": {"type": "object"}},
                {"name": "slow_click", "description": "slow click", "inputSchema": {"type": "object"}},
                {"name": "set_value", "description": "set value", "inputSchema": {"type": "object"}}
            ]}
        }
        sys.stdout.write(json.dumps(resp) + "\n")
        sys.stdout.flush()
    elif method == "tools/call":
        params = msg.get("params", {})
        name = params.get("name")
        if name == "slow_click":
            time.sleep(2.5)
            res = {"content": [{"type": "text", "text": "clicked"}], "isError": False}
        elif name == "observe":
            res = {
                "content": [{"type": "text", "text": "snapshot_id=sdeadbeef\n[3] AXSecureTextField sdeadbeef:3 value=\"TopSecret123!\""}],
                "structuredContent": {
                    "snapshot_id": "sdeadbeef",
                    "elements": [
                        {"index": 3, "role": "AXSecureTextField", "element_token": "sdeadbeef:3", "value": "StructSecret999!", "AXValue": "StructAXSecret!"},
                        {"index": 4, "type": "password", "element_token": "sdeadbeef:4", "text": "WebPass888!"},
                        {"index": 5, "role": "AXTextField", "value": "public-username"}
                    ]
                },
                "isError": False
            }
        else:
            res = {"content": [{"type": "text", "text": "ok"}], "isError": False}
        sys.stdout.write(json.dumps({"jsonrpc": "2.0", "id": mid, "result": res}) + "\n")
        sys.stdout.flush()
`
	if err := os.WriteFile(script, []byte(code), 0755); err != nil {
		t.Fatal(err)
	}
	return script
}

// 1 & 6 & 10: Remote CUA ownership isolation, StructuredContent password redaction, and CUA timeout effect="unknown"
func TestGeminiFix1_6_10_RemoteCuaIsolationRedactionAndTimeoutEffect(t *testing.T) {
	binDir := t.TempDir()
	fakeCua := buildFakeCuaBinary(t, binDir)
	t.Setenv("MAGTERM_CUA_BIN", fakeCua)

	remDir := t.TempDir()
	remStore, err := engine.Open(remDir)
	if err != nil {
		t.Fatal(err)
	}
	defer remStore.Close()
	_, _ = remStore.AddWorkspace(engine.Admin, engine.Workspace{Name: "remote", Root: remDir})
	remAdmin, _ := remStore.AdminToken()
	remSrv := httptest.NewServer(Server{Store: remStore, AdminToken: remAdmin, AllowRemote: true}.Handler())
	defer remSrv.Close()
	SetOSIdleEnabledForTest(remStore, false)

	hubDir := t.TempDir()
	hubStore, err := engine.Open(hubDir)
	if err != nil {
		t.Fatal(err)
	}
	defer hubStore.Close()
	SetOSIdleEnabledForTest(hubStore, false)
	_, _ = hubStore.AddWorkspace(engine.Admin, engine.Workspace{Name: "wsA", Root: hubDir})
	_, _ = hubStore.AddWorkspace(engine.Admin, engine.Workspace{Name: "wsB", Root: hubDir})
	if _, err := hubStore.AddNode(engine.Admin, engine.NodeCreate{
		Name: "mac-mini", Mode: "direct", URL: remSrv.URL, Token: remAdmin, DefaultCwd: remDir,
	}); err != nil {
		t.Fatal(err)
	}
	_, _ = hubStore.DB.Exec(`INSERT OR REPLACE INTO capability_bindings(capability,node,enabled,state,version,checked_at) VALUES('cua-driver','mac-mini',1,'ready','0.68.0',?)`, time.Now().UnixMilli())

	tokA, _ := hubStore.NewClientWithGrants(engine.Admin, "cua-alice", "wsA", engine.ClientGrants{AllowedNodes: []string{"mac-mini"}})
	tokB, _ := hubStore.NewClientWithGrants(engine.Admin, "ungranted-bob", "wsB", engine.ClientGrants{AllowedNodes: []string{"mac-mini"}})
	_, _ = hubStore.DB.Exec(`INSERT OR REPLACE INTO capability_grants(actor,capability,node,enabled) VALUES('cua-alice','cua-driver','mac-mini',1)`)

	pA, _ := hubStore.Auth(tokA, "")
	pB, _ := hubStore.Auth(tokB, "")

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	// Fix #6: Observe on remote mac-mini must redact passwords in BOTH text and StructuredContent!
	obsRep, err := Local(hubStore, pA)(ctx, "exec", json.RawMessage(`{"node":"mac-mini","capability":"cua-driver","operation":"observe","arguments":{}}`))
	if err != nil || obsRep.IsError {
		t.Fatalf("remote cua observe failed: rep=%+v err=%v", obsRep, err)
	}
	rawResult, _ := json.Marshal(obsRep)
	for _, secret := range []string{"TopSecret123!", "StructSecret999!", "StructAXSecret!", "WebPass888!"} {
		if strings.Contains(string(rawResult), secret) {
			t.Fatalf("password leaked in CUA response: %s -> %s", secret, string(rawResult))
		}
	}
	if !strings.Contains(string(rawResult), "public-username") {
		t.Fatalf("non-password field unexpectedly wiped: %s", string(rawResult))
	}
	// Follow-up write to secure token discovered ONLY in StructuredContent (sdeadbeef:4) must be blocked with effect=none!
	_, writeErr := Local(hubStore, pA)(ctx, "exec", json.RawMessage(`{"node":"mac-mini","capability":"cua-driver","operation":"set_value","arguments":{"element_token":"sdeadbeef:4","value":"hack"}}`))
	if writeErr == nil || engine.ErrorEffect(writeErr) != engine.EffectNone {
		t.Fatalf("expected password write block with effect=none, got: %v (effect=%q)", writeErr, engine.ErrorEffect(writeErr))
	}

	// Fix #1: Client A starts background/async CUA job on mac-mini; ungranted Client B CANNOT read or cancel it!
	asyncRep, err := Local(hubStore, pA)(ctx, "exec", json.RawMessage(`{"node":"mac-mini","capability":"cua-driver","operation":"slow_click","background":true,"arguments":{}}`))
	if err != nil {
		t.Fatalf("async remote cua launch failed: %v", err)
	}
	jobID, _ := asyncRep.Structured["job"].(string)
	if jobID == "" {
		t.Fatalf("missing mcpjob ID: %+v", asyncRep)
	}
	if _, bErr := Local(hubStore, pB)(ctx, "io", json.RawMessage(`{"node":"mac-mini","id":"`+jobID+`"}`)); bErr == nil {
		t.Fatalf("ungranted client B was allowed to read Client A's remote CUA job %s!", jobID)
	}

	// Fix #10: Dispatched CUA operation that times out MUST carry effect="unknown"!
	toRep, toErr := Local(hubStore, pA)(ctx, "exec", json.RawMessage(`{"node":"mac-mini","capability":"cua-driver","operation":"slow_click","timeout_s":1,"wait_ms":3000,"arguments":{}}`))
	if toErr != nil {
		if engine.ErrorEffect(toErr) != engine.EffectUnknown {
			t.Fatalf("timed-out CUA error missing effect=unknown: err=%v effect=%q", toErr, engine.ErrorEffect(toErr))
		}
	} else if !toRep.IsError || toRep.Effect != engine.EffectUnknown || toRep.Structured["effect"] != "unknown" {
		t.Fatalf("timed-out CUA reply missing effect=unknown: %+v", toRep)
	}
}

// 2: Cross-machine Emergency Stop synchronously kills already-forwarded remote tasks!
func TestGeminiFix2_CrossMachineEmergencyStopKillsForwardedRemoteTasks(t *testing.T) {
	remDir := t.TempDir()
	remStore, err := engine.Open(remDir)
	if err != nil {
		t.Fatal(err)
	}
	defer remStore.Close()
	_, _ = remStore.AddWorkspace(engine.Admin, engine.Workspace{Name: "remote", Root: remDir})
	remAdmin, _ := remStore.AdminToken()
	remSrv := httptest.NewServer(Server{Store: remStore, AdminToken: remAdmin, AllowRemote: true}.Handler())
	defer remSrv.Close()

	hubDir := t.TempDir()
	hubStore, err := engine.Open(hubDir)
	if err != nil {
		t.Fatal(err)
	}
	defer hubStore.Close()
	if _, err := hubStore.AddNode(engine.Admin, engine.NodeCreate{
		Name: "remote-worker", Mode: "direct", URL: remSrv.URL, Token: remAdmin, DefaultCwd: remDir,
	}); err != nil {
		t.Fatal(err)
	}

	markerBg := filepath.Join(remDir, "bg_finished.txt")
	markerFg := filepath.Join(remDir, "fg_finished.txt")

	_, err = Local(hubStore, engine.Admin)(context.Background(), "exec", json.RawMessage(`{"node":"remote-worker","workspace":"remote","background":true,"command":"sleep 1.2 && printf DONE > `+markerBg+`"}`))
	if err != nil {
		t.Fatal(err)
	}
	fgDone := make(chan struct{})
	go func() {
		defer close(fgDone)
		_, _ = Local(hubStore, engine.Admin)(context.Background(), "exec", json.RawMessage(`{"node":"remote-worker","workspace":"remote","wait_ms":5000,"command":"sleep 1.2 && printf DONE > `+markerFg+`"}`))
	}()
	time.Sleep(200 * time.Millisecond)

	if _, err := ControlHumanGate(hubStore, "stop"); err != nil {
		t.Fatal(err)
	}
	<-fgDone
	time.Sleep(1400 * time.Millisecond)

	if _, err := os.Stat(markerBg); err == nil {
		t.Fatal("background forwarded remote task still ran to completion after Stop!")
	}
	if _, err := os.Stat(markerFg); err == nil {
		t.Fatal("in-flight forwarded remote task still ran to completion after Stop!")
	}
}

// 3 & 5: Remote waiting_for_human resumes cleanly via io (with or without node),
// and answered RequestID never re-prompts on retry!
func TestGeminiFix3_5_RemoteHumanAskResumeAndAnsweredRequestIDDedup(t *testing.T) {
	remDir := t.TempDir()
	remStore, _ := engine.Open(remDir)
	defer remStore.Close()
	remTok, _ := remStore.AdminToken()
	remSrv := httptest.NewServer(Server{Store: remStore, AdminToken: remTok, AllowRemote: true}.Handler())
	defer remSrv.Close()

	hubDir := t.TempDir()
	hubStore, _ := engine.Open(hubDir)
	defer hubStore.Close()
	_, _ = hubStore.AddWorkspace(engine.Admin, engine.Workspace{Name: "ws", Root: hubDir})
	_, _ = hubStore.AddNode(engine.Admin, engine.NodeCreate{Name: "rem-mac", Mode: "direct", URL: remSrv.URL, Token: remTok})
	tok, _ := hubStore.NewClientWithGrants(engine.Admin, "agent-1", "ws", engine.ClientGrants{AllowedNodes: []string{"local", "rem-mac"}})
	p, _ := hubStore.Auth(tok, "")

	ctx := context.Background()
	askRep, err := Local(hubStore, p)(ctx, "exec", json.RawMessage(`{"node":"rem-mac","capability":"human","operation":"ask","background":true,"arguments":{"prompt":"请输入短信验证码","request_id":"  ask-otp-001  "}}`))
	if err != nil {
		t.Fatal(err)
	}
	jobID, _ := askRep.Structured["job"].(string)
	if jobID == "" {
		t.Fatalf("missing ask job ID: %+v", askRep)
	}

	if _, won, err := ResolveHumanAsk(hubStore, jobID, true, "849201", "console"); err != nil || !won {
		t.Fatalf("ResolveHumanAsk failed: won=%v err=%v", won, err)
	}

	ioWithNode, err := Local(hubStore, p)(ctx, "io", json.RawMessage(`{"node":"rem-mac","id":"`+jobID+`"}`))
	if err != nil || !strings.Contains(ioWithNode.Text, "849201") {
		t.Fatalf("remote human ask failed to resume via io(node=rem-mac): rep=%+v err=%v", ioWithNode, err)
	}
	ioNoNode, err := Local(hubStore, p)(ctx, "io", json.RawMessage(`{"id":"`+jobID+`"}`))
	if err != nil || !strings.Contains(ioNoNode.Text, "849201") {
		t.Fatalf("remote human ask failed to resume via io(id): rep=%+v err=%v", ioNoNode, err)
	}

	retryRep, err := Local(hubStore, p)(ctx, "exec", json.RawMessage(`{"node":"rem-mac","capability":"human","operation":"ask","request_id":"ask-otp-001","arguments":{"prompt":"请输入短信验证码"}}`))
	if err != nil || retryRep.Structured["job"] != jobID || !strings.Contains(retryRep.Text, "849201") {
		t.Fatalf("answered human ask re-prompted or mismatched on RequestID retry: rep=%+v err=%v", retryRep, err)
	}
	pending, _ := hubStore.PendingHumanAsks("")
	if len(pending) != 0 {
		t.Fatalf("expected 0 pending asks after retry, got: %+v", pending)
	}
}

// 4: Corrupted / incomplete / wrong-type agent-status.json strictly fails closed (Stopped: true).
func TestGeminiFix4_CorruptedAgentStatusFailsClosed(t *testing.T) {
	badPayloads := []string{
		`{}`,
		`{"stopped":false}`,
		`{"paused":false,"stopped":false}`,
		`{"paused":false,"stopped":"no","updated_at":12345}`,
		`{"paused":"no","stopped":false,"updated_at":12345}`,
		`{"paused":false,"stopped":false,"updated_at":0}`,
		`{"paused":false,"stopped":false,"updated_at":"12345"}`,
		`{"paused":false,"stopped":false,"updated_at":12345,"extra":1}`,
		`{"paused":true,"stopped":true,"updated_at":12345}`,
		`{"paused":false,"stopped":false,"updated_at":12345} trailing`,
	}
	for i, raw := range badPayloads {
		dir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, "agent-status.json"), []byte(raw), 0600); err != nil {
			t.Fatal(err)
		}
		ResetGateCacheForDir(dir)
		st := LoadGateStatusFromDir(dir)
		if !st.Stopped {
			t.Fatalf("case #%d (%s) failed OPEN instead of Stopped: %+v", i, raw, st)
		}
	}
}

// 7: Real Glass CLI schema (no "id" field on link creation), scoped per-job revocation
// preserving other devices' passes, cancel/expire cleanup, SQLite persistence, and honest audit.
func TestGeminiFix7_GlassRealCLIScopedRevocationAndCancelCleanup(t *testing.T) {
	glassCfg := t.TempDir()
	t.Setenv("GLASS_CONFIG_DIR", glassCfg)

	otherCodeHash := func(s string) string { h := sha256.Sum256([]byte(s)); return hex.EncodeToString(h[:]) }("other-link")
	handCode := "secret-handoff-code-1"
	handLinkHash := func(s string) string { h := sha256.Sum256([]byte(s)); return hex.EncodeToString(h[:]) }(handCode)

	accessPath := filepath.Join(glassCfg, "access.json")
	initAccess := map[string]any{
		"links": []any{
			map[string]any{"hash": handLinkHash, "expires": 9999999999},
		},
		"passes": []any{
			map[string]any{"hash": "aaaa1111bbbb2222cccc3333", "link": otherCodeHash, "device": "Owner iPad"},
			map[string]any{"hash": "dddd4444eeee5555ffff6666", "link": handLinkHash, "device": "Handoff Browser"},
		},
	}
	rawAccess, _ := json.Marshal(initAccess)
	_ = os.WriteFile(accessPath, rawAccess, 0600)

	failRevokeFile := filepath.Join(glassCfg, "fail_revoke")
	fakeGlass := filepath.Join(glassCfg, "glass")
	script := "#!/usr/bin/env python3\nimport json, os, sys\nargs = sys.argv[1:]\n" +
		"if args[:1] == ['status']:\n" +
		"    print(json.dumps({'running': True, 'remote_ready': True, 'status': {'capturing': True, 'accessibility': True}}))\n" +
		"elif '--list' in args:\n" +
		"    doc = json.load(open(" + strconvQuoteTest(accessPath) + "))\n" +
		"    print(json.dumps({'passes': [{'id': p['hash'][:8], 'device': p.get('device','')} for p in doc.get('passes', [])]}))\n" +
		"elif '--revoke' in args:\n" +
		"    if os.path.exists(" + strconvQuoteTest(failRevokeFile) + "):\n" +
		"        sys.stderr.write('simulated revoke failure\\n')\n" +
		"        sys.exit(1)\n" +
		"    idx = args.index('--revoke')\n" +
		"    target = args[idx+1] if idx+1 < len(args) and not args[idx+1].startswith('--') else ''\n" +
		"    doc = json.load(open(" + strconvQuoteTest(accessPath) + "))\n" +
		"    if target == '':\n" +
		"        doc['passes'] = []\n" +
		"        doc['links'] = []\n" +
		"        json.dump(doc, open(" + strconvQuoteTest(accessPath) + ", 'w'))\n" +
		"        print(json.dumps({'revoked': 2}))\n" +
		"    else:\n" +
		"        doc['passes'] = [p for p in doc['passes'] if not p['hash'].startswith(target)]\n" +
		"        json.dump(doc, open(" + strconvQuoteTest(accessPath) + ", 'w'))\n" +
		"        print(json.dumps({'revoked': 1}))\n" +
		"elif args[:1] == ['link']:\n" +
		"    print(json.dumps({'url': 'https://glassdesk.dev/app/#r=hostpub&l=" + handCode + "', 'link_expires': 1999999999, 'grant_secs': 1800, 'summary': 'Works on one device'}))\n"
	if err := os.WriteFile(fakeGlass, []byte(script), 0755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("MAGTERM_GLASS_BIN", fakeGlass)

	stDir := t.TempDir()
	st, err := engine.Open(stDir)
	if err != nil {
		t.Fatal(err)
	}

	ctx := context.Background()
	rep, err := Local(st, engine.Admin)(ctx, "exec", json.RawMessage(`{"capability":"glass","operation":"request_takeover","background":true,"arguments":{"prompt":"请接管完成扫码"}}`))
	if err != nil {
		t.Fatal(err)
	}
	jobID, _ := rep.Structured["job"].(string)

	_ = st.Close()
	glassMu.Lock()
	glassLeasesByJob = map[string]GlassTakeoverLease{}
	glassMu.Unlock()

	st, err = engine.Open(stDir)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	_ = os.WriteFile(failRevokeFile, []byte("1"), 0600)
	if rErr := RevokeGlassTakeoverForJob(st, jobID); rErr == nil {
		t.Fatal("expected RevokeGlassTakeoverForJob to surface CLI failure")
	}
	var falseAuditCount int
	_ = st.DB.QueryRow(`SELECT COUNT(1) FROM audit WHERE action='glass.link_revoked'`).Scan(&falseAuditCount)
	if falseAuditCount != 0 {
		t.Fatalf("falsely recorded glass.link_revoked when CLI failed!")
	}
	_ = os.Remove(failRevokeFile)

	if _, err := Local(st, engine.Admin)(ctx, "io", json.RawMessage(`{"id":"`+jobID+`","signal":"SIGTERM"}`)); err != nil {
		t.Fatalf("cancel handoff job failed: %v", err)
	}
	afterRaw, _ := os.ReadFile(accessPath)
	if strings.Contains(string(afterRaw), "dddd4444") {
		t.Fatalf("handoff pass dddd4444 was NOT revoked on job cancel: %s", string(afterRaw))
	}
	if !strings.Contains(string(afterRaw), "aaaa1111") {
		t.Fatalf("single-job revoke wiped unrelated Owner iPad pass aaaa1111! %s", string(afterRaw))
	}
}

func strconvQuoteTest(s string) string {
	b, _ := json.Marshal(s)
	return string(b)
}

// 8: Frontend 3.5s poll (renderHumanAsks) preserves unsubmitted verification code in <input class="ask-input">.
func TestGeminiFix8_FrontendPollPreservesHumanAskInputDraft(t *testing.T) {
	appJS, err := os.ReadFile("web/app.js")
	if err != nil {
		t.Fatal(err)
	}
	src := string(appJS)
	startIdx := strings.Index(src, "function renderHumanAsks()")
	endIdx := strings.Index(src, "async function refreshHumanAsks()")
	if startIdx < 0 || endIdx < 0 {
		t.Fatal("renderHumanAsks not found in web/app.js")
	}
	fnBody := src[startIdx:endIdx]

	nodeHarness := `
class FakeEl {
  constructor(tag, text, cls) {
    this.tagName = tag.toUpperCase();
    this.textContent = text ?? "";
    this.className = cls ?? "";
    this.children = [];
    this.dataset = {};
    this.value = "";
    this.hidden = false;
    this.href = "";
  }
  append(...els) { for (const e of els) { e.parent = this; this.children.push(e); } }
  prepend(e) { e.parent = this; this.children.unshift(e); }
  remove() { if (this.parent) this.parent.children = this.parent.children.filter(x => x !== this); }
  replaceChildren() { this.children = []; }
  addEventListener() {}
  querySelector(sel) {
    const cls = sel.startsWith(".") ? sel.slice(1) : sel;
    for (const c of this.children) {
      if ((c.className || "").split(/\s+/).includes(cls)) return c;
      const found = c.querySelector(cls);
      if (found) return found;
    }
    return null;
  }
}
const banner = new FakeEl("div");
const $ = id => id === "human-asks-banner" ? banner : null;
const node = (tag, text, cls) => new FakeEl(tag, text, cls);
const document = { createElement: tag => new FakeEl(tag) };
const me = { admin: true };
let pendingHumanAsks = [{ job_id: "mcpjob-1", actor: "claude", node: "local", kind: "ask", prompt: "输入验证码", allow_input: true, choices: ["重试"] }];
const submitHumanAskAnswer = () => {};
` + fnBody + `
renderHumanAsks();
const inputBefore = banner.querySelector(".ask-input");
inputBefore.value = "938471";
renderHumanAsks();
renderHumanAsks();
renderHumanAsks();
const inputAfter = banner.querySelector(".ask-input");
if (inputAfter !== inputBefore || inputAfter.value !== "938471") {
  console.error("DRAFT_WIPED", inputAfter?.value);
  process.exit(1);
}
console.log("DRAFT_PRESERVED:" + inputAfter.value);
`
	out, err := exec.Command("node", "-e", nodeHarness).CombinedOutput()
	if err != nil || !strings.Contains(string(out), "DRAFT_PRESERVED:938471") {
		t.Fatalf("renderHumanAsks wiped draft input across poll cycles: err=%v out=%s", err, string(out))
	}
}

// 9: Max-length 600-rune CJK/emoji human_ask fits RFC 8291 Web Push without silent drop,
// and push endpoint failure surfaces explicit error + audit log.
func TestGeminiFix9_WebPushLargePromptTruncatesCleanlyAndSurfacesErrors(t *testing.T) {
	var received atomic.Int32
	var failMode atomic.Bool
	pushSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if failMode.Load() {
			http.Error(w, "upstream push outage", http.StatusInternalServerError)
			return
		}
		b, _ := io.ReadAll(r.Body)
		if len(b) > 0 && len(b) <= 4096 {
			received.Add(1)
		}
		w.WriteHeader(http.StatusCreated)
	}))
	defer pushSrv.Close()

	st, err := engine.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	uaPriv, _ := ecdh.P256().GenerateKey(rand.Reader)
	authSec := make([]byte, 16)
	_, _ = rand.Read(authSec)
	_, err = UpsertWebPushSubscription(st.Dir, "Owner iPhone", pushSrv.URL+"/push/1", WebPushKeys{
		P256dh: base64.RawURLEncoding.EncodeToString(uaPriv.PublicKey().Bytes()),
		Auth:   base64.RawURLEncoding.EncodeToString(authSec),
	})
	if err != nil {
		t.Fatal(err)
	}

	longPrompt := strings.Repeat("验🔐证码确认", 100)
	longChoices := make([]string, 6)
	for i := range longChoices {
		longChoices[i] = strings.Repeat("选项确认通过测试", 10)
	}
	_, rec, _, err := st.StartHumanAsk(engine.Admin, engine.HumanAskSpec{
		Node: "local", Kind: "ask", Prompt: longPrompt, Choices: longChoices, AllowInput: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	status, err := DispatchHumanAskWebPush(st, rec)
	if err != nil || status.Delivered != 1 || received.Load() != 1 || !status.Truncated {
		t.Fatalf("large valid human_ask push dropped or failed: status=%+v received=%d err=%v", status, received.Load(), err)
	}

	failMode.Store(true)
	_, rec2, _, err := st.StartHumanAsk(engine.Admin, engine.HumanAskSpec{
		Node: "local", Kind: "confirm", Prompt: "确认执行生产变更？",
	})
	if err != nil {
		t.Fatal(err)
	}
	status2, err2 := DispatchHumanAskWebPush(st, rec2)
	if err2 == nil || status2.LastError == "" {
		t.Fatalf("expected explicit error when Web Push gateway returns 500, got status=%+v err=%v", status2, err2)
	}
	var auditFailures int
	_ = st.DB.QueryRow(`SELECT COUNT(1) FROM audit WHERE action='webpush.delivery_failed'`).Scan(&auditFailures)
	if auditFailures == 0 {
		t.Fatal("expected webpush.delivery_failed audit entry on push HTTP 500")
	}
}
