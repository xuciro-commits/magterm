package engine

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"
)

func TestMCPHistorySafeRollback(t *testing.T) {
	s, e := Open(t.TempDir())
	if e != nil {
		t.Fatal(e)
	}
	defer s.Close()
	if _, e = s.AddWorkspace(Admin, Workspace{Name: "test", Root: t.TempDir(), Shell: true}); e != nil {
		t.Fatal(e)
	}
	if _, e = s.NewClient(Admin, "agent", "test"); e != nil {
		t.Fatal(e)
	}
	cfg, e := s.AddMCPServer(Admin, MCPServer{Name: "old", Command: "/usr/bin/true", Args: []string{"fixture-secret-arg"}, Env: map[string]string{"TOKEN": "fixture-secret-env"}})
	if e != nil {
		t.Fatal(e)
	}
	if e = s.SetCapabilityBinding(Admin, cfg.ID, "local", true); e != nil {
		t.Fatal(e)
	}
	if e = s.SetCapabilityGrant(Admin, "agent", cfg.ID, "local", true); e != nil {
		t.Fatal(e)
	}
	edit := MCPServerEdit{Revision: 1, Name: "new", Command: "/usr/bin/true", RemoveEnv: []string{"TOKEN"}}
	if _, e = s.EditMCPServer(Admin, cfg.ID, edit); e == nil {
		t.Fatal("edited enabled")
	}
	if e = s.SetCapabilityBinding(Admin, cfg.ID, "local", false); e != nil {
		t.Fatal(e)
	}
	if _, e = s.EditMCPServer(Admin, cfg.ID, edit); e != nil {
		t.Fatal(e)
	}
	h, e := s.MCPHistory(Admin, cfg.ID)
	if e != nil || len(h) != 1 || h[0].ArgCount != 1 || len(h[0].EnvKeys) != 1 {
		t.Fatal(h, e)
	}
	raw, _ := json.Marshal(h)
	if strings.Contains(string(raw), "fixture-secret") {
		t.Fatal("secret retained")
	}
	var stored string
	if e = s.DB.QueryRow("SELECT snapshot FROM mcp_history WHERE server_id=?", cfg.ID).Scan(&stored); e != nil || strings.Contains(stored, "fixture-secret") {
		t.Fatal("raw history retained values", e)
	}
	if _, e = s.MCPHistory(Principal{Name: "agent"}, cfg.ID); !errors.Is(e, ErrDenied) {
		t.Fatal(e)
	}
	rb := MCPRollback{Revision: 2, Target: 1}
	if e = s.RollbackMCP(Admin, cfg.ID, rb); e == nil {
		t.Fatal("missing values accepted")
	}
	rb.Args = []string{"fresh-argument"}
	rb.Env = map[string]string{"TOKEN": "fresh-env"}
	if e = s.RollbackMCP(Principal{Name: "agent"}, cfg.ID, rb); !errors.Is(e, ErrDenied) {
		t.Fatal(e)
	}
	if e = s.RollbackMCP(Admin, cfg.ID, rb); e != nil {
		t.Fatal(e)
	}
	current, e := s.MCPServer(cfg.ID)
	if e != nil || current.Revision != 3 || current.Name != "old" || current.Enabled || current.Env["TOKEN"] != "fresh-env" || current.Args[0] != "fresh-argument" {
		t.Fatal(current, e)
	}
	if s.CapabilityGrant("agent", cfg.ID, "local") {
		t.Fatal("grant restored")
	}
	if e = s.RollbackMCP(Admin, cfg.ID, rb); e == nil {
		t.Fatal("stale revision accepted")
	}
	for r := int64(3); r <= 8; r++ {
		if _, e = s.EditMCPServer(Admin, cfg.ID, MCPServerEdit{Revision: r, Name: "next", Command: "/usr/bin/true", RemoveEnv: []string{"TOKEN"}}); e != nil {
			t.Fatal(e)
		}
	}
	h, e = s.MCPHistory(Admin, cfg.ID)
	if e != nil || len(h) != 5 || h[0].Revision != 8 || h[4].Revision != 4 {
		t.Fatal(h, e)
	}
	if e = s.DeleteMCPServer(Admin, cfg.ID); e != nil {
		t.Fatal(e)
	}
	h, e = s.MCPHistory(Admin, cfg.ID)
	if e != nil || len(h) != 0 {
		t.Fatal(h, e)
	}
}
func TestMCPHistoryNeverRestoresAuthentication(t *testing.T) {
	s, e := Open(t.TempDir())
	if e != nil {
		t.Fatal(e)
	}
	defer s.Close()
	cfg, e := s.AddMCPServer(Admin, MCPServer{Name: "http", Transport: "http", Endpoint: "https://example.invalid/private-fixture-path?token=fixture-query", Bearer: "fixture-old-bearer"})
	if e != nil {
		t.Fatal(e)
	}
	edit := MCPServerEdit{Revision: 1, Name: "http", Endpoint: "https://example.invalid/new"}
	if _, e = s.EditMCPServer(Admin, cfg.ID, edit); e == nil {
		t.Fatal("implicit bearer forwarded to changed endpoint")
	}
	empty := ""
	edit.Bearer = &empty
	if _, e = s.EditMCPServer(Admin, cfg.ID, edit); e != nil {
		t.Fatal(e)
	}
	if e = s.ConfigureMCPOAuth(Admin, MCPOAuth{ID: cfg.ID, Revision: 2, Resource: edit.Endpoint, Issuer: "https://example.invalid", ClientID: "fixture-client", StateHash: "fixture-state", Verifier: "fixture-verifier", Deadline: time.Now().Unix() + 60}); e != nil {
		t.Fatal(e)
	}
	rb := MCPRollback{Revision: 3, Target: 1, Endpoint: "https://example.invalid/reentered"}
	if e = s.RollbackMCP(Admin, cfg.ID, rb); e == nil {
		t.Fatal("rollback while OAuth configured")
	}
	if e = s.DisconnectMCPOAuth(Admin, cfg.ID, 3); e != nil {
		t.Fatal(e)
	}
	rb.Revision = 4
	rb.Endpoint = "https://other.invalid/reentered"
	if e = s.RollbackMCP(Admin, cfg.ID, rb); e == nil {
		t.Fatal("different origin accepted")
	}
	rb.Endpoint = "https://example.invalid/reentered"
	if e = s.RollbackMCP(Admin, cfg.ID, rb); e != nil {
		t.Fatal(e)
	}
	current, e := s.MCPServer(cfg.ID)
	if e != nil || current.Revision != 5 || current.Bearer != "" || current.Enabled || current.Endpoint != rb.Endpoint {
		t.Fatal(current, e)
	}
	if _, e = s.MCPOAuth(cfg.ID); !errors.Is(e, ErrNotFound) {
		t.Fatal("OAuth resurrected", e)
	}
	h, e := s.MCPHistory(Admin, cfg.ID)
	if e != nil || len(h) != 4 || !h[3].HadAuthentication || !h[1].HadAuthentication {
		t.Fatal(h, e)
	}
	raw, _ := json.Marshal(h)
	for _, secret := range []string{"fixture-old-bearer", "fixture-query", "private-fixture-path", "fixture-client", "fixture-state", "fixture-verifier"} {
		if strings.Contains(string(raw), secret) {
			t.Fatal("history retained secret")
		}
	}
}
