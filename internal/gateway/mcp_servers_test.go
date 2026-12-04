package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"magterm/internal/engine"
	"magterm/internal/mcp"
)

// Real child process, standard stdio protocol; no mock transport.
func TestLibraryMCPHelper(t *testing.T) {
	if len(os.Args) < 2 || os.Args[len(os.Args)-1] != "magterm-mcp-fixture" {
		return
	}
	s := mcp.NewServer(&mcp.Implementation{Name: "fixture", Version: "1"}, nil)
	n := 0
	type input struct {
		Value string `json:"value" jsonschema:"test value"`
	}
	mcp.AddTool(s, &mcp.Tool{Name: "echo", Description: "Typed echo with session counter"}, func(_ context.Context, _ *mcp.CallToolRequest, in input) (*mcp.CallToolResult, any, error) {
		n++
		return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: in.Value}, &mcp.ImageContent{Data: []byte{1, 2, 3}, MIMEType: "image/png"}}, StructuredContent: map[string]any{"count": n}}, nil, nil
	})
	if e := s.Run(context.Background(), &mcp.StdioTransport{}); e != nil {
		os.Exit(1)
	}
	os.Exit(0)
}
func TestLibraryMCP(t *testing.T) {
	s, e := engine.Open(t.TempDir())
	if e != nil {
		t.Fatal(e)
	}
	defer s.Close()
	_, e = s.AddWorkspace(engine.Admin, engine.Workspace{Name: "test", Root: t.TempDir()})
	if e != nil {
		t.Fatal(e)
	}
	tok, e := s.NewClient(engine.Admin, "first", "test")
	if e != nil {
		t.Fatal(e)
	}
	tok2, e := s.NewClient(engine.Admin, "second", "test")
	if e != nil {
		t.Fatal(e)
	}
	p := engine.Principal{Name: "first", Workspace: "test"}
	bin, e := os.Executable()
	if e != nil {
		t.Fatal(e)
	}
	catalog := mcp.ToolCatalogHash(NewMCP(Local(s, p)).Tools())
	v, e := s.AddMCPServer(engine.Admin, engine.MCPServer{Name: "fixture", Command: bin, Args: []string{"-test.run=^TestLibraryMCPHelper$", "--", "magterm-mcp-fixture"}})
	if e != nil {
		t.Fatal(e)
	}
	if v.Enabled {
		t.Fatal("registration enabled by default")
	}
	if _, e = s.AddMCPServer(p, v); !errors.Is(e, engine.ErrDenied) {
		t.Fatal("nonadmin registration", e)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	call := func(d Dispatch, name string, args any) (ToolReply, error) {
		b, _ := json.Marshal(args)
		return d(ctx, name, b)
	}
	req := NodesArgs{Action: "mcp/tools", Capability: v.ID}
	if _, e = call(Local(s, p), "nodes", req); e == nil {
		t.Fatal("disabled server reachable")
	}
	if e = s.SetCapabilityBinding(engine.Admin, v.ID, "local", true); e != nil {
		t.Fatal(e)
	}
	if e = s.SetCapabilityGrant(engine.Admin, "first", v.ID, "local", true); e != nil {
		t.Fatal(e)
	}
	admin, _ := s.AdminToken()
	h := httptest.NewServer(Server{Store: s, AdminToken: admin}.Handler())
	defer h.Close()
	d := NewRemote(h.URL, tok).Dispatch
	d2 := NewRemote(h.URL, tok2).Dispatch
	list, e := call(d, "nodes", NodesArgs{Action: "mcp/list"})
	if e != nil {
		t.Fatal(e)
	}
	b, _ := json.Marshal(list.Structured)
	if !json.Valid(b) || !strings.Contains(string(b), v.ID) || strings.Contains(string(b), bin) {
		t.Fatal("list exposes config or misses ID", string(b))
	}
	if _, e = call(d2, "nodes", req); e == nil {
		t.Fatal("unassigned actor reached server")
	}
	// A summary must expose only the granted service, not launch its process.
	summary, e := call(d, "nodes", NodesArgs{})
	if e != nil || !strings.Contains(summary.Text, "mcp=1") || strings.Contains(summary.Text, v.ID) || strings.Contains(summary.Text, "inputSchema") || strings.Contains(summary.Text, bin) {
		t.Fatal(summary, e)
	}
	hidden, e := call(d2, "nodes", NodesArgs{})
	if e != nil || strings.Contains(hidden.Text, v.ID) {
		t.Fatal("unassigned MCP in summary", hidden, e)
	}
	if len(s.CapabilityRuntime.Snapshot()) != 0 {
		t.Fatal("summary started MCP process")
	}
	r, e := call(d, "nodes", req)
	if e != nil || !strings.Contains(r.Text, "echo") || strings.Contains(r.Text, "inputSchema") {
		t.Fatal(r, e)
	}
	r, e = call(d, "nodes", NodesArgs{Action: "mcp/describe", Capability: v.ID, Operation: "echo"})
	if e != nil || !strings.Contains(r.Text, "inputSchema") || !strings.Contains(r.Text, "value") {
		t.Fatal(r, e)
	}
	invoke := func(d Dispatch, count string) {
		t.Helper()
		r, e := call(d, "exec", ExecArgs{Capability: v.ID, Operation: "echo", Arguments: map[string]any{"value": "hello"}})
		if e != nil || r.Native == nil || r.IsError {
			t.Fatal(r, e)
		}
		img, ok := r.Native.Content[1].(*mcp.ImageContent)
		if !ok || len(img.Data) != 3 {
			t.Fatal("lost image")
		}
		b, _ := json.Marshal(r.Native.StructuredContent)
		if string(b) != "{\"count\":"+count+"}" {
			t.Fatal(string(b))
		}
	}
	if got := mcp.ToolCatalogHash(NewMCP(Local(s, p)).Tools()); got != catalog {
		t.Fatal("shared MCP assignment changed public catalog", got, catalog)
	}
	invoke(d, "1")
	invoke(d, "2")
	if e = s.SetCapabilityGrant(engine.Admin, "second", v.ID, "local", true); e != nil {
		t.Fatal(e)
	}
	invoke(d2, "1")
	if e = s.SetCapabilityGrant(engine.Admin, "first", v.ID, "local", false); e != nil {
		t.Fatal(e)
	}
	if _, e = call(d, "exec", ExecArgs{Capability: v.ID, Operation: "echo"}); e == nil {
		t.Fatal("revoked grant allowed")
	}
	if e = s.SetCapabilityBinding(engine.Admin, v.ID, "local", false); e != nil {
		t.Fatal(e)
	}
	if _, e = call(d2, "nodes", req); e == nil {
		t.Fatal("disabled server reachable")
	}
	if e = s.DeleteMCPServer(engine.Admin, v.ID); e != nil {
		t.Fatal(e)
	}
	if _, e = s.MCPServer(v.ID); !errors.Is(e, engine.ErrNotFound) {
		t.Fatal(e)
	}
}

func TestLibraryMCPHTTP(t *testing.T) {
	srv := mcp.NewServer(&mcp.Implementation{Name: "http-fixture", Version: "1"}, nil)
	mcp.AddTool(srv, &mcp.Tool{Name: "ping"}, func(_ context.Context, _ *mcp.CallToolRequest, _ struct{}) (*mcp.CallToolResult, any, error) {
		return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: "HTTP_OK"}}}, nil, nil
	})
	handler := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return srv }, nil)
	h := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer test-only-token" {
			w.WriteHeader(401)
			return
		}
		handler.ServeHTTP(w, r)
	}))
	defer h.Close()
	s, e := engine.Open(t.TempDir())
	if e != nil {
		t.Fatal(e)
	}
	defer s.Close()
	v, e := s.AddMCPServer(engine.Admin, engine.MCPServer{Name: "HTTP fixture", Transport: "http", Endpoint: h.URL, Bearer: "test-only-token"})
	if e != nil {
		t.Fatal(e)
	}
	if v.Bearer != "" {
		t.Fatal("registration leaked token")
	}
	ls, e := s.MCPServers(engine.Admin)
	if e != nil || len(ls) != 1 || ls[0].Bearer != "" {
		t.Fatal("list leaked token", e)
	}
	if e = s.SetCapabilityBinding(engine.Admin, v.ID, "local", true); e != nil {
		t.Fatal(e)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	rep, e := invokeLibraryMCP(ctx, s, engine.Admin, "local", ExecArgs{Capability: v.ID, Operation: "ping"})
	if e != nil || rep.Text != "HTTP_OK" {
		t.Fatal(rep, e)
	}
	if _, e = s.AddMCPServer(engine.Admin, engine.MCPServer{Name: "bad", Transport: "http", Endpoint: "http://example.com/mcp", Bearer: "test-only-token"}); e == nil {
		t.Fatal("accepted plaintext credential")
	}
}

func TestLibraryMCPSSHScope(t *testing.T) {
	s, e := engine.Open(t.TempDir())
	if e != nil {
		t.Fatal(e)
	}
	defer s.Close()
	if _, e = s.AddWorkspace(engine.Admin, engine.Workspace{Name: "test", Root: t.TempDir()}); e != nil {
		t.Fatal(e)
	}
	if _, e = s.NewClient(engine.Admin, "local-only", "test"); e != nil {
		t.Fatal(e)
	}
	if _, e = s.AddNode(engine.Admin, engine.NodeCreate{Name: "ssh-fixture", Mode: "ssh", SSHTarget: "fixture@localhost"}); e != nil {
		t.Fatal(e)
	}
	v, e := s.AddMCPServer(engine.Admin, engine.MCPServer{Name: "remote", Transport: "ssh", Node: "ssh-fixture", Command: "/usr/bin/true"})
	if e != nil {
		t.Fatal(e)
	}
	if v.Node != "ssh-fixture" {
		t.Fatal("wrong node")
	}
	if e = s.SetCapabilityBinding(engine.Admin, v.ID, v.Node, true); e != nil {
		t.Fatal(e)
	}
	if e = s.SetCapabilityGrant(engine.Admin, "local-only", v.ID, v.Node, true); !errors.Is(e, engine.ErrDenied) {
		t.Fatal("remote grant escaped node scope", e)
	}
	if _, e = invokeLibraryMCP(context.Background(), s, engine.Admin, "local", ExecArgs{Capability: v.ID, Operation: "test"}); !errors.Is(e, engine.ErrDenied) {
		t.Fatal("wrong node invocation", e)
	}
	if e = s.DeleteNode(engine.Admin, v.Node); e != nil {
		t.Fatal(e)
	}
	if _, e = s.MCPServer(v.ID); !errors.Is(e, engine.ErrNotFound) {
		t.Fatal("dangling MCP resource", e)
	}
}
