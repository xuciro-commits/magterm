package gateway

import (
	"context"
	"encoding/json"
	"magterm/internal/engine"
	"magterm/internal/mcp"
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"
)

func TestProtocolContractV1(t *testing.T) {
	for _, confirm := range []bool{false, true} {
		name := "silent"
		if confirm {
			name = "confirm"
		}
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			srv := NewMCPForClient(func(_ context.Context, name string, raw json.RawMessage) (ToolReply, error) {
				return ToolReply{Text: name + ":" + string(raw)}, nil
			}, nil, confirm)
			a, b := mcp.NewInMemoryTransports()
			ss, e := srv.Connect(ctx, a, nil)
			if e != nil {
				t.Fatal(e)
			}
			defer ss.Close()
			cs, e := mcp.NewClient(&mcp.Implementation{Name: "legacy-v1", Version: "1"}, nil).Connect(ctx, b, &mcp.ClientSessionOptions{ProtocolVersion: "2025-03-26"})
			if e != nil {
				t.Fatal(e)
			}
			defer cs.Close()
			r, e := cs.ListTools(ctx, nil)
			if e != nil {
				t.Fatal(e)
			}
			if len(r.Tools) != 5 {
				t.Fatal("public tool count changed", len(r.Tools))
			}
			raw, e := json.MarshalIndent(r.Tools, "", "  ")
			if e != nil {
				t.Fatal(e)
			}
			raw = append(raw, '\n')
			path := filepath.Join("testdata", "protocol-v1-"+name+".json")
			if os.Getenv("MAGTERM_UPDATE_PROTOCOL_LOCK") == "1" {
				if e = os.MkdirAll(filepath.Dir(path), 0755); e != nil {
					t.Fatal(e)
				}
				if e = os.WriteFile(path, raw, 0644); e != nil {
					t.Fatal(e)
				}
			}
			want, e := os.ReadFile(path)
			if e != nil {
				t.Fatal(e)
			}
			if string(raw) != string(want) {
				t.Fatalf("Protocol %s public catalog changed (%s). Restore compatibility or explicitly version the contract; do not regenerate casually.", ProtocolVersion, name)
			}
			if got := mcp.ToolCatalogHash(r.Tools); got != ProtocolCatalogHash(confirm) {
				t.Fatal("wire hash mismatch", got)
			}
			// Legacy requests remain valid and preserve their decoded shape.
			for _, v := range []struct {
				name string
				args map[string]any
			}{
				{"nodes", map[string]any{}}, {"nodes", map[string]any{"action": "discover"}}, {"nodes", map[string]any{"action": "describe", "node": "local", "capability": "cua-driver", "operation": "get_window_state"}}, {"nodes", map[string]any{"action": "mcp/list"}}, {"nodes", map[string]any{"action": "skills/list"}}, {"exec", map[string]any{"command": "printf test"}}, {"exec", map[string]any{"capability": "fixture", "operation": "echo", "arguments": map[string]any{"value": "test"}}}, {"session", map[string]any{"action": "list"}}, {"io", map[string]any{"id": "legacy", "cursor": 1}}, {"jobs", map[string]any{}},
			} {
				res, e := cs.CallTool(ctx, &mcp.CallToolParams{Name: v.name, Arguments: v.args})
				if e != nil || res.IsError {
					t.Fatalf("legacy %s: %v %v", v.name, res, e)
				}
				got := res.Content[0].(*mcp.TextContent).Text
				var decoded map[string]any
				if e = json.Unmarshal([]byte(got[len(v.name)+1:]), &decoded); e != nil {
					t.Fatal(e)
				}
				expected, _ := json.Marshal(v.args)
				var normalized map[string]any
				_ = json.Unmarshal(expected, &normalized)
				if !reflect.DeepEqual(decoded, normalized) {
					t.Fatal(v.name, decoded, normalized)
				}
			}
		})
	}
}

func TestProtocolDiagnosticEvidence(t *testing.T) {
	s, e := engine.Open(t.TempDir())
	if e != nil {
		t.Fatal(e)
	}
	defer s.Close()
	if got := protocolStatus(s, "agent", false); got.CatalogState != "unobserved" {
		t.Fatal(got)
	}
	s.MCP.RecordCatalog("agent", "tools/list", false, ProtocolCatalogHash(true))
	if got := protocolStatus(s, "agent", false); got.CatalogState != "bridge_mismatch" {
		t.Fatal(got)
	}
	s.MCP.RecordCatalog("agent", "tools/list", false, ProtocolCatalogHash(false))
	if got := protocolStatus(s, "agent", false); got.CatalogState != "bridge_match" {
		t.Fatal(got)
	}
	s.MCP.Record("agent", "tools/call", false)
	if got := protocolStatus(s, "agent", false); got.CatalogState != "bridge_match" {
		t.Fatal(got)
	}
	s.MCP.Reset("agent")
	if got := protocolStatus(s, "agent", false); got.CatalogState != "unobserved" {
		t.Fatal(got)
	}
}
