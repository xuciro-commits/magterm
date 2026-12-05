package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"magterm/internal/engine"
	"magterm/internal/mcp"
	"testing"
)

func TestRouteMetricsAllDispatchBranches(t *testing.T) {
	s, _ := openCollabTestEnv(t)
	p := reliabilityClient(t, s, "metric-probe")
	ctx := v2Context("metric-probe")
	d := Local(s, p)
	for i, tc := range []struct {
		tool, kind string
		args       map[string]any
		fail       bool
	}{
		{"exec", "execute", map[string]any{"command": "printf fixture", "task": "metric test"}, false},
		{"exec", "control", map[string]any{"capability": "memo", "operation": "list"}, false},
		{"exec", "control", map[string]any{"capability": "collab", "operation": "self"}, false},
		{"exec", "discover", map[string]any{"capability": "catalog", "operation": "search", "arguments": map[string]any{"query": "memo.add"}}, false},
		{"nodes", "inspect", map[string]any{"action": "inspect", "id": "memo.add"}, false},
		{"jobs", "query", map[string]any{"state": "invalid"}, true},
		{"session", "query", map[string]any{"action": "list"}, false},
		{"io", "resume", map[string]any{"id": "invalid"}, true},
	} {
		raw, _ := json.Marshal(tc.args)
		rep, e := d(ctx, tc.tool, raw)
		if (e != nil || rep.IsError) != tc.fail {
			t.Fatalf("call %d unexpected result: %v %s", i, e, rep.Text)
		}
		rows := s.Routes.Snapshot()
		if len(rows) != i+1 {
			t.Fatalf("call %d yielded %d traces", i, len(rows))
		}
		r := rows[i]
		if r.Ended == 0 || r.ArgumentBytes != len(raw) || r.Kind != tc.kind || (r.Phase == "failed") != tc.fail {
			t.Fatalf("bad trace: %+v", r)
		}
		if e == nil {
			out := rep.MCPResult()
			n := 0
			for _, c := range out.Content {
				if x, ok := c.(*mcp.TextContent); ok {
					n += len(x.Text)
				}
			}
			if n != r.ResponseTextBytes {
				t.Fatalf("text actual %d trace %d", n, r.ResponseTextBytes)
			}
			if out.StructuredContent != nil {
				b, _ := json.Marshal(out.StructuredContent)
				if len(b) != r.ResponseStructuredBytes {
					t.Fatalf("structured actual %d trace %d", len(b), r.ResponseStructuredBytes)
				}
			}
		}
	}
	m := s.Routes.Metrics()
	if m.Metrics.Calls != 8 || m.Metrics.Failed != 2 || m.Metrics.Discover != 1 || m.Metrics.Inspect != 1 || m.Metrics.Control != 2 {
		t.Fatal(m)
	}
}
func TestRouteMetricsNativeAndErrors(t *testing.T) {
	native := &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: "中文"}, &mcp.ImageContent{Data: []byte{1, 2, 3}}, &mcp.AudioContent{Data: []byte{4, 5}}, &mcp.EmbeddedResource{Resource: &mcp.ResourceContents{URI: "abc", Text: "xy", Blob: []byte{6}}}}, StructuredContent: map[string]any{"a": 1}, IsError: true}
	m := measureRouteCompletion(ToolReply{Text: "not emitted", Native: native}, nil, 12, false)
	if m.TextBytes != 8 || m.BinaryBytes != 6 || m.LinkBytes != 3 || m.StructuredBytes != 7 || !m.Failed || m.MeasurementIncomplete {
		t.Fatal(m)
	}
	m = measureRouteCompletion(ToolReply{}, engine.WithEffect(errors.New("bad"), engine.EffectNone), 1, false)
	if m.RPCErrorBytes != 0 || m.TextBytes <= 3 || m.StructuredBytes == 0 || !m.Failed {
		t.Fatal(m)
	}
	m = measureRouteCompletion(ToolReply{}, context.Canceled, 1, false)
	if m.RPCErrorBytes != len(context.Canceled.Error()) || m.TextBytes != 0 || !m.Failed {
		t.Fatal(m)
	}
}
