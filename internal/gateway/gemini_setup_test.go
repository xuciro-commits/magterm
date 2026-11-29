package gateway

import (
	"context"
	"database/sql"
	"net/http/httptest"
	"path/filepath"
	"quickrun/internal/engine"
	"strings"
	"testing"
)

func TestGeminiConfigReadOnly(t *testing.T) {
	p := filepath.Join(t.TempDir(), "fixture.store")
	db, e := sql.Open("sqlite", p)
	if e != nil {
		t.Fatal(e)
	}
	if _, e = db.Exec("CREATE TABLE ZPERSISTENTCUSTOMLOCALMCPSERVER (ZCOMMAND TEXT, ZSANDBOXCONFIGDATA BLOB); INSERT INTO ZPERSISTENTCUSTOMLOCALMCPSERVER VALUES ('quickrun mcp --client example', X'01'), ('other', X'02')"); e != nil {
		t.Fatal(e)
	}
	db.Close()
	a := inspectGeminiConfig(context.Background(), p, []string{"quickrun mcp --client example", "alternate"})
	if a.State != "saved" || a.Count != 1 {
		t.Fatal(a)
	}
	b := inspectGeminiConfig(context.Background(), p, []string{"not present", "also absent"})
	if b.State != "not_found" {
		t.Fatal(b)
	}
	db, e = sql.Open("sqlite", p)
	if e != nil {
		t.Fatal(e)
	}
	defer db.Close()
	var n int
	if e = db.QueryRow("SELECT count(*) FROM ZPERSISTENTCUSTOMLOCALMCPSERVER").Scan(&n); e != nil || n != 2 {
		t.Fatal(n, e)
	}
}
func TestGeminiSetupAdminBoundary(t *testing.T) {
	s, e := engine.Open(t.TempDir())
	if e != nil {
		t.Fatal(e)
	}
	defer s.Close()
	token, e := s.AdminToken()
	if e != nil {
		t.Fatal(e)
	}
	_, e = s.AddWorkspace(engine.Admin, engine.Workspace{Name: "fixture", Root: t.TempDir(), Programs: []string{"printf"}})
	if e != nil {
		t.Fatal(e)
	}
	_, e = s.CreateLocalClient(engine.Admin, "gemini-fixture", "fixture", "gemini")
	if e != nil {
		t.Fatal(e)
	}
	scoped, e := engine.ReadLocalToken(s.Dir, "gemini-fixture")
	if e != nil {
		t.Fatal(e)
	}
	h := Server{Store: s, AdminToken: token}.Handler()
	for _, c := range []struct {
		method, suffix, key string
		want                int
	}{
		{"GET", "gemini-config", scoped, 403}, {"POST", "open-gemini", scoped, 403},
		{"GET", "gemini-config", token, 200},
	} {
		r := httptest.NewRequest(c.method, "http://127.0.0.1:18780/api/v1/integrations/local/gemini-fixture/"+c.suffix, strings.NewReader(""))
		r.Header.Set("Authorization", "Bearer "+c.key)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != c.want {
			t.Fatal(c, w.Code, w.Body.String())
		}
	}
}
