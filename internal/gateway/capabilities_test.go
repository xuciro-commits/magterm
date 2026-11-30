package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"magterm/internal/engine"
	"magterm/internal/mcp"
)

func TestCapabilityDiscoveryAndAuthorization(t *testing.T) {
	s, e := engine.Open(t.TempDir())
	if e != nil {
		t.Fatal(e)
	}
	defer s.Close()
	for _, w := range []engine.Workspace{{Name: "shell", Root: t.TempDir(), Shell: true}, {Name: "restricted", Root: t.TempDir(), Shell: false}} {
		if _, e = s.AddWorkspace(engine.Admin, w); e != nil {
			t.Fatal(e)
		}
	}
	for _, x := range []struct{ name, ws string }{{"agent", "shell"}, {"restricted", "restricted"}} {
		if _, e = s.NewClient(engine.Admin, x.name, x.ws); e != nil {
			t.Fatal(e)
		}
	}
	agent := engine.Principal{Name: "agent", Workspace: "shell"}
	restricted := engine.Principal{Name: "restricted", Workspace: "restricted"}
	ctx := context.Background()
	call := func(p engine.Principal, name, raw string) (ToolReply, error) {
		return Local(s, p)(ctx, name, json.RawMessage(raw))
	}
	r, e := call(agent, "nodes", `{"action":"discover"}`)
	if e != nil || !strings.Contains(r.Text, "cua-driver") {
		t.Fatal(r, e)
	}
	v, _ := json.Marshal(r.Structured)
	if strings.Contains(string(v), `"proxy_allowed":true`) {
		t.Fatal("proxy granted by default")
	}
	r, e = call(restricted, "nodes", `{"action":"discover"}`)
	if e != nil {
		t.Fatal(e)
	}
	v, _ = json.Marshal(r.Structured)
	if string(v) != `{"capabilities":[]}` {
		t.Fatal(string(v))
	}
	if e = s.SetCapabilityGrant(engine.Admin, "restricted", "cua-driver", "local", true); !errors.Is(e, engine.ErrDenied) {
		t.Fatal("restricted grant", e)
	}
	_, e = call(agent, "exec", `{"capability":"cua-driver","operation":"list_windows"}`)
	if !errors.Is(e, engine.ErrDenied) {
		t.Fatal("unauthorized proxy", e)
	}
	if e = s.SetCapabilityGrant(engine.Admin, "agent", "cua-driver", "local", true); e != nil {
		t.Fatal(e)
	}
	for _, raw := range []string{
		`{"capability":"cua-driver","operation":"kill_app"}`,
		`{"capability":"cua-driver","operation":"click","arguments":{"pid":1,"window_id":2,"element_token":"a","delivery_mode":"foreground"}}`,
		`{"capability":"cua-driver","operation":"get_window_state","arguments":{"pid":1,"window_id":2,"screenshot_out_file":"/tmp/x"}}`,
		`{"capability":"cua-driver","operation":"list_windows","command":"echo test"}`,
	} {
		if _, e = call(agent, "exec", raw); e == nil {
			t.Fatal("allowed invalid broker call", raw)
		}
	}
	if e = s.SetCapabilityBinding(engine.Admin, "cua-driver", "local", false); e != nil {
		t.Fatal(e)
	}
	if s.CapabilityGrant("agent", "cua-driver", "local") {
		t.Fatal("grant survived disabling binding")
	}
	if e = s.SetCapabilityBinding(engine.Admin, "cua-driver", "local", true); e != nil {
		t.Fatal(e)
	}
	if s.CapabilityGrant("agent", "cua-driver", "local") {
		t.Fatal("grant resurrected")
	}
	if e = s.SetCompatibilityReport(engine.Admin, engine.CompatibilityReport{Actor: "agent", Kind: "image", State: "unsupported", Note: "client did not pass through image"}); e != nil {
		t.Fatal(e)
	}
	rs, e := s.CompatibilityReports(engine.Admin)
	if e != nil || len(rs) != 1 || rs[0].State != "unsupported" {
		t.Fatal(rs, e)
	}
	if e = s.SetCompatibilityReport(agent, engine.CompatibilityReport{Actor: "agent", Kind: "image", State: "verified"}); !errors.Is(e, engine.ErrDenied) {
		t.Fatal("agent can forge admin report", e)
	}
	// Structured discovery and typed result serialization survive the HTTP hop.
	admin, _ := s.AdminToken()
	h := httptest.NewServer(Server{Store: s, AdminToken: admin}.Handler())
	defer h.Close()
	r, e = NewRemote(h.URL, admin).Dispatch(ctx, "nodes", json.RawMessage(`{"action":"discover"}`))
	if e != nil || r.Structured == nil {
		t.Fatal(r, e)
	}
	native := ToolReply{Native: &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: "AX"}, &mcp.ImageContent{Data: []byte{1, 2, 3}, MIMEType: "image/png"}}}}
	raw, e := json.Marshal(native)
	if e != nil {
		t.Fatal(e)
	}
	var decoded ToolReply
	if e = json.Unmarshal(raw, &decoded); e != nil {
		t.Fatal(e)
	}
	if got, ok := decoded.MCPResult().Content[1].(*mcp.ImageContent); !ok || len(got.Data) != 3 {
		t.Fatal("native image lost")
	}
}
func TestLiveCuaCapability(t *testing.T) {
	if os.Getenv("MAGTERM_TEST_CUA") != "1" {
		t.Skip("opt-in local driver test")
	}
	if resolveCuaBinary() == "" {
		t.Fatal("Cua Driver unavailable")
	}
	s, e := engine.Open(t.TempDir())
	if e != nil {
		t.Fatal(e)
	}
	defer s.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 25*time.Second)
	defer cancel()
	for i := 0; i < 2; i++ {
		r, e := Local(s, engine.Admin)(ctx, "exec", json.RawMessage(`{"node":"local","capability":"cua-driver","operation":"list_windows","arguments":{"on_screen_only":true}}`))
		if e != nil || r.IsError || r.Native == nil || len(r.Native.Content) == 0 {
			t.Fatalf("proxy call %d: %v", i, e)
		}
	}
	views := s.CapabilityRuntime.Snapshot()
	if len(views) != 1 || views[0].Resource != "cua-driver" || views[0].State != "idle" || views[0].Protocol == "" {
		t.Fatal("CUA runtime diagnostics missing", views)
	}
	r, e := Local(s, engine.Admin)(ctx, "nodes", json.RawMessage(`{"action":"describe","node":"local","capability":"cua-driver","operation":"get_window_state"}`))
	if e != nil || r.Structured["broker_schema"] == nil {
		t.Fatal("schema missing", e)
	}
}
