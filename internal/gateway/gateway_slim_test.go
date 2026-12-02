package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"magterm/internal/engine"
)

func TestPinnedRemoteDoesNotSubstituteChangedDevice(t *testing.T) {
	s, e := engine.Open(t.TempDir())
	if e != nil {
		t.Fatal(e)
	}
	defer s.Close()
	var calls atomic.Int32
	endpoint := func() *httptest.Server {
		return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { calls.Add(1); write(w, 200, ToolReply{Text: "ok"}) }))
	}
	a, b := endpoint(), endpoint()
	defer a.Close()
	defer b.Close()
	n, e := s.AddNode(engine.Admin, engine.NodeCreate{Name: "fixture", Mode: "direct", URL: a.URL, Token: "fixture-token"})
	if e != nil {
		t.Fatal(e)
	}
	fresh, e := s.UpdateNode(engine.Admin, n.Name, engine.NodeCreate{Mode: "direct", URL: b.URL, Token: "fixture-token"})
	if e != nil {
		t.Fatal(e)
	}
	if _, e = pinnedRemote(s, n, time.Second); !errors.Is(e, engine.ErrDenied) {
		t.Fatalf("old endpoint accepted: %v", e)
	}
	r, e := pinnedRemote(s, fresh, time.Second)
	if e != nil {
		t.Fatal(e)
	}
	if _, e = r.Dispatch(context.Background(), "jobs", json.RawMessage("{}")); e != nil {
		t.Fatal(e)
	}
	if calls.Load() != 1 {
		t.Fatalf("unexpected endpoint calls: %d", calls.Load())
	}
}
func TestRoutedRESTScopeIsNotOwner(t *testing.T) {
	s, e := engine.Open(t.TempDir())
	if e != nil {
		t.Fatal(e)
	}
	defer s.Close()
	var forwarded atomic.Int32
	rem := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		forwarded.Add(1)
		write(w, 200, map[string]any{"ok": true})
	}))
	defer rem.Close()
	// Direct fixture configured as a gateway through its existing role tag.
	n, e := s.AddNode(engine.Admin, engine.NodeCreate{Name: "gw", Mode: "direct", URL: rem.URL, Token: "fixture-token", Tags: []string{"role:gateway"}})
	if e != nil {
		t.Fatal(e)
	}
	if !n.IsGateway() {
		t.Fatal("fixture not a gateway")
	}
	if _, e = s.AddWorkspace(engine.Admin, engine.Workspace{Name: "fixture", Root: t.TempDir()}); e != nil {
		t.Fatal(e)
	}
	tok, e := s.NewClientWithGrants(engine.Admin, "scoped", "fixture", engine.ClientGrants{AllowedNodes: []string{"gw/child"}})
	if e != nil {
		t.Fatal(e)
	}
	admin, _ := s.AdminToken()
	h := Server{Store: s, AdminToken: admin}.Handler()
	for _, tc := range []struct {
		method, path, token string
		want                int
	}{
		{"GET", "/api/v1/sessions?node=gw/child", tok, 403},
		{"POST", "/api/v1/sessions?node=gw/child", tok, 403},
		{"POST", "/api/v1/jobs?node=gw/child", tok, 403},
		{"GET", "/api/v1/runtime?node=gw/child", tok, 200},
		{"GET", "/api/v1/sessions?node=gw/child", admin, 200},
	} {
		req := httptest.NewRequest(tc.method, "http://127.0.0.1"+tc.path, strings.NewReader("{}"))
		req.Header.Set("Authorization", "Bearer "+tc.token)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		if w.Code != tc.want {
			t.Fatalf("%s %s: got %d want %d: %s", tc.method, tc.path, w.Code, tc.want, w.Body.String())
		}
	}
	if forwarded.Load() != 2 {
		t.Fatalf("expected only allowed metadata and owner request; forwarded=%d", forwarded.Load())
	}
}
func TestGlassLeaseAuthorityIsStoreLocal(t *testing.T) {
	a, e := engine.Open(t.TempDir())
	if e != nil {
		t.Fatal(e)
	}
	defer a.Close()
	b, e := engine.Open(t.TempDir())
	if e != nil {
		t.Fatal(e)
	}
	defer b.Close()
	l := GlassTakeoverLease{JobID: "fixture", Node: "local", URL: "https://fixture.invalid/", Anywhere: true}
	if e = persistGlassLease(a, l); e != nil {
		t.Fatal(e)
	}
	if got, ok := GetGlassLeaseForJob(l.JobID, a); !ok || got.URL != l.URL {
		t.Fatal("missing authoritative record")
	}
	if _, ok := GetGlassLeaseForJob(l.JobID, b); ok {
		t.Fatal("cross-store lease leaked")
	}
	if e = persistGlassLease(a, l); e == nil {
		t.Fatal("duplicate record silently replaced")
	}
	if _, e = a.DB.Exec("DELETE FROM glass_leases WHERE job_id=?", l.JobID); e != nil {
		t.Fatal(e)
	}
	if _, ok := GetGlassLeaseForJob(l.JobID, a); ok {
		t.Fatal("deleted record resurrected")
	}
}
