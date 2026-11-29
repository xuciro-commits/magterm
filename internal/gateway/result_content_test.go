package gateway

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"image"
	"image/color"
	"image/png"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"magterm/internal/engine"
)

func TestTypedMCPRoundTrip(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	s, e := engine.Open(t.TempDir())
	if e != nil {
		t.Fatal(e)
	}
	defer s.Close()
	_, e = s.AddWorkspace(engine.Admin, engine.Workspace{Name: "test", Root: t.TempDir(), Shell: true})
	if e != nil {
		t.Fatal(e)
	}
	admin, _ := s.AdminToken()
	tok, e := s.NewClient(engine.Admin, "typed", "test")
	if e != nil {
		t.Fatal(e)
	}
	h := httptest.NewServer(Server{Store: s, AdminToken: admin}.Handler())
	defer h.Close()
	r := NewRemote(h.URL, tok)
	server := ObserveMCP(NewMCPWithOptions(r.Dispatch, ObservedMCPOptions(nil, r.ObserveMCP)), r.ObserveMCP)
	a, b := mcp.NewInMemoryTransports()
	ss, e := server.Connect(ctx, a, nil)
	if e != nil {
		t.Fatal(e)
	}
	defer ss.Close()
	client := mcp.NewClient(&mcp.Implementation{Name: "typed-test", Version: "1"}, nil)
	cs, e := client.Connect(ctx, b, nil)
	if e != nil {
		t.Fatal(e)
	}
	defer cs.Close()
	tools, e := cs.ListTools(ctx, nil)
	if e != nil || len(tools.Tools) != 5 {
		t.Fatalf("tools %v %v", tools, e)
	}
	call := func(command, encoding string) *mcp.CallToolResult {
		t.Helper()
		res, e := cs.CallTool(ctx, &mcp.CallToolParams{Name: "exec", Arguments: map[string]any{"command": command, "encoding": encoding, "wait_ms": 3000}})
		if e != nil || res.IsError {
			t.Fatalf("call %s: %v %v", encoding, e, res)
		}
		return res
	}
	img := image.NewRGBA(image.Rect(0, 0, 2, 2))
	img.Set(0, 0, color.White)
	var data bytes.Buffer
	_ = png.Encode(&data, img)
	// portable shell printf of escaped bytes, no external decoder dependency
	command := func(raw []byte) string {
		var b strings.Builder
		b.WriteString("printf '")
		for _, v := range raw {
			b.WriteString("\\")
			b.WriteString(string([]byte{'0' + v/64, '0' + v/8%8, '0' + v%8}))
		}
		b.WriteString("'")
		return b.String()
	}
	res := call(command(data.Bytes()), "image")
	if len(res.Content) != 2 {
		t.Fatalf("content count %d", len(res.Content))
	}
	got, ok := res.Content[1].(*mcp.ImageContent)
	if !ok || got.MIMEType != "image/png" || !bytes.Equal(got.Data, data.Bytes()) {
		t.Fatalf("image content invalid")
	}
	res = call("printf '%s' '{\"id\":9007199254740993}'", "json")
	// The SDK client decodes arbitrary numbers as float64. Exact source JSON is
	// preserved in the text fallback and the gateway wire, not in that client map.
	if res.StructuredContent == nil || !strings.Contains(res.Content[0].(*mcp.TextContent).Text, "9007199254740993") {
		t.Fatal("missing exact JSON text fallback")
	}
	rawReply, e := r.Dispatch(ctx, "exec", json.RawMessage(`{"command":"printf '%s' '{\"id\":9007199254740993}'","encoding":"json"}`))
	if e != nil {
		t.Fatal(e)
	}
	raw, _ := json.Marshal(rawReply.Structured)
	if !bytes.Contains(raw, []byte("9007199254740993")) {
		t.Fatalf("gateway precision: %s", raw)
	}
	res = call("printf '%s' 'file data'", "resource")
	if got, ok := res.Content[1].(*mcp.EmbeddedResource); !ok || string(got.Resource.Blob) != "file data" {
		t.Fatal("resource lost")
	}
	res = call("printf '%s' '{\"uri\":\"https://example.com/file\",\"name\":\"file\"}'", "resource_link")
	if got, ok := res.Content[1].(*mcp.ResourceLink); !ok || got.URI != "https://example.com/file" {
		t.Fatal("resource link lost")
	}
	res = call(command([]byte("RIFF\x24\x00\x00\x00WAVEfmt \x10\x00\x00\x00")), "audio")
	if _, ok := res.Content[1].(*mcp.AudioContent); !ok {
		t.Fatal("audio missing")
	}
	res = call("printf hello", "utf8")
	if len(res.Content) != 1 {
		t.Fatal("text compatibility")
	}
	obs := s.MCP.Get("typed")
	if obs.DiscoveredAt == 0 || obs.ToolsListedAt == 0 || obs.Calls != 6 || obs.LastCallAt == 0 || obs.LastGatewayCallAt == 0 {
		t.Fatalf("missing observation %+v", obs)
	}
	legacyA, legacyB := mcp.NewInMemoryTransports()
	legacySrv, e := server.Connect(ctx, legacyA, nil)
	if e != nil {
		t.Fatal(e)
	}
	defer legacySrv.Close()
	legacyClient, e := client.Connect(ctx, legacyB, &mcp.ClientSessionOptions{ProtocolVersion: "2025-11-25"})
	if e != nil {
		t.Fatal(e)
	}
	defer legacyClient.Close()
	if _, e = legacyClient.ListTools(ctx, nil); e != nil {
		t.Fatal(e)
	}
	if s.MCP.Get("typed").InitializedAt == 0 {
		t.Fatal("legacy handshake not observed")
	}
	// Unauthorized state reports cannot mark an agent ready.
	req, _ := http.NewRequest("POST", h.URL+"/api/v1/mcp-observation", strings.NewReader(`{"method":"tools/call"}`))
	resp, e := http.DefaultClient.Do(req)
	if e != nil {
		t.Fatal(e)
	}
	resp.Body.Close()
	if resp.StatusCode != 401 {
		t.Fatal(resp.StatusCode)
	}
	// Confirm standard image wire uses bytes encoded as base64, not text.
	wire, _ := json.Marshal(got)
	if !bytes.Contains(wire, []byte(base64.StdEncoding.EncodeToString(data.Bytes()))) {
		t.Fatal("missing wire bytes")
	}
}
