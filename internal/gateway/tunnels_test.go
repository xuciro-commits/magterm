package gateway

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"quickrun/internal/engine"
	"quickrun/internal/tunnel"
)

type fakeTunnelDriver struct {
	starts, stops int
	running       bool
}

func (f *fakeTunnelDriver) Available() bool             { return true }
func (f *fakeTunnelDriver) Start(t engine.Tunnel) error { f.starts++; f.running = true; return nil }
func (f *fakeTunnelDriver) Stop(t engine.Tunnel) error  { f.stops++; f.running = false; return nil }
func (f *fakeTunnelDriver) Status(t engine.Tunnel) tunnel.Status {
	if f.running {
		return tunnel.Status{State: "ready", Healthy: true, Ready: true}
	}
	return tunnel.Status{State: "stopped"}
}

func TestChatGPTIntegrationLifecycle(t *testing.T) {
	s, e := engine.Open(t.TempDir())
	if e != nil {
		t.Fatal(e)
	}
	defer s.Close()
	admin, e := s.AdminToken()
	if e != nil {
		t.Fatal(e)
	}
	for _, n := range []string{"one", "two"} {
		if _, e = s.AddWorkspace(engine.Admin, engine.Workspace{Name: n, Root: t.TempDir(), Programs: []string{"printf"}}); e != nil {
			t.Fatal(e)
		}
	}
	ordinary, e := s.NewClient(engine.Admin, "ordinary", "one")
	if e != nil {
		t.Fatal(e)
	}
	d := &fakeTunnelDriver{}
	m := &tunnel.Manager{Store: s, Driver: d}
	h := Server{Store: s, AdminToken: admin, Tunnels: m}.Handler()
	call := func(method, path, token string, body any, want int) []byte {
		b, _ := json.Marshal(body)
		r := httptest.NewRequest(method, "http://127.0.0.1:18780"+path, strings.NewReader(string(b)))
		r.Header.Set("Authorization", "Bearer "+token)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != want {
			t.Fatalf("%s %s: %d != %d", method, path, w.Code, want)
		}
		return w.Body.Bytes()
	}
	const path = "/api/v1/integrations/chatgpt"
	const key = "fake-runtime-key-for-local-test"
	req := engine.TunnelCreate{Name: "chatgpt-test", Workspace: "one", TunnelID: "tunnel_test_0123456789abcdef0123456789abcdef", RuntimeKey: key}
	call("POST", path, ordinary, req, http.StatusForbidden)
	call("GET", path, ordinary, nil, http.StatusForbidden)
	raw := call("POST", path, admin, req, 200)
	if strings.Contains(string(raw), key) || strings.Contains(string(raw), "qr_") {
		t.Fatal("credentials leaked")
	}
	var v tunnel.View
	if e = json.Unmarshal(raw, &v); e != nil || !v.Ready || d.starts != 1 {
		t.Fatal("not ready", e)
	}
	dir := s.TunnelDir(req.Name)
	for _, f := range []string{"runtime.key", "mcp.token"} {
		st, e := os.Stat(filepath.Join(dir, f))
		if e != nil || st.Mode().Perm() != 0600 {
			t.Fatal(f, e)
		}
	}
	local, e := os.ReadFile(filepath.Join(dir, "mcp.token"))
	if e != nil {
		t.Fatal(e)
	}
	token := strings.TrimSpace(string(local))
	p, e := s.Auth(token, admin)
	if e != nil || p.Admin || p.Workspace != "one" {
		t.Fatal("not scoped", e)
	}
	if _, e = s.Workspace(p, "two"); e == nil {
		t.Fatal("cross workspace access")
	}
	call("POST", path, admin, req, 400)
	dup := req
	dup.Name = "duplicate"
	call("POST", path, admin, dup, 400)
	if _, e = s.Tunnel(engine.Admin, "duplicate"); e == nil {
		t.Fatal("duplicate partially persisted")
	}
	raw = call("GET", path, admin, nil, 200)
	if strings.Contains(string(raw), key) || strings.Contains(string(raw), token) {
		t.Fatal("secret list leak")
	}
	call("POST", path+"/"+req.Name+"/rotate", ordinary, map[string]string{"runtime_key": "new-test-runtime-key"}, 403)
	call("POST", path+"/"+req.Name+"/rotate", admin, map[string]string{"runtime_key": "new-test-runtime-key"}, 200)
	rotated, e := os.ReadFile(filepath.Join(dir, "runtime.key"))
	if e != nil || strings.TrimSpace(string(rotated)) != "new-test-runtime-key" {
		t.Fatal("rotation failed", e)
	}
	call("POST", path+"/"+req.Name+"/stop", admin, nil, 200)
	if d.running || d.stops != 2 {
		t.Fatal("not stopped")
	}
	m.Reconcile()
	if d.running {
		t.Fatal("disabled tunnel restarted")
	}
	call("POST", path+"/"+req.Name+"/start", admin, nil, 200)
	if !d.running {
		t.Fatal("not restarted")
	}
	call("POST", "/api/v1/clients/"+req.Name+"/revoke", admin, nil, 200)
	if d.running {
		t.Fatal("revoked transport still running")
	}
	if _, e = s.Auth(token, admin); e == nil {
		t.Fatal("revoked token still works")
	}
	for _, f := range []string{"runtime.key", "mcp.token"} {
		if _, e = os.Stat(filepath.Join(dir, f)); !os.IsNotExist(e) {
			t.Fatal("credential not removed", f, e)
		}
	}
	call("POST", path+"/"+req.Name+"/start", admin, nil, 400)
	call("DELETE", "/api/v1/clients/"+req.Name, admin, nil, 200)
	if _, e = s.Tunnel(engine.Admin, req.Name); e == nil {
		t.Fatal("deleted tunnel still present")
	}
	if list, e := s.Clients(engine.Admin); e != nil || len(list) != 1 {
		t.Fatal("deleted client still listed", list, e)
	}
}
