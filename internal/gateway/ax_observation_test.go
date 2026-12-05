package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"magterm/internal/engine"
)

func TestAXGatewayReadOnlySelfAndRejectedCatalog(t *testing.T) {
	s, _ := openCollabTestEnv(t)
	p := reliabilityClient(t, s, "axprobe")
	d := Local(s, p)
	ctx := v2Context("axprobe")
	_, err := d(ctx, "exec", json.RawMessage(`{"capability":"catalog","operation":"search","arguments":{"query":"wake"},"task":"SHOULD_NOT_REGISTER"}`))
	if err == nil || !strings.Contains(err.Error(), "checkin") || engine.ErrorEffect(err) != engine.EffectNone {
		t.Fatalf("unexpected rejection: %v", err)
	}
	var n int
	if e := s.DB.QueryRow("SELECT COUNT(*) FROM collab_workers WHERE actor=?", "axprobe").Scan(&n); e != nil || n != 0 {
		t.Fatalf("rejected call changed worker state: %d %v", n, e)
	}
	r := reliabilityCall(t, d, ctx, "nodes", map[string]any{"action": "inspect", "id": "self"})
	if !strings.Contains(r.Text, `"identity_state":"unresolved"`) {
		t.Fatal(r.Text)
	}
	reliabilityCall(t, d, ctx, "exec", map[string]any{"capability": "collab", "operation": "checkin", "arguments": map[string]any{"role": "self test"}})
	var before, after int64
	if e := s.DB.QueryRow("SELECT call_seq FROM collab_workers WHERE id=?", "axprobe#1").Scan(&before); e != nil {
		t.Fatal(e)
	}
	msg, _, e := s.SendCollabMessage(engine.Admin, "owner", engine.CollabSendSpec{To: "axprobe#1", Kind: "question", Body: "DO_NOT_CONSUME"})
	if e != nil {
		t.Fatal(e)
	}
	for _, x := range []struct {
		tool string
		args map[string]any
	}{
		{"nodes", map[string]any{"action": "inspect", "id": "self"}},
		{"exec", map[string]any{"capability": "collab", "operation": "self"}},
	} {
		r := reliabilityCall(t, d, ctx, x.tool, x.args)
		if !strings.Contains(r.Text, `"worker_id":"axprobe#1"`) || !strings.Contains(r.Text, `"unread_count":1`) || strings.Contains(r.Text, "DO_NOT_CONSUME") {
			t.Fatal(r.Text)
		}
	}
	if e := s.DB.QueryRow("SELECT call_seq FROM collab_workers WHERE id=?", "axprobe#1").Scan(&after); e != nil || before != after {
		t.Fatalf("self advanced call seq %d -> %d, %v", before, after, e)
	}
	if st := reliabilityState(t, s, msg.ID); st.State != "queued" {
		t.Fatal(st.State)
	}
	_, err = d(ctx, "exec", json.RawMessage(`{"capability":"collab","operation":"self","arguments":{"worker":"victim#1"}}`))
	if !errors.Is(err, engine.ErrDenied) {
		t.Fatalf("expected denied: %v", err)
	}
}
func TestAXGatewayWakeDiscoveryAndInspectRecovery(t *testing.T) {
	s, _ := openCollabTestEnv(t)
	p := reliabilityClient(t, s, "axprobe")
	d := Local(s, p)
	ctx := v2Context("axprobe")
	r := reliabilityCall(t, d, ctx, "nodes", map[string]any{"action": "search", "query": "wake", "kind": "help"})
	if !strings.Contains(r.Text, "collab.wake") {
		t.Fatal(r.Text)
	}
	_, e := d(ctx, "nodes", json.RawMessage(`{"action":"inspect","id":"nonexistent"}`))
	if !errors.Is(e, engine.ErrNotFound) || !strings.Contains(e.Error(), "exact returned result ID") {
		t.Fatalf("missing recovery: %v", e)
	}
}
func TestAXGatewayStructuredMailAndJobsHUD(t *testing.T) {
	s, ws := openCollabTestEnv(t)
	p := reliabilityClient(t, s, "axprobe")
	d := Local(s, p)
	ctx := v2Context("axprobe")
	reliabilityCall(t, d, ctx, "exec", map[string]any{"cwd": ws, "command": "true", "task": "probe"})
	m, _, e := s.SendCollabMessage(engine.Admin, "owner", engine.CollabSendSpec{To: "axprobe#1", Kind: "steer", Body: "OWNER_BODY_PROBE"})
	if e != nil {
		t.Fatal(e)
	}
	r := reliabilityCall(t, d, ctx, "exec", map[string]any{"capability": "collab", "operation": "board"})
	mail, ok := r.Structured["mail"].([]engine.CollabMessage)
	if !ok || len(mail) != 1 || mail[0].ID != m.ID || mail[0].Body != "OWNER_BODY_PROBE" {
		t.Fatalf("structured mail absent: %+v", r.Structured)
	}
	r = reliabilityCall(t, d, ctx, "exec", map[string]any{"cwd": ws, "command": "sleep 8", "background": true})
	id := extractHeaderToken(r.Text, "job=")
	if id == "" {
		t.Fatal(r.Text)
	}
	defer d(ctx, "io", json.RawMessage(`{"id":"`+id+`","signal":"SIGTERM","wait_ms":200}`))
	r = reliabilityCall(t, d, ctx, "jobs", map[string]any{"state": "active", "limit": 5})
	if !strings.Contains(r.Text, "bg_jobs=") || strings.Contains(r.Text, "job_yielded=") {
		t.Fatal(r.Text)
	}
}

func TestAXGatewayFeedbackScopeIdempotencyAndAdmin(t *testing.T) {
	s, ws := openCollabTestEnv(t)
	tok, e := s.NewClientWithGrants(engine.Admin, "chatgpt", "main", engine.DefaultClientGrants())
	if e != nil {
		t.Fatal(e)
	}
	p, e := s.Auth(tok, "")
	if e != nil {
		t.Fatal(e)
	}
	d := Local(s, p)
	a := v2Context("ax-a")
	b := v2Context("ax-b")
	reliabilityCall(t, d, a, "exec", map[string]any{"command": "true", "cwd": ws, "task": "a"})
	reliabilityCall(t, d, b, "exec", map[string]any{"command": "echo OTHER_SCOPE_PRIVATE_MARKER", "cwd": ws, "task": "b"})
	reliabilityCall(t, d, a, "nodes", map[string]any{"action": "search", "query": "wake", "kind": "help"})
	_, e = d(a, "nodes", json.RawMessage(`{"action":"inspect","id":"missing"}`))
	if !errors.Is(e, engine.ErrNotFound) {
		t.Fatal(e)
	}
	args := map[string]any{"capability": "feedback", "operation": "submit", "request_id": "ax-feedback-1", "arguments": map[string]any{"body": "目录恢复路径需更直观"}}
	r := reliabilityCall(t, d, a, "exec", args)
	r2 := reliabilityCall(t, d, a, "exec", args)
	if r.Structured["id"] != r2.Structured["id"] || r2.Structured["reused"] != true {
		t.Fatalf("idempotence: %v %v", r.Structured, r2.Structured)
	}
	list, e := s.ListAXObservations(engine.Admin, engine.AXQueryFilter{})
	if e != nil || len(list.Items) != 1 {
		t.Fatalf("list: %v %+v", e, list)
	}
	obs := list.Items[0]
	if obs.GatewayContext.WorkerID == "" {
		t.Fatal("missing scope")
	}
	var found bool
	for _, tr := range obs.SanitizedTraces.Calls {
		if tr.Tool == "nodes" && tr.Operation == "inspect" && tr.ErrClass == "not_found" {
			found = true
		}
	}
	if !found {
		t.Fatalf("missing error evidence: %+v", obs.SanitizedTraces)
	}
	raw, _ := json.Marshal(obs)
	if strings.Contains(string(raw), "OTHER_SCOPE_PRIVATE_MARKER") {
		t.Fatal("payload leak")
	}
	admin, e := s.AdminToken()
	if e != nil {
		t.Fatal(e)
	}
	h := Server{Store: s, AdminToken: admin}.Handler()
	call := func(method, path, key, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, "http://127.0.0.1:18780"+path, strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+key)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		return w
	}
	path := "/api/v1/ax/observations"
	for _, x := range []struct{ method, path, body string }{{"GET", path, ""}, {"GET", path + "/export", ""}, {"PATCH", path + "/" + obs.ID, `{"status":"accepted"}`}} {
		w := call(x.method, x.path, tok, x.body)
		if w.Code != http.StatusForbidden {
			t.Fatalf("non-admin %s: %d", x.path, w.Code)
		}
	}
	if w := call("GET", path, admin, ""); w.Code != 200 || !strings.Contains(w.Body.String(), obs.ID) {
		t.Fatalf("admin list %d %s", w.Code, w.Body.String())
	}
	if w := call("PATCH", path+"/"+obs.ID, admin, `{"status":"accepted"}`); w.Code != 200 {
		t.Fatalf("triage %d %s", w.Code, w.Body.String())
	}
	if w := call("GET", path+"/export", admin, ""); w.Code != 200 || !strings.Contains(w.Body.String(), obs.ID) {
		t.Fatalf("export %d %s", w.Code, w.Body.String())
	}
	promote := path + "/" + obs.ID + "/memo"
	body := `{"title":"Reviewed AX requirement","body":"Validate tool recovery","workspace":"main"}`
	if w := call("POST", promote, tok, body); w.Code != http.StatusForbidden {
		t.Fatalf("non-owner promote %d", w.Code)
	}
	var first struct {
		Observation engine.AXObservation `json:"observation"`
		Memo        engine.Memo          `json:"memo"`
		Reused      bool                 `json:"reused"`
	}
	w := call("POST", promote, admin, body)
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &first) != nil || first.Reused || first.Memo.ID == "" || first.Observation.OwnerTriage.ResolutionRef != first.Memo.ID {
		t.Fatalf("promote %d %s", w.Code, w.Body.String())
	}
	if first.Memo.Body != "AX: "+obs.ID+"\nValidate tool recovery" || first.Memo.Workspace != "main" {
		t.Fatalf("unexpected requirement scope or raw feedback leak: %+v", first.Memo)
	}
	w = call("POST", promote, admin, body)
	var again struct {
		Memo   engine.Memo `json:"memo"`
		Reused bool        `json:"reused"`
	}
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &again) != nil || !again.Reused || again.Memo.ID != first.Memo.ID {
		t.Fatalf("repeat promote %d %s", w.Code, w.Body.String())
	}
	memos, e := s.ListMemos(engine.Admin, engine.MemoListFilter{Query: "Reviewed AX requirement"})
	if e != nil || len(memos.Items) != 1 {
		t.Fatalf("duplicate requirement: %+v %v", memos, e)
	}
}

func TestAXGatewayFrictionAndExactJobs(t *testing.T) {
	s, ws := openCollabTestEnv(t)
	p := reliabilityClient(t, s, "axprobe")
	d := Local(s, p)
	ctx := v2Context("axprobe")
	r := reliabilityCall(t, d, ctx, "exec", map[string]any{"command": "printf 'AX_BODY\\n'", "cwd": ws, "task": "probe", "friction": "需要更容易发现续读位置", "request_id": "friction-probe"})
	if !strings.Contains(r.Text, "friction=recorded") || !strings.Contains(r.Text, "AX_BODY\n") {
		t.Fatal(r.Text)
	}
	r2 := reliabilityCall(t, d, ctx, "exec", map[string]any{"command": "printf 'AX_BODY\\n'", "cwd": ws, "task": "probe", "friction": "需要更容易发现续读位置", "request_id": "friction-probe"})
	if !strings.Contains(r2.Text, "reused=true") {
		t.Fatal(r2.Text)
	}
	r = reliabilityCall(t, d, ctx, "exec", map[string]any{"command": "sleep 8", "cwd": ws, "background": true, "friction": "观察后台任务"})
	id := extractHeaderToken(r.Text, "job=")
	if id == "" {
		t.Fatal(r.Text)
	}
	defer d(ctx, "io", json.RawMessage(`{"id":"`+id+`","signal":"SIGTERM","wait_ms":200}`))
	r = reliabilityCall(t, d, ctx, "jobs", map[string]any{"state": "running", "node": "local", "limit": 5})
	if !strings.Contains(r.Text, id) || strings.Contains(r.Text, "state=succeeded") {
		t.Fatal(r.Text)
	}
	_, err := d(ctx, "jobs", json.RawMessage(`{"state":"does-not-exist"}`))
	if err == nil {
		t.Fatal("unknown state silently accepted")
	}
	r = reliabilityCall(t, d, ctx, "exec", map[string]any{"command": "printf 'AX_LAST\\n'", "cwd": ws, "friction": "-----BEGIN PRIVATE KEY-----"})
	if !strings.Contains(r.Text, "friction=skipped") || !strings.Contains(r.Text, "AX_LAST\n") {
		t.Fatal(r.Text)
	}
	list, e := s.ListAXObservations(engine.Admin, engine.AXQueryFilter{})
	if e != nil || len(list.Items) != 2 {
		t.Fatalf("observations=%d err=%v", len(list.Items), e)
	}
}

func TestAXContinuityCompletedEffectAfterContextRollback(t *testing.T) {
	s, ws := openCollabTestEnv(t)
	p := reliabilityClient(t, s, "axcontinuity")
	d := Local(s, p)
	a, b := v2Context("before-branch"), v2Context("after-branch")
	args := map[string]any{"command": "printf 'published\n' >> release-fixture.txt", "cwd": ws, "task": "release fixture", "request_id": "release-fixture-unique"}
	r := reliabilityCall(t, d, a, "exec", args)
	id := extractHeaderToken(r.Text, "job=")
	if id == "" {
		t.Fatal(r.Text)
	}
	if content, e := os.ReadFile(filepath.Join(ws, "release-fixture.txt")); e != nil || string(content) != "published\n" {
		t.Fatal(string(content), e)
	}
	reliabilityCall(t, d, b, "exec", map[string]any{"capability": "collab", "operation": "checkin", "arguments": map[string]any{"role": "new context"}})
	self := func(ctx context.Context) ToolReply {
		return reliabilityCall(t, d, ctx, "exec", map[string]any{"capability": "collab", "operation": "self"})
	}
	if r := self(b); strings.Contains(r.Text, id) {
		t.Fatal("sibling execution receipt leaked", r.Text)
	}
	r = self(a)
	if !strings.Contains(r.Text, id) || !strings.Contains(r.Text, `"state":"succeeded"`) || !strings.Contains(r.Text, `"exit_code":0`) || strings.Contains(r.Text, "release-fixture.txt") {
		t.Fatal(r.Text)
	}
	r = reliabilityCall(t, d, b, "exec", args)
	if content, e := os.ReadFile(filepath.Join(ws, "release-fixture.txt")); e != nil || string(content) != "published\n" {
		t.Fatal("duplicate external effect", string(content), e)
	}
	if r := self(b); strings.Contains(r.Text, id) {
		t.Fatal("replay transferred worker binding", r.Text)
	}
	if r := self(a); !strings.Contains(r.Text, id) {
		t.Fatal("receipt disappeared", r.Text)
	}
}

func TestAXContinuityOwnerBindingHTTPAndReadOnlyMCP(t *testing.T) {
	s, ws := openCollabTestEnv(t)
	tok, e := s.NewClientWithGrants(engine.Admin, "axhandoff", "main", engine.DefaultClientGrants())
	if e != nil {
		t.Fatal(e)
	}
	p, e := s.Auth(tok, "")
	if e != nil {
		t.Fatal(e)
	}
	d := Local(s, p)
	a, b, c := v2Context("handoff-old"), v2Context("handoff-new"), v2Context("handoff-other")
	old := reliabilityCall(t, d, a, "exec", map[string]any{"command": "printf 'released\\n' >> release-handoff.txt", "cwd": ws, "task": "release fixture", "request_id": "handoff-release-once"})
	id := extractHeaderToken(old.Text, "job=")
	pred := extractHeaderToken(old.Text, "worker=")
	if id == "" || pred == "" {
		t.Fatal(old.Text)
	}
	fresh := reliabilityCall(t, d, b, "exec", map[string]any{"command": "true", "cwd": ws, "task": "resume fixture"})
	succ := extractHeaderToken(fresh.Text, "worker=")
	third := reliabilityCall(t, d, c, "exec", map[string]any{"command": "true", "cwd": ws, "task": "unrelated fixture"})
	other := extractHeaderToken(third.Text, "worker=")
	if succ == "" || other == "" || pred == succ || succ == other {
		t.Fatal(fresh.Text, third.Text)
	}
	q := map[string]any{"capability": "collab", "operation": "continuity"}
	v := reliabilityCall(t, d, b, "exec", q)
	if !strings.Contains(v.Text, `"linked":false`) || strings.Contains(v.Text, id) {
		t.Fatal(v.Text)
	}
	admin, e := s.AdminToken()
	if e != nil {
		t.Fatal(e)
	}
	h := Server{Store: s, AdminToken: admin}.Handler()
	call := func(method, path, key, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, "http://127.0.0.1:18780"+path, strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+key)
		req.Header.Set("Content-Type", "application/json")
		r := httptest.NewRecorder()
		h.ServeHTTP(r, req)
		return r
	}
	base := "/api/v1/collab/continuity"
	body := `{"predecessor":"` + pred + `"}`
	if r := call("PUT", base+"/"+succ, tok, body); r.Code < 400 {
		t.Fatal("non-owner bound lineage", r.Code, r.Body.String())
	}
	if r := call("PUT", base+"/"+succ, admin, body); r.Code != 200 {
		t.Fatal(r.Code, r.Body.String())
	}
	if r := call("GET", base+"/"+succ, admin, ""); r.Code != 200 || !strings.Contains(r.Body.String(), id) {
		t.Fatal(r.Code, r.Body.String())
	}
	if r := call("GET", "/api/v1/collab/board?include_idle=1", admin, ""); r.Code != 200 || !strings.Contains(r.Body.String(), `"continuity_links"`) {
		t.Fatal(r.Code, r.Body.String())
	}
	m, _, e := s.SendCollabMessage(engine.Admin, "owner", engine.CollabSendSpec{To: succ, Kind: "question", Body: "DO_NOT_CONSUME_ON_CONTINUITY"})
	if e != nil {
		t.Fatal(e)
	}
	seq := func(w string) int64 {
		t.Helper()
		var n int64
		if e := s.DB.QueryRow("SELECT call_seq FROM collab_workers WHERE id=?", w).Scan(&n); e != nil {
			t.Fatal(e)
		}
		return n
	}
	beforePred, beforeSucc := seq(pred), seq(succ)
	v = reliabilityCall(t, d, b, "nodes", map[string]any{"action": "inspect", "id": "self"})
	if !strings.Contains(v.Text, `"continuity_linked":true`) || !strings.Contains(v.Text, "operation=\"continuity\"") {
		t.Fatal(v.Text)
	}
	v = reliabilityCall(t, d, b, "exec", q)
	if !strings.Contains(v.Text, id) || !strings.Contains(v.Text, `"linked":true`) || !strings.Contains(v.Text, `"exit_code":0`) || strings.Contains(v.Text, "release-handoff.txt") {
		t.Fatal(v.Text)
	}
	if _, ok := v.Structured["continuity"].(engine.CollabContinuitySnapshot); !ok {
		t.Fatalf("structured missing: %+v", v.Structured)
	}
	if seq(pred) != beforePred || seq(succ) != beforeSucc || reliabilityState(t, s, m.ID).State != "queued" {
		t.Fatal("read-only continuity mutated worker/mail")
	}
	v = reliabilityCall(t, d, c, "exec", q)
	if !strings.Contains(v.Text, `"linked":false`) || strings.Contains(v.Text, id) {
		t.Fatal(v.Text)
	}
	_, e = d(c, "exec", json.RawMessage(`{"capability":"collab","operation":"continuity","arguments":{"predecessor":"`+pred+`"}}`))
	if !errors.Is(e, engine.ErrDenied) || engine.ErrorEffect(e) != engine.EffectNone {
		t.Fatal("spoofed predecessor", e)
	}
	_, e = d(b, "exec", json.RawMessage(`{"capability":"collab","operation":"continuity","ack_ids":["`+m.ID+`"]}`))
	if e == nil || reliabilityState(t, s, m.ID).State != "queued" {
		t.Fatal("mixed read/ack accepted", e)
	}
	if r := call("DELETE", base+"/"+succ, admin, ""); r.Code != 200 {
		t.Fatal(r.Code, r.Body.String())
	}
	v = reliabilityCall(t, d, b, "exec", q)
	if !strings.Contains(v.Text, `"linked":false`) || strings.Contains(v.Text, id) {
		t.Fatal(v.Text)
	}
	if data, e := os.ReadFile(filepath.Join(ws, "release-handoff.txt")); e != nil || string(data) != "released\n" {
		t.Fatal(string(data), e)
	}
}
