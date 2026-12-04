package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"magterm/internal/engine"
	"magterm/internal/mcp"
	"os"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestProtocolContractV1(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	srv := NewMCP(func(_ context.Context, name string, raw json.RawMessage) (ToolReply, error) {
		return ToolReply{Text: name + ":" + string(raw)}, nil
	})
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
	if got := mcp.ToolCatalogHash(r.Tools); got != ProtocolCatalogHash() {
		t.Fatal("wire hash mismatch", got)
	}
	for _, v := range []struct {
		name string
		args map[string]any
	}{
		{"nodes", map[string]any{}},
		{"exec", map[string]any{"command": "printf test"}},
		{"session", map[string]any{"action": "list"}},
		{"io", map[string]any{"id": "legacy", "cursor": 1}},
		{"jobs", map[string]any{}},
	} {
		res, e := cs.CallTool(ctx, &mcp.CallToolParams{Name: v.name, Arguments: v.args})
		if e != nil || res.IsError {
			t.Fatalf("call %s: %v %v", v.name, res, e)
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
}

func TestProtocolDiagnosticEvidence(t *testing.T) {
	s, e := engine.Open(t.TempDir())
	if e != nil {
		t.Fatal(e)
	}
	defer s.Close()
	if got := protocolStatus(s, "agent"); got.CatalogState != "unobserved" {
		t.Fatal(got)
	}
	s.MCP.RecordCatalog("agent", "tools/list", false, "stale")
	if got := protocolStatus(s, "agent"); got.CatalogState != "bridge_mismatch" {
		t.Fatal(got)
	}
	s.MCP.RecordCatalog("agent", "tools/list", false, ProtocolCatalogHash())
	if got := protocolStatus(s, "agent"); got.CatalogState != "bridge_match" || got.HostSchemaState != "unobserved" || got.DaemonVersion != engine.Version || got.PrimitiveSchemaHash != ProtocolCatalogHash() || got.DynamicCatalogHash != DiscoveryContractHash() {
		t.Fatal(got)
	}
}

// Freeze the actual wire contract, not only the Go field names. The reviewed
// v1 baseline includes descriptions, required/types, annotations and schemas.
// No automatic golden regeneration is allowed during normal checks.
func TestPrimitiveSchemaGolden(t *testing.T) {
	tools := NewMCP(nil).Tools()
	slices.SortFunc(tools, func(a, b *mcp.Tool) int { return strings.Compare(a.Name, b.Name) })
	raw, e := json.MarshalIndent(tools, "", "  ")
	if e != nil {
		t.Fatal(e)
	}
	want, e := os.ReadFile("testdata/primitive-schema-v1.json")
	if e != nil {
		t.Fatal(e)
	}
	if !bytes.Equal(append(raw, '\n'), want) {
		t.Fatalf("public MCP contract changed; do not expand five primitives. Review explicit migration before editing golden. Actual fingerprint: %s", PrimitiveSchemaHash())
	}
	if got := PrimitiveSchemaHash(); got != "sha256:49a35b4fa7423beaa554b9db82b45d7f18baa0993f0de2adece0c2c5b8b8b61b" {
		t.Fatal("v1 public fingerprint changed", got)
	}
	if got := DiscoveryContractHash(); !strings.HasPrefix(got, "sha256:") || got == PrimitiveSchemaHash() {
		t.Fatal("discovery boundary not distinct", got)
	}
}
