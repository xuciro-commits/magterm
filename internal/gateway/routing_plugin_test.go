package gateway

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"magterm/internal/engine"
	_ "magterm/plugins/all"
)

func TestRoutingPluginRealCalls(t *testing.T) {
	s, err := engine.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if _, err = s.AddWorkspace(engine.Admin, engine.Workspace{Name: "demo", Root: t.TempDir(), Shell: true}); err != nil {
		t.Fatal(err)
	}
	token, err := s.AdminToken()
	if err != nil {
		t.Fatal(err)
	}
	clientToken, err := s.NewClientWithGrants(engine.Admin, "agent-a", "demo", engine.DefaultClientGrants())
	if err != nil {
		t.Fatal(err)
	}
	p, err := s.Auth(clientToken, token)
	if err != nil {
		t.Fatal(err)
	}
	d := Local(s, p)
	if _, err = d(context.Background(), "exec", json.RawMessage(`{"workspace":"demo","command":"printf qr-sensitive-value","wait_ms":2000}`)); err != nil {
		t.Fatal(err)
	}
	if _, err = d(context.Background(), "exec", json.RawMessage(`{"node":"unapproved","command":"printf never"}`)); err == nil {
		t.Fatal("denied node unexpectedly allowed")
	}
	h := Server{Store: s, AdminToken: token}.Handler()
	get := func(path, auth string) (int, string) {
		r := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:18780"+path, nil)
		if auth != "" {
			r.Header.Set("Authorization", "Bearer "+auth)
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w.Code, w.Body.String()
	}
	if code, _ := get("/api/v1/plugins/routing/trace", clientToken); code != 403 {
		t.Fatalf("client trace status %d", code)
	}
	if code, _ := get("/api/v1/plugins/routing/trace", ""); code != 401 {
		t.Fatalf("unauth status %d", code)
	}
	if code, b := get("/api/v1/plugins", token); code != 200 || !strings.Contains(b, `"id":"routing"`) {
		t.Fatalf("manifest %d %s", code, b)
	}
	if code, b := get("/plugins/routing/client.js", ""); code != 200 || !strings.Contains(b, "magterm.plugin") {
		t.Fatalf("assets %d", code)
	}
	code, body := get("/api/v1/plugins/routing/trace", token)
	if code != 200 {
		t.Fatal(code, body)
	}
	if strings.Contains(body, "qr-sensitive-value") || strings.Contains(body, "printf") {
		t.Fatal("trace leaked command")
	}
	var rows []engine.RouteCall
	if err = json.Unmarshal([]byte(body), &rows); err != nil {
		t.Fatal(err)
	}
	if len(rows) != 2 || rows[0].Actor != "agent-a" || !rows[0].Routed || rows[0].Phase != "returned" || rows[1].Routed || rows[1].Phase != "failed" {
		t.Fatalf("bad traces: %+v", rows)
	}
}
