package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"magterm/internal/engine"
	"magterm/internal/mcp"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
)

func TestRemoteEffectBoundary(t *testing.T) {
	r := NewRemote("http://unused.invalid", "")
	r.HTTP.Transport = &http.Transport{DialContext: func(context.Context, string, string) (net.Conn, error) { return nil, errors.New("offline") }}
	_, e := r.Dispatch(context.Background(), "exec", []byte("{}"))
	if engine.ErrorEffect(e) != engine.EffectNone {
		t.Fatalf("preconnect effect=%s err=%v", engine.ErrorEffect(e), e)
	}
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		c, _, e := w.(http.Hijacker).Hijack()
		if e == nil {
			c.Close()
		}
	}))
	defer srv.Close()
	r = NewRemote(srv.URL, "")
	_, e = r.Dispatch(context.Background(), "exec", []byte("{}"))
	if engine.ErrorEffect(e) != engine.EffectUnknown || calls.Load() != 1 {
		t.Fatalf("after dispatch effect=%s calls=%d err=%v", engine.ErrorEffect(e), calls.Load(), e)
	}
	srv2 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fail(w, engine.WithEffect(errors.New("not started"), engine.EffectNone))
	}))
	defer srv2.Close()
	r = NewRemote(srv2.URL, "")
	_, e = r.Dispatch(context.Background(), "exec", []byte("{}"))
	if engine.ErrorEffect(e) != engine.EffectNone {
		t.Fatalf("downstream effect lost: %v", e)
	}
	res := (ToolReply{Text: "failed", Effect: engine.EffectUnknown, IsError: true}).MCPResult()
	if !res.IsError || !strings.Contains(res.Content[0].(*mcp.TextContent).Text, "effect=unknown") {
		t.Fatal("missing MCP effect")
	}
}

func TestSuccessfulEffectProjectionIsQuiet(t *testing.T) {
	for _, text := range []string{"exit=0 job=fixture", "state=running job=fixture", "state=failed exit=1 id=fixture"} {
		r := (ToolReply{Text: text, Effect: engine.EffectUnknown}).MCPResult()
		if r.IsError || r.Content[0].(*mcp.TextContent).Text != text {
			t.Fatal("known result acquired an unnecessary retry warning", r)
		}
		st, ok := r.StructuredContent.(map[string]any)
		if !ok || st["effect"] != "unknown" {
			t.Fatal("effect evidence was lost", r)
		}
	}
	r := (ToolReply{Text: "dispatch failed", Effect: engine.EffectUnknown, IsError: true}).MCPResult()
	if !r.IsError || !strings.Contains(r.Content[0].(*mcp.TextContent).Text, "do not replay blindly") {
		t.Fatal("uncertain failure lost its retry warning", r)
	}
}

func TestProcessExitKnownSeparatesEffect(t *testing.T) {
	s, e := engine.Open(t.TempDir())
	if e != nil {
		t.Fatal(e)
	}
	defer s.Close()
	root := t.TempDir()
	if _, e = s.AddWorkspace(engine.Admin, engine.Workspace{Name: "work", Root: root}); e != nil {
		t.Fatal(e)
	}
	d := Local(s, engine.Admin)
	for _, cmd := range []string{"grep -q AX_MISSING /dev/null", "printf changed > ax-effect-fixture; exit 1"} {
		raw, _ := json.Marshal(map[string]any{"workspace": "work", "command": cmd})
		rep, e := d(context.Background(), "exec", raw)
		if e != nil || !rep.IsError || rep.ProcessExit == nil || *rep.ProcessExit != 1 || rep.Effect != engine.EffectUnknown {
			t.Fatalf("known exit misclassified: %v %+v", e, rep)
		}
		r := rep.MCPResult()
		if r.IsError {
			t.Fatal("known process exit became MCP error")
		}
		text := r.Content[0].(*mcp.TextContent).Text
		if !strings.Contains(text, "process exit is known") || strings.Contains(text, "inspect jobs/io") {
			t.Fatal(text)
		}
		if st := r.StructuredContent.(map[string]any); st["effect"] != "unknown" || st["process_exit"] != 1 {
			t.Fatal(st)
		}
	}
	if b, e := os.ReadFile(filepath.Join(root, "ax-effect-fixture")); e != nil || string(b) != "changed" {
		t.Fatal("must not infer no effects from exit 1", e, string(b))
	}
	for _, kind := range []string{"python_cmd", "node_cmd"} {
		t.Run(kind, func(t *testing.T) {
			s, node, cleanup := startMutualPolyAgent(t, kind)
			defer cleanup()
			raw, _ := json.Marshal(map[string]any{"node": node, "workspace": "remote", "command": "exit 1"})
			rep, e := Local(s, engine.Admin)(context.Background(), "exec", raw)
			if e != nil || !rep.IsError || rep.ProcessExit == nil || *rep.ProcessExit != 1 || rep.Effect != engine.EffectUnknown {
				t.Fatal(rep, e)
			}
			if res := rep.MCPResult(); res.IsError || res.StructuredContent.(map[string]any)["process_exit"] != 1 {
				t.Fatal(res)
			}
		})
	}
}

func TestMCPKnownProcessExitWire(t *testing.T) {
	s, _ := openCollabTestEnv(t)
	ctx := context.Background()
	server := NewMCP(Local(s, engine.Admin))
	a, b := mcp.NewInMemoryTransports()
	ss, e := server.Connect(ctx, a, nil)
	if e != nil {
		t.Fatal(e)
	}
	defer ss.Close()
	client := mcp.NewClient(&mcp.Implementation{Name: "exit-fixture", Version: "1"}, nil)
	cs, e := client.Connect(ctx, b, nil)
	if e != nil {
		t.Fatal(e)
	}
	defer cs.Close()
	call := func(name string, args map[string]any) *mcp.CallToolResult {
		t.Helper()
		r, e := cs.CallTool(ctx, &mcp.CallToolParams{Name: name, Arguments: args})
		if e != nil {
			t.Fatal(e)
		}
		return r
	}
	r := call("exec", map[string]any{"workspace": "main", "command": "printf diagnostic; exit 7"})
	if r.IsError || !strings.Contains(r.Content[0].(*mcp.TextContent).Text, "diagnostic") {
		t.Fatalf("known exit wire: %s", r.Content[0].(*mcp.TextContent).Text)
	}
	st, ok := r.StructuredContent.(map[string]any)
	if !ok || fmt.Sprint(st["process_exit"]) != "7" || st["effect"] != "unknown" || !strings.Contains(fmt.Sprint(st["text"]), "diagnostic") {
		t.Fatal(st)
	}
	if r = call("exec", map[string]any{"workspace": "main", "command": "printf OK"}); r.IsError || fmt.Sprint(r.StructuredContent.(map[string]any)["process_exit"]) != "0" || !strings.Contains(fmt.Sprint(r.StructuredContent.(map[string]any)["text"]), "OK") {
		t.Fatal(r)
	}
	if r = call("session", map[string]any{"action": "invalid"}); !r.IsError {
		t.Fatal("actual tool failure suppressed")
	}
}
func TestMCPUnknownOutcomeRemainsError(t *testing.T) {
	code := 124
	for _, r := range []ToolReply{
		{Text: "exit=1", IsError: true, Effect: engine.EffectUnknown}, // no authoritative exit
		{Text: "state=timed_out exit=124", IsError: true, Effect: engine.EffectUnknown, ProcessExit: &code},
		{Text: "state=interrupted exit=124", IsError: true, Effect: engine.EffectUnknown, ProcessExit: &code},
	} {
		if !r.MCPResult().IsError {
			t.Fatal("uncertain or abnormal outcome suppressed", r)
		}
	}
}
