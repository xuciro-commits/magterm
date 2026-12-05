package gateway

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"magterm/internal/engine"
	_ "magterm/plugins/all"
)

func TestRoutingPluginRealCalls(t *testing.T) {
	s, err := engine.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if _, err = s.AddWorkspace(engine.Admin, engine.Workspace{Name: "demo", Root: t.TempDir()}); err != nil {
		t.Fatal(err)
	}
	token, err := s.AdminToken()
	if err != nil {
		t.Fatal(err)
	}
	clientToken, err := s.NewClientWithGrants(engine.Admin, "agent-a", "demo", engine.DefaultClientGrants())
	if err != nil {
		t.Fatal(err)
	}
	p, err := s.Auth(clientToken, token)
	if err != nil {
		t.Fatal(err)
	}
	d := Local(s, p)
	if _, err = d(context.Background(), "exec", json.RawMessage(`{"workspace":"demo","command":"printf qr-sensitive-value","wait_ms":2000}`)); err != nil {
		t.Fatal(err)
	}
	if _, err = d(context.Background(), "exec", json.RawMessage(`{"node":"unapproved","command":"printf never"}`)); err == nil {
		t.Fatal("denied node unexpectedly allowed")
	}
	h := Server{Store: s, AdminToken: token}.Handler()
	get := func(path, auth string) (int, string) {
		r := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:18780"+path, nil)
		if auth != "" {
			r.Header.Set("Authorization", "Bearer "+auth)
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w.Code, w.Body.String()
	}
	if code, _ := get("/api/v1/plugins/routing/trace", clientToken); code != 403 {
		t.Fatalf("client trace status %d", code)
	}
	if code, _ := get("/api/v1/plugins/routing/trace", ""); code != 401 {
		t.Fatalf("unauth status %d", code)
	}
	if code, b := get("/api/v1/plugins", token); code != 200 || !strings.Contains(b, `"id":"routing"`) {
		t.Fatalf("manifest %d %s", code, b)
	}
	if code, b := get("/plugins/routing/client.js", ""); code != 200 || !strings.Contains(b, "magterm.plugin") {
		t.Fatalf("assets %d", code)
	}
	code, body := get("/api/v1/plugins/routing/trace", token)
	if code != 200 {
		t.Fatal(code, body)
	}
	if strings.Contains(body, "qr-sensitive-value") || strings.Contains(body, "printf") {
		t.Fatal("trace leaked command")
	}
	var rows []engine.RouteCall
	if err = json.Unmarshal([]byte(body), &rows); err != nil {
		t.Fatal(err)
	}
	if len(rows) != 2 || rows[0].Actor != "agent-a" || !rows[0].Routed || rows[0].Phase != "returned" || rows[1].Routed || rows[1].Phase != "failed" {
		t.Fatalf("bad traces: %+v", rows)
	}
	if rows[0].ArgumentBytes == 0 || rows[0].ResponseTextBytes == 0 {
		t.Fatal("missing gateway-visible size accounting")
	}
	if code, b := get("/api/v1/plugins/routing/activity", token); code != 200 || !strings.Contains(b, `"pid":`) {
		t.Fatalf("activity PID projection missing: %d %s", code, b)
	}

}

func TestExecutionTimelineUsesRealHandleAndLifecycle(t *testing.T) {
	s, err := engine.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if _, err = s.AddWorkspace(engine.Admin, engine.Workspace{Name: "demo", Root: t.TempDir()}); err != nil {
		t.Fatal(err)
	}
	admin, err := s.AdminToken()
	if err != nil {
		t.Fatal(err)
	}
	client, err := s.NewClientWithGrants(engine.Admin, "trace-agent", "demo", engine.DefaultClientGrants())
	if err != nil {
		t.Fatal(err)
	}
	p, err := s.Auth(client, admin)
	if err != nil {
		t.Fatal(err)
	}
	d := Local(s, p)
	ctx := context.Background()
	rep, err := d(ctx, "exec", json.RawMessage(`{"workspace":"demo","command":"printf trace-out; sleep 0.4; printf trace-err >&2","yield_ms":10,"env":{"TRACE_SECRET":"do-not-record-credential"},"stdin":"do-not-record-input"}`))
	if err != nil {
		t.Fatal(err)
	}
	id := traceReplyHandle("exec", nil, rep)
	if id == "" {
		t.Fatalf("missing handle: %s", rep.Text)
	}
	rows := s.Routes.Snapshot()
	if len(rows) != 1 || rows[0].Handle != id || rows[0].Node != "local" || rows[0].ReturnState != "running" || rows[0].WaitedMs == nil {
		t.Fatalf("exec return: %+v", rows)
	}
	if _, err = d(ctx, "exec", json.RawMessage(`{"workspace":"demo","command":"printf separate","yield_ms":2000}`)); err != nil {
		t.Fatal(err)
	}
	if _, err = d(ctx, "io", json.RawMessage(fmt.Sprintf(`{"id":%q,"cursor":0,"yield_ms":2000}`, id))); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(3 * time.Second)
	for {
		j, e := s.Job(p, id)
		if e != nil {
			t.Fatal(e)
		}
		if !j.Active() {
			if j.State != "succeeded" {
				t.Fatalf("job %+v", j)
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("job did not finish")
		}
		time.Sleep(20 * time.Millisecond)
	}
	rows = s.Routes.Snapshot()
	if len(rows) != 3 || rows[2].Handle != id || rows[1].Handle == id {
		t.Fatalf("bad handle join: %+v", rows)
	}
	h := Server{Store: s, AdminToken: admin}.Handler()
	get := func(path, auth string) (int, string) {
		r := httptest.NewRequest("GET", "http://127.0.0.1:18780"+path, nil)
		r.Header.Set("Authorization", "Bearer "+auth)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w.Code, w.Body.String()
	}
	base := "/api/v1/plugins/routing"
	detail := fmt.Sprintf("%s/calls/%d?started=%d", base, rows[0].ID, rows[0].Started)
	output := fmt.Sprintf("%s/output/%s?actor=trace-agent&node=local&cursor=0", base, id)
	for _, path := range []string{base + "/activity", detail, output} {
		if code, _ := get(path, client); code != 403 {
			t.Fatalf("non-admin can read %s: %d", path, code)
		}
	}
	code, body := get(detail, admin)
	if code != 200 || !strings.Contains(body, "trace-out") || !strings.Contains(body, "未记录") || strings.Contains(body, "do-not-record-") {
		t.Fatalf("detail %d %s", code, body)
	}
	code, body = get(output, admin)
	if code != 200 || !strings.Contains(body, `"stdout":"trace-out"`) || !strings.Contains(body, `"stderr":"trace-err"`) {
		t.Fatalf("stream %d %s", code, body)
	}
	code, body = get(base+"/activity", admin)
	if code != 200 || !strings.Contains(body, id) || !strings.Contains(body, `"state":"succeeded"`) || strings.Contains(body, "do-not-record-") {
		t.Fatalf("activity %d %s", code, body)
	}
	if code, _ := get(base+"/output/"+id+"?actor=wrong&node=local", admin); code != 404 {
		t.Fatalf("wrong identity status %d", code)
	}
	if code, _ := get(fmt.Sprintf("%s/calls/%d?started=0", base, rows[0].ID), admin); code != 404 {
		t.Fatalf("stale detail status %d", code)
	}
}

func TestRoutingJobCallsLightweightProjection(t *testing.T) {
	s, err := engine.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if _, err = s.AddWorkspace(engine.Admin, engine.Workspace{Name: "demo", Root: t.TempDir()}); err != nil {
		t.Fatal(err)
	}
	admin, err := s.AdminToken()
	if err != nil {
		t.Fatal(err)
	}
	client, err := s.NewClientWithGrants(engine.Admin, "proj-agent", "demo", engine.DefaultClientGrants())
	if err != nil {
		t.Fatal(err)
	}
	p, err := s.Auth(client, admin)
	if err != nil {
		t.Fatal(err)
	}
	d := Local(s, p)
	var targetID string
	for i := 0; i < 20; i++ {
		rep, err := d(context.Background(), "exec", json.RawMessage(fmt.Sprintf(`{"workspace":"demo","command":"printf item-%02d-payload-padding-for-size-check","wait_ms":2000}`, i)))
		if err != nil {
			t.Fatal(err)
		}
		if i == 7 {
			targetID = traceReplyHandle("exec", nil, rep)
		}
	}
	if targetID == "" {
		t.Fatal("missing target job handle")
	}
	h := Server{Store: s, AdminToken: admin}.Handler()
	get := func(path, auth string) (int, string) {
		r := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:18780"+path, nil)
		r.Header.Set("Authorization", "Bearer "+auth)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w.Code, w.Body.String()
	}
	path := "/api/v1/plugins/routing/job-calls/" + targetID + "?node=local&actor=proj-agent"
	if code, _ := get(path, client); code != 403 {
		t.Fatalf("non-admin status %d", code)
	}
	codeFull, bodyFull := get("/api/v1/plugins/routing/activity", admin)
	if codeFull != 200 {
		t.Fatalf("activity status %d", codeFull)
	}
	codeOne, bodyOne := get(path, admin)
	if codeOne != 200 {
		t.Fatalf("job-calls status %d: %s", codeOne, bodyOne)
	}
	var res struct {
		Calls []struct {
			Handle  string `json:"handle"`
			Command string `json:"command"`
		} `json:"calls"`
	}
	if err := json.Unmarshal([]byte(bodyOne), &res); err != nil {
		t.Fatal(err)
	}
	if len(res.Calls) != 1 || res.Calls[0].Handle != targetID || !strings.Contains(res.Calls[0].Command, "item-07") {
		t.Fatalf("unexpected job-calls payload: %+v", res.Calls)
	}
	if !strings.Contains(bodyFull, `"metrics":`) || !strings.Contains(bodyOne, `"task_metrics":`) || !strings.Contains(bodyOne, `"coverage":`) {
		t.Fatalf("missing metrics/coverage projection: full=%v one=%v", strings.Contains(bodyFull, `"metrics":`), strings.Contains(bodyOne, `"task_metrics":`))
	}
	if len(bodyOne)*10 > len(bodyFull) {
		t.Fatalf("expected >=90%% byte reduction: single=%d full=%d", len(bodyOne), len(bodyFull))
	}
	t.Logf("single-job calls bytes=%d vs full activity bytes=%d (reduction=%.1f%%)", len(bodyOne), len(bodyFull), 100.0*(1.0-float64(len(bodyOne))/float64(len(bodyFull))))
}
