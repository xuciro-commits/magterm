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
	"time"

	"magterm/internal/engine"
	"magterm/internal/mcp"
)

func TestLibraryMCPJobs(t *testing.T) {
	srv := mcp.NewServer(nil, nil)
	started := make(chan struct{}, 8)
	cancelled := make(chan struct{}, 8)
	type input struct {
		Slow   bool `json:"slow"`
		Handle int  `json:"handle,omitempty"`
	}
	mcp.AddTool(srv, &mcp.Tool{Name: "work"}, func(ctx context.Context, _ *mcp.CallToolRequest, in input) (*mcp.CallToolResult, any, error) {
		started <- struct{}{}
		if in.Slow {
			<-ctx.Done()
			cancelled <- struct{}{}
			return nil, nil, ctx.Err()
		}
		time.Sleep(100 * time.Millisecond)
		return &mcp.CallToolResult{Content: []mcp.Content{&mcp.ImageContent{Data: []byte{1, 2, 3}, MIMEType: "image/png"}}, StructuredContent: map[string]any{"ok": true}}, nil, nil
	})
	h := httptest.NewServer(mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return srv }, nil))
	defer h.Close()
	s, e := engine.Open(t.TempDir())
	if e != nil {
		t.Fatal(e)
	}
	defer s.Close()
	_, e = s.AddWorkspace(engine.Admin, engine.Workspace{Name: "test", Root: t.TempDir()})
	if e != nil {
		t.Fatal(e)
	}
	for _, name := range []string{"one", "two"} {
		if _, e = s.NewClient(engine.Admin, name, "test"); e != nil {
			t.Fatal(e)
		}
	}
	p := engine.Principal{Name: "one", Workspace: "test"}
	p2 := engine.Principal{Name: "two", Workspace: "test"}
	cfg, e := s.AddMCPServer(engine.Admin, engine.MCPServer{Name: "fixture", Transport: "http", Endpoint: h.URL})
	if e != nil {
		t.Fatal(e)
	}
	if e = s.SetCapabilityBinding(engine.Admin, cfg.ID, "local", true); e != nil {
		t.Fatal(e)
	}
	for _, name := range []string{"one", "two"} {
		if e = s.SetCapabilityGrant(engine.Admin, name, cfg.ID, "local", true); e != nil {
			t.Fatal(e)
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	d := Local(s, p)
	call := func(d Dispatch, method string, v any) (ToolReply, error) {
		b, _ := json.Marshal(v)
		return d(ctx, method, b)
	}
	zero := 0
	req := ExecArgs{Capability: cfg.ID, Operation: "work", Background: true, RequestID: "once", Arguments: map[string]any{"handle": 7}}
	r, e := call(d, "exec", req)
	if e != nil || r.Structured["state"] != "running" {
		t.Fatal(r, e)
	}
	id := r.Structured["job"].(string)
	var bound string
	if e = s.DB.QueryRow("SELECT worker_id FROM collab_task_bindings WHERE task_id=?", id).Scan(&bound); e != nil || bound == "" {
		t.Fatal("RPC task missing worker", bound, e)
	}
	r, e = call(d, "exec", req)
	if e != nil || r.Structured["job"] != id {
		t.Fatal(r, e)
	}
	req.Arguments = map[string]any{"slow": true}
	if _, e = call(d, "exec", req); e == nil {
		t.Fatal("idempotency accepted different call")
	}
	if _, e = call(Local(s, p2), "io", IOArgs{ID: id}); !errors.Is(e, engine.ErrDenied) {
		t.Fatal("cross actor result", e)
	}
	r, e = call(d, "jobs", JobsArgs{})
	if e != nil || !strings.Contains(r.Text, id) {
		t.Fatal(r, e)
	}
	r, e = call(d, "io", IOArgs{ID: id})
	if e != nil || r.Native == nil || r.Structured["state"] != "succeeded" {
		t.Fatal(r, e)
	}
	if img, ok := r.Native.Content[0].(*mcp.ImageContent); !ok || len(img.Data) != 3 {
		t.Fatal("lost typed result")
	}
	admin, _ := s.AdminToken()
	tok1, e := s.NewClient(engine.Admin, "web-other", "test")
	if e != nil {
		t.Fatal(e)
	}
	web := Server{Store: s, AdminToken: admin}.Handler()
	check := func(token, method, path string, want int) []byte {
		t.Helper()
		req := httptest.NewRequest(method, "http://127.0.0.1"+path, nil)
		req.Header.Set("Authorization", "Bearer "+token)
		w := httptest.NewRecorder()
		web.ServeHTTP(w, req)
		if w.Code != want {
			t.Fatal(w.Code, w.Body.String())
		}
		return w.Body.Bytes()
	}
	if raw := check(admin, "GET", "/api/v1/jobs", 200); !strings.Contains(string(raw), id) {
		t.Fatal("missing RPC job")
	}
	if raw := check(admin, "GET", "/api/v1/jobs/"+id+"/result", 200); !strings.Contains(string(raw), `"structuredContent":{"ok":true}`) {
		t.Fatal("typed result missing", string(raw))
	}
	check(tok1, "GET", "/api/v1/jobs/"+id+"/result", 403)
	check(tok1, "POST", "/api/v1/jobs/"+id+"/stop", 403)
	check(admin, "GET", "/api/v1/jobs/"+id+"/result?node=wrong", 403)
	if len(started) != 1 {
		t.Fatal("invoked duplicate", len(started))
	}
	<-started
	req.RequestID = "cancel"
	r, e = call(d, "exec", req)
	if e != nil {
		t.Fatal(e)
	}
	id = r.Structured["job"].(string)
	for i := 0; i < 2; i++ {
		board, err := s.CollabBoard(engine.Admin, true, 0)
		if err != nil {
			t.Fatal(err)
		}
		found := false
		for _, w := range board.Workers {
			if w.ID == bound && w.ActiveJob == id && w.State == "running" {
				found = true
			}
		}
		if !found {
			t.Fatal("running RPC disappeared from board", id)
		}
	}
	select {
	case <-started:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	r, e = call(d, "io", IOArgs{ID: id, Signal: "SIGINT"})
	if e != nil || r.Structured["state"] != "cancelled" {
		t.Fatal(r, e)
	}
	select {
	case <-cancelled:
	case <-ctx.Done():
		t.Fatal("HTTP request not cancelled")
	}
	req.RequestID = "receipt-wait-cancel"
	req.Background = false
	waitCtx, stopWait := context.WithCancel(ctx)
	waitDone := make(chan struct{})
	var interrupted ToolReply
	var interruptedErr error
	go func() {
		defer close(waitDone)
		raw, _ := json.Marshal(req)
		interrupted, interruptedErr = d(waitCtx, "exec", raw)
	}()
	select {
	case <-started:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	stopWait()
	<-waitDone
	if interruptedErr != nil || interrupted.Effect != engine.EffectUnknown || interrupted.Structured["job"] == nil {
		t.Fatalf("missing accepted RPC receipt: %+v %v", interrupted, interruptedErr)
	}
	waitID := interrupted.Structured["job"].(string)
	if j, e := s.MCPJob(p, waitID); e != nil || !j.Active() {
		t.Fatalf("accepted RPC lost: %+v %v", j, e)
	}
	if _, e = call(d, "io", IOArgs{ID: waitID, Signal: "SIGINT"}); e != nil {
		t.Fatal(e)
	}
	select {
	case <-cancelled:
	case <-ctx.Done():
		t.Fatal("RPC cancellation not propagated")
	}
	req.Background = true
	req.RequestID = "deadline"
	req.TimeoutS = new(int)
	*req.TimeoutS = 1
	r, e = call(d, "exec", req)
	if e != nil {
		t.Fatal(e)
	}
	r, e = call(d, "io", IOArgs{ID: r.Structured["job"].(string)})
	if e != nil || r.Structured["state"] != "timed_out" {
		t.Fatal(r, e)
	}
	req.RequestID = "revoke"
	req.TimeoutS = nil
	r, e = call(d, "exec", req)
	if e != nil {
		t.Fatal(e)
	}
	id = r.Structured["job"].(string)
	if e = s.SetCapabilityGrant(engine.Admin, p.Name, cfg.ID, "local", false); e != nil {
		t.Fatal(e)
	}
	j, e := s.WaitMCPJob(ctx, engine.Admin, id, 3000)
	if e != nil || j.State != "cancelled" {
		t.Fatal(j, e)
	}
	if _, e = call(d, "io", IOArgs{ID: id, YieldMs: &zero}); !errors.Is(e, engine.ErrDenied) {
		t.Fatal("revoked access allowed", e)
	}
}

func TestLibraryMCPConfigRevision(t *testing.T) {
	s, e := engine.Open(t.TempDir())
	if e != nil {
		t.Fatal(e)
	}
	defer s.Close()
	bin, e := os.Executable()
	if e != nil {
		t.Fatal(e)
	}
	cwd := t.TempDir()
	cwd, _ = filepath.EvalSymlinks(cwd)
	v, e := s.AddMCPServer(engine.Admin, engine.MCPServer{Name: "fixture", Command: bin, Args: []string{"-test.run=^TestMCPConfigHelper$", "--", "mcp-config-fixture"}, Cwd: cwd, Env: map[string]string{"MAGTERM_FIXTURE": "private"}})
	if e != nil || v.Env != nil || len(v.EnvKeys) != 1 {
		t.Fatal(v, e)
	}
	if e = s.SetCapabilityBinding(engine.Admin, v.ID, "local", true); e != nil {
		t.Fatal(e)
	}
	edit := engine.MCPServerEdit{Revision: v.Revision, Name: v.Name, Command: bin, Args: v.Args, Cwd: cwd, Env: map[string]string{"MAGTERM_FIXTURE": "changed"}}
	if _, e = s.EditMCPServer(engine.Admin, v.ID, edit); e == nil {
		t.Fatal("edit enabled server")
	}
	r, e := invokeLibraryMCP(context.Background(), s, engine.Admin, "local", ExecArgs{Capability: v.ID, Operation: "config"})
	if e != nil || r.Text != cwd+"|private" {
		t.Fatal(r, e)
	}
	if e = s.SetCapabilityBinding(engine.Admin, v.ID, "local", false); e != nil {
		t.Fatal(e)
	}
	edited, e := s.EditMCPServer(engine.Admin, v.ID, edit)
	if e != nil || edited.Revision != 2 || edited.Env != nil {
		t.Fatal(edited, e)
	}
	if _, e = s.EditMCPServer(engine.Admin, v.ID, edit); e == nil {
		t.Fatal("accepted stale revision")
	}
	if e = s.SetCapabilityBinding(engine.Admin, v.ID, "local", true); e != nil {
		t.Fatal(e)
	}
	r, e = invokeLibraryMCP(context.Background(), s, engine.Admin, "local", ExecArgs{Capability: v.ID, Operation: "config"})
	if e != nil || r.Text != cwd+"|changed" {
		t.Fatal(r, e)
	}
	list, e := s.MCPServers(engine.Admin)
	if e != nil {
		t.Fatal(e)
	}
	b, _ := json.Marshal(list)
	if strings.Contains(string(b), `"env":`) || strings.Contains(string(b), `"MAGTERM_FIXTURE":"changed"`) || strings.Contains(string(b), `"MAGTERM_FIXTURE":"private"`) {
		t.Fatal("environment values leaked")
	}
}
func TestMCPConfigHelper(t *testing.T) {
	if len(os.Args) < 2 || os.Args[len(os.Args)-1] != "mcp-config-fixture" {
		return
	}
	srv := mcp.NewServer(nil, nil)
	mcp.AddTool(srv, &mcp.Tool{Name: "config"}, func(context.Context, *mcp.CallToolRequest, struct{}) (*mcp.CallToolResult, any, error) {
		cwd, _ := os.Getwd()
		cwd, _ = filepath.EvalSymlinks(cwd)
		return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: cwd + "|" + os.Getenv("MAGTERM_FIXTURE")}}}, nil, nil
	})
	if e := srv.Run(context.Background(), &mcp.StdioTransport{}); e != nil {
		os.Exit(1)
	}
	os.Exit(0)
}

func TestMCPCallBeyondLegacyDeadline(t *testing.T) {
	if os.Getenv("MAGTERM_TEST_LONG_MCP") != "1" {
		t.Skip("explicit long RPC regression")
	}
	srv := mcp.NewServer(nil, nil)
	mcp.AddTool(srv, &mcp.Tool{Name: "long"}, func(ctx context.Context, _ *mcp.CallToolRequest, _ struct{}) (*mcp.CallToolResult, any, error) {
		select {
		case <-ctx.Done():
			return nil, nil, ctx.Err()
		case <-time.After(19 * time.Second):
		}
		return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: "long RPC completed"}}}, nil, nil
	})
	h := httptest.NewServer(mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return srv }, nil))
	defer h.Close()
	s, e := engine.Open(t.TempDir())
	if e != nil {
		t.Fatal(e)
	}
	defer s.Close()
	v, e := s.AddMCPServer(engine.Admin, engine.MCPServer{Name: "long", Transport: "http", Endpoint: h.URL})
	if e != nil {
		t.Fatal(e)
	}
	if e = s.SetCapabilityBinding(engine.Admin, v.ID, "local", true); e != nil {
		t.Fatal(e)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	wait := 100
	r, e := invokeLibraryMCP(ctx, s, engine.Admin, "local", ExecArgs{Capability: v.ID, Operation: "long", YieldMs: &wait})
	if e != nil || r.Structured["state"] != "running" {
		t.Fatal(r, e)
	}
	j, e := s.WaitMCPJob(ctx, engine.Admin, r.Structured["job"].(string), 25000)
	if e != nil || j.State != "succeeded" {
		t.Fatal(j, e)
	}
	r, e = mcpJobReply(s, engine.Admin, j, 0)
	if e != nil || r.Text != "long RPC completed" {
		t.Fatal(r, e)
	}
}
