package mcp

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestToolListChangedNotification(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	s := NewServer(nil, &ServerOptions{Capabilities: &ServerCapabilities{Tools: &ToolCapabilities{ListChanged: true}}})
	handler := func(context.Context, *CallToolRequest, struct{}) (*CallToolResult, any, error) { return nil, nil, nil }
	AddTool(s, &Tool{Name: "one", Description: "old"}, handler)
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
	send := func(id, method string, params json.RawMessage) {
		t.Helper()
		m := rpcMessage{Method: method, Params: params}
		if id != "" {
			m.ID = json.RawMessage(id)
		}
		if e := c.Write(ctx, m); e != nil {
			t.Fatal(e)
		}
	}
	read := func() rpcMessage {
		t.Helper()
		m, e := c.Read(ctx)
		if e != nil {
			t.Fatal(e)
		}
		return m
	}
	send("1", "initialize", json.RawMessage(`{"protocolVersion":"2025-03-26"}`))
	var init InitializeResult
	if e = json.Unmarshal(read().Result, &init); e != nil || !init.Capabilities.Tools.ListChanged {
		t.Fatal(init, e)
	}
	send("", "notifications/initialized", nil)
	send("2", "tools/list", nil)
	_ = read()
	before := ToolCatalogHash(s.Tools())
	AddTool(s, &Tool{Name: "one", Description: "old"}, handler)
	short, stop := context.WithTimeout(ctx, 30*time.Millisecond)
	if m, e := c.Read(short); e == nil {
		t.Fatal("spurious notification", m)
	}
	stop()
	AddTool(s, &Tool{Name: "one", Description: "new"}, handler)
	if m := read(); m.Method != "notifications/tools/list_changed" || len(m.ID) != 0 {
		t.Fatal(m)
	}
	if ToolCatalogHash(s.Tools()) == before {
		t.Fatal("metadata change not reflected")
	}
	send("3", "tools/list", nil)
	var list ListToolsResult
	if e = json.Unmarshal(read().Result, &list); e != nil || len(list.Tools) != 1 || list.Tools[0].Description != "new" {
		t.Fatal(list, e)
	}
	AddTool(s, &Tool{Name: "two"}, handler)
	if m := read(); m.Method != "notifications/tools/list_changed" {
		t.Fatal(m)
	}
}

func TestStatelessHTTPDoesNotAdvertiseNotifications(t *testing.T) {
	s := NewServer(nil, &ServerOptions{Capabilities: &ServerCapabilities{Tools: &ToolCapabilities{ListChanged: true}}})
	h := NewStreamableHTTPHandler(func(*http.Request) *Server { return s }, nil)
	req := httptest.NewRequest("POST", "/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-03-26"}}`))
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	var v struct {
		Result InitializeResult `json:"result"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &v); err != nil || v.Result.Capabilities.Tools.ListChanged {
		t.Fatal(w.Body.String(), err)
	}
}
