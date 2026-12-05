package mcp

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestStructuredContentNilWire(t *testing.T) {
	var nilMap map[string]any
	var nilPtr *struct{ Value string }
	var nilSlice []string
	for _, c := range []struct {
		name  string
		value any
		want  string
	}{
		{"nil", nil, ""}, {"typed-map", nilMap, ""}, {"typed-pointer", nilPtr, ""}, {"typed-slice", nilSlice, ""},
		{"empty-map", map[string]any{}, "{}"}, {"object", map[string]any{"ok": true}, `{"ok":true}`},
		{"array", []string{}, "[]"}, {"bool", false, "false"}, {"zero", 0, "0"},
		{"explicit-json-null", json.RawMessage("null"), "null"},
	} {
		t.Run(c.name, func(t *testing.T) {
			b, e := json.Marshal(&CallToolResult{StructuredContent: c.value})
			if e != nil {
				t.Fatal(e)
			}
			var m map[string]json.RawMessage
			if e = json.Unmarshal(b, &m); e != nil {
				t.Fatal(e)
			}
			if string(m["structuredContent"]) != c.want || string(m["content"]) != "[]" {
				t.Fatal(string(b))
			}
		})
	}
}

func wireFixture() *Server {
	s := NewServer(&Implementation{Name: "wire-fixture", Version: "1"}, nil)
	AddTool(s, &Tool{Name: "plain"}, func(context.Context, *CallToolRequest, struct{}) (*CallToolResult, map[string]any, error) {
		return &CallToolResult{Content: []Content{&TextContent{Text: "ok"}}}, nil, nil
	})
	AddTool(s, &Tool{Name: "object"}, func(context.Context, *CallToolRequest, struct{}) (*CallToolResult, map[string]any, error) {
		return nil, map[string]any{"ok": true}, nil
	})
	AddTool(s, &Tool{Name: "empty"}, func(context.Context, *CallToolRequest, struct{}) (*CallToolResult, map[string]any, error) {
		return nil, nil, nil
	})
	return s
}

func TestModernAndLegacyHTTPWire(t *testing.T) {
	s := wireFixture()
	h := NewStreamableHTTPHandler(func(*http.Request) *Server { return s }, nil)
	for _, version := range []string{"2024-11-05", "2025-11-25", "2026-07-28"} {
		t.Run(version, func(t *testing.T) {
			modern := version == "2026-07-28"
			call := func(method, params string) map[string]json.RawMessage {
				t.Helper()
				var p map[string]any
				if e := json.Unmarshal([]byte(params), &p); e != nil {
					t.Fatal(e)
				}
				if modern {
					p["_meta"] = map[string]any{"io.modelcontextprotocol/protocolVersion": version}
				}
				raw, _ := json.Marshal(p)
				req := httptest.NewRequest("POST", "/mcp", strings.NewReader(fmt.Sprintf(`{"jsonrpc":"2.0","id":1,"method":%q,"params":%s}`, method, raw)))
				req.Header.Set("MCP-Protocol-Version", version)
				req.Header.Set("Mcp-Method", method)
				if name, ok := p["name"].(string); ok {
					req.Header.Set("Mcp-Name", name)
				}
				w := httptest.NewRecorder()
				h.ServeHTTP(w, req)
				var reply struct {
					Result map[string]json.RawMessage
					Error  json.RawMessage
				}
				if e := json.Unmarshal(w.Body.Bytes(), &reply); e != nil || reply.Error != nil || w.Code != 200 {
					t.Fatal(w.Code, w.Body.String(), e)
				}
				if modern {
					if string(reply.Result["resultType"]) != `"complete"` {
						t.Fatalf("%s: missing modern discriminator: %s", method, w.Body.String())
					}
					var meta map[string]json.RawMessage
					_ = json.Unmarshal(reply.Result["_meta"], &meta)
					if len(meta["io.modelcontextprotocol/serverInfo"]) == 0 {
						t.Fatal("missing serverInfo", w.Body.String())
					}
					switch method {
					case "server/discover", "tools/list", "resources/list", "resources/templates/list", "resources/read":
						if string(reply.Result["ttlMs"]) != "0" || string(reply.Result["cacheScope"]) != `"private"` {
							t.Fatal("missing conservative cache hints", w.Body.String())
						}
					}
				} else if _, ok := reply.Result["resultType"]; ok {
					t.Fatal("modern field leaked to legacy", w.Body.String())
				}
				return reply.Result
			}
			if modern {
				call("server/discover", "{}")
			} else {
				call("initialize", fmt.Sprintf(`{"protocolVersion":%q}`, version))
			}
			list := call("tools/list", "{}")
			var tools []Tool
			_ = json.Unmarshal(list["tools"], &tools)
			if len(tools) != 3 {
				t.Fatal(tools)
			}
			for _, name := range []string{"plain", "empty", "object"} {
				got := call("tools/call", fmt.Sprintf(`{"name":%q}`, name))
				if name == "object" {
					if string(got["structuredContent"]) != `{"ok":true}` {
						t.Fatal(got)
					}
				} else if _, ok := got["structuredContent"]; ok {
					t.Fatal("nil structured result", got)
				}
				if name == "empty" && string(got["content"]) != "[]" {
					t.Fatal("synthetic null text", got)
				}
			}
			call("ping", "{}")
			call("resources/list", "{}")
			call("resources/templates/list", "{}")
		})
	}
}

func TestModernStdioStyleWire(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	s := wireFixture()
	a, b := NewInMemoryTransports()
	ss, e := s.Connect(ctx, a, nil)
	if e != nil {
		t.Fatal(e)
	}
	defer ss.Close()
	c, e := b.Connect(ctx)
	if e != nil {
		t.Fatal(e)
	}
	defer c.Close()
	call := func(id, method, params string) map[string]json.RawMessage {
		t.Helper()
		if e := c.Write(ctx, rpcMessage{ID: json.RawMessage(id), Method: method, Params: json.RawMessage(params)}); e != nil {
			t.Fatal(e)
		}
		m, e := c.Read(ctx)
		if e != nil || m.Error != nil {
			t.Fatal(e, m.Error)
		}
		var r map[string]json.RawMessage
		if e = json.Unmarshal(m.Result, &r); e != nil {
			t.Fatal(e)
		}
		return r
	}
	call("1", "server/discover", `{"_meta":{"io.modelcontextprotocol/protocolVersion":"2026-07-28"}}`)
	if got := call("2", "tools/list", "{}"); string(got["resultType"]) != `"complete"` {
		t.Fatal(got)
	}
	if got := call("3", "tools/call", `{"name":"plain"}`); string(got["resultType"]) != `"complete"` || got["structuredContent"] != nil {
		t.Fatal(got)
	}
}
