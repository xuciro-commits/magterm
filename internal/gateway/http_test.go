package gateway

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"quickrun/internal/engine"
)

func TestHTTPBoundary(t *testing.T) {
	s, e := engine.Open(t.TempDir())
	if e != nil {
		t.Fatal(e)
	}
	defer s.Close()
	token, e := s.AdminToken()
	if e != nil {
		t.Fatal(e)
	}
	h := Server{Store: s, AdminToken: token}.Handler()
	cases := []struct {
		method, path, host, origin, key, body string
		want                                  int
	}{
		{"GET", "/healthz", "127.0.0.1:18780", "", "", "", 200},
		{"GET", "/api/v1/jobs", "127.0.0.1:18780", "", "", "", 401},
		{"GET", "/api/v1/jobs", "evil.example", "", "", "", 403},
		{"GET", "/api/v1/jobs", "127.0.0.1:18780", "https://evil.example", token, "", 403},
		{"GET", "/api/v1/jobs", "127.0.0.1:18780", "", token, "", 200},
		{"POST", "/api/v1/jobs", "127.0.0.1:18780", "", token, `{"workspace":"missing","argv":["printf"]}`, 404},
		{"POST", "/api/v1/workspaces", "127.0.0.1:18780", "", token, `{"name":"x","root":"/","shell":true}`, 400},
	}
	for _, c := range cases {
		r := httptest.NewRequest(c.method, "http://"+c.host+c.path, strings.NewReader(c.body))
		r.Host = c.host
		if c.origin != "" {
			r.Header.Set("Origin", c.origin)
		}
		if c.key != "" {
			r.Header.Set("Authorization", "Bearer "+c.key)
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != c.want {
			t.Fatalf("%s %s: got %d want %d: %s", c.method, c.path, w.Code, c.want, w.Body.String())
		}
	}
	r := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:18780/", nil)
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if w.Code != 200 || !strings.Contains(w.Body.String(), "QuickRun") {
		t.Fatal("embedded UI unavailable")
	}
}
