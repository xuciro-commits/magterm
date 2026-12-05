package gateway

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"magterm/internal/engine"
)

// Modern stateless MCP requests have no reliable conversation identity
// just because they use one actor token or carry a transport identifier.
// No phantom card and no implicit access to an enrolled chat.
func TestModernStatelessIdentityExplicitEnrollment(t *testing.T) {
	s, e := engine.Open(t.TempDir())
	if e != nil {
		t.Fatal(e)
	}
	defer s.Close()
	if _, e = s.AddWorkspace(engine.Admin, engine.Workspace{Name: "main", Root: t.TempDir()}); e != nil {
		t.Fatal(e)
	}
	grants := engine.DefaultClientGrants()
	grants.AllowRemoteIngress = true
	token, e := s.NewClientWithGrants(engine.Admin, "modern-agent", "main", grants)
	if e != nil {
		t.Fatal(e)
	}
	// The scoped HTTP ingress requires explicit remote permission.
	p, e := s.Auth(token, "")
	if e != nil {
		t.Fatal(e)
	}
	if !p.Grants.AllowRemoteIngress {
		t.Fatal("fixture must enable scoped ingress")
	}
	h := NewScopedMCPHandler(s, "")
	type reply struct {
		Content []struct{ Type, Text string }
		IsError bool
	}
	call := func(tool string, args map[string]any, transport, native string) (string, bool) {
		t.Helper()
		meta := map[string]any{"io.modelcontextprotocol/protocolVersion": "2026-07-28"}
		if native != "" {
			meta["conversation_id"] = native
		}
		b, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/call", "params": map[string]any{"name": tool, "arguments": args, "_meta": meta}})
		r := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:18781/mcp", strings.NewReader(string(b)))
		r.Header.Set("Authorization", "Bearer "+token)
		r.Header.Set("MCP-Protocol-Version", "2026-07-28")
		r.Header.Set("Mcp-Method", "tools/call")
		r.Header.Set("Mcp-Name", tool)
		if transport != "" {
			r.Header.Set("Mcp-Session-Id", transport)
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		var out struct {
			Result reply
			Error  json.RawMessage
		}
		if e := json.Unmarshal(w.Body.Bytes(), &out); e != nil || w.Code != 200 || out.Error != nil {
			t.Fatal(w.Code, w.Body.String(), e)
		}
		var text []string
		for _, c := range out.Result.Content {
			if c.Type == "text" {
				text = append(text, c.Text)
			}
		}
		return strings.Join(text, "\n"), out.Result.IsError
	}
	count := func(want int) {
		t.Helper()
		var n int
		if e := s.DB.QueryRow("SELECT count(*) FROM collab_workers WHERE actor=? AND dismissed_at=0", p.Name).Scan(&n); e != nil || n != want {
			t.Fatalf("workers=%d want=%d err=%v", n, want, e)
		}
	}
	for _, transport := range []string{"", "mcs_transport_a", "mcs_transport_b", "mcs_transport_a"} {
		text, bad := call("jobs", map[string]any{}, transport, "")
		if bad || strings.Contains(text, " worker=") {
			t.Fatal(text)
		}
	}
	count(0)
	for _, transport := range []string{"mcs_transport_a", "mcs_transport_b"} {
		text, bad := call("exec", map[string]any{"command": "printf NEVER"}, transport, "")
		if !bad || !strings.Contains(text, "identity=unbound") || !strings.Contains(text, "effect=none") {
			t.Fatal(text)
		}
	}
	var jobs int
	if e := s.DB.QueryRow("SELECT count(*) FROM jobs WHERE actor=?", p.Name).Scan(&jobs); e != nil || jobs != 0 {
		t.Fatal("anonymous jobs", jobs, e)
	}
	count(0)
	checkin := func() (string, string) {
		text, bad := call("exec", map[string]any{"capability": "collab", "operation": "checkin"}, "mcs_transport_a", "")
		w, handle := extractHeaderToken(text, "worker="), extractHeaderToken(text, "handle=")
		if bad || w == "" || handle == "" {
			t.Fatal(text)
		}
		return w, handle
	}
	first, handle := checkin()
	count(1)
	m, _, e := s.SendCollabMessage(engine.Admin, "owner", engine.CollabSendSpec{To: first, Body: "private-message-fixture"})
	if e != nil || m.ID == "" {
		t.Fatal(e)
	}
	text, bad := call("jobs", map[string]any{}, "mcs_transport_a", "")
	if bad || strings.Contains(text, "private-message-fixture") || strings.Contains(text, "worker="+first) {
		t.Fatal(text)
	}
	count(1)
	text, bad = call("jobs", map[string]any{"handle": handle}, "mcs_transport_b", "")
	if bad || !strings.Contains(text, "worker="+first) || !strings.Contains(text, "private-message-fixture") {
		t.Fatal(text)
	}
	count(1)
	text, bad = call("exec", map[string]any{"capability": "collab", "operation": "checkin", "handle": "ch_unknown123"}, "", "")
	if !bad {
		t.Fatal("invalid handle should not silently enroll", text)
	}
	count(1)
	second, secondHandle := checkin()
	if first == second || handle == secondHandle {
		t.Fatal("new explicit checkin reused previous identity")
	}
	count(2)
	for _, pair := range [][2]string{{first, handle}, {second, secondHandle}} {
		text, bad = call("exec", map[string]any{"command": "printf IDENTITY_OK", "handle": pair[1]}, "mcs_transport_b", "")
		if bad || !strings.Contains(text, "IDENTITY_OK") || extractHeaderToken(text, "worker=") != pair[0] || strings.Contains(text, "identity=unbound") {
			t.Fatal(text)
		}
		var bound int
		if e := s.DB.QueryRow("SELECT count(*) FROM collab_task_bindings b JOIN jobs j ON j.id=b.task_id WHERE b.worker_id=? AND j.actor=?", pair[0], p.Name).Scan(&bound); e != nil || bound != 1 {
			t.Fatal("binding", bound, e)
		}
	}
	text, bad = call("jobs", map[string]any{}, "", "host-native-session")
	native := extractHeaderToken(text, "worker=")
	if bad || native == "" {
		t.Fatal(text)
	}
	text, bad = call("jobs", map[string]any{}, "mcs_transport_b", "host-native-session")
	if bad || extractHeaderToken(text, "worker=") != native {
		t.Fatal(text)
	}
	count(3)
}
