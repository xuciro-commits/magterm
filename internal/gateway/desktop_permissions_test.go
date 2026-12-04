package gateway

import (
	"magterm/internal/engine"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestDesktopPermissionOpenBoundary(t *testing.T) {
	s, _ := openCollabTestEnv(t)
	admin, e := s.AdminToken()
	if e != nil {
		t.Fatal(e)
	}
	tok, e := s.NewClientWithGrants(engine.Admin, "permission-test", "main", engine.DefaultClientGrants())
	if e != nil {
		t.Fatal(e)
	}
	h := Server{Store: s, AdminToken: admin}.Handler()
	for _, tc := range []struct {
		key, body string
		want      int
	}{
		{tok, `{"item":"accessibility"}`, http.StatusForbidden},
		{admin, `{"item":"https://example.invalid"}`, http.StatusBadRequest},
		{admin, `{"item":"full_disk_access","url":"https://example.invalid"}`, http.StatusBadRequest},
	} {
		req := httptest.NewRequest("POST", "http://127.0.0.1:18780/api/v1/desktop/permissions/open", strings.NewReader(tc.body))
		req.Header.Set("Authorization", "Bearer "+tc.key)
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		if w.Code != tc.want {
			t.Fatalf("got %d want %d: %s", w.Code, tc.want, w.Body.String())
		}
	}
}
