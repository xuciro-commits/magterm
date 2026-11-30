package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"magterm/internal/engine"
	"magterm/internal/testfixture"
)

func TestResourceDiscoveryImportLifecycle(t *testing.T) {
	home := t.TempDir()
	dir := t.TempDir()
	s, e := engine.Open(dir)
	if e != nil {
		t.Fatal(e)
	}
	defer s.Close()
	writeFixture(t, filepath.Join(home, ".claude.json"), `{"mcpServers":{"example":{"command":"/usr/bin/true","args":[]},"secret":{"command":"/usr/bin/true","env":{"TOKEN":"${PRIVATE_FIXTURE}"}},"magterm":{"command":"/usr/bin/true"}}}`)
	skill := filepath.Join(home, ".claude", "skills", "sample")
	writeFixture(t, filepath.Join(skill, "SKILL.md"), "---\nname: sample\ndescription: A sample skill\n---\nhello\n")
	writeFixture(t, filepath.Join(skill, "guide.txt"), "guide")
	_, e = s.AddWorkspace(engine.Admin, engine.Workspace{Name: "fixture", Root: home, Shell: true})
	if e != nil {
		t.Fatal(e)
	}
	tok, e := s.NewClient(engine.Admin, "agent", "fixture")
	if e != nil {
		t.Fatal(e)
	}
	admin, _ := s.AdminToken()
	srv := Server{Store: s, AdminToken: admin, WiringHomeOverride: home}
	h := srv.Handler()
	call := func(token, path string, v any) (int, []byte) {
		t.Helper()
		b, _ := json.Marshal(v)
		req := httptest.NewRequest("POST", "http://localhost/api/v1/resources/"+path, bytes.NewReader(b))
		req.Header.Set("Authorization", "Bearer "+token)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		return w.Code, w.Body.Bytes()
	}
	scope := resourceScope{Scope: "claude", Node: "local"}
	if code, _ := call(tok, "discover", scope); code != http.StatusForbidden {
		t.Fatal(code)
	}
	code, raw := call(admin, "discover", scope)
	if code != 200 || bytes.Contains(raw, []byte("PRIVATE_FIXTURE")) {
		t.Fatal(code, string(raw))
	}
	var v discoveryResult
	if e = json.Unmarshal(raw, &v); e != nil {
		t.Fatal(e)
	}
	if len(v.Candidates) != 4 {
		t.Fatal(string(raw))
	}
	var selected []selectedResource
	for _, c := range v.Candidates {
		if c.State == "ready" {
			selected = append(selected, selectedResource{Key: c.Origin.Key, Digest: c.Origin.Digest})
		} else if c.State != "blocked" {
			t.Fatal(c)
		}
	}
	if len(selected) != 2 {
		t.Fatal(selected)
	}
	payload := struct {
		resourceScope
		Selected []selectedResource `json:"selected"`
	}{scope, selected}
	if code, _ = call(tok, "import", payload); code != 403 {
		t.Fatal(code)
	}
	if code, raw = call(admin, "import", payload); code != 200 || strings.Count(string(raw), `"state":"imported"`) != 2 {
		t.Fatal(code, string(raw))
	}
	mcps, e := s.MCPServers(engine.Admin)
	if e != nil || len(mcps) != 1 || mcps[0].Enabled || mcps[0].Source == nil || len(mcps[0].Agents) != 0 {
		t.Fatal(mcps, e)
	}
	skills, e := s.SkillViews(engine.Admin)
	if e != nil {
		t.Fatal(e)
	}
	found := false
	for _, x := range skills {
		if !x.Builtin {
			found = true
			if x.Enabled || x.Source == nil || len(x.Agents) != 0 {
				t.Fatal(x)
			}
		}
	}
	if !found {
		t.Fatal("missing imported skill")
	}
	if code, raw = call(admin, "import", payload); code != 200 || strings.Count(string(raw), `"state":"already_imported"`) != 2 {
		t.Fatal(code, string(raw))
	}
	writeFixture(t, filepath.Join(skill, "guide.txt"), "changed")
	code, raw = call(admin, "discover", scope)
	if code != 200 || !bytes.Contains(raw, []byte(`"state":"changed"`)) {
		t.Fatal(code, string(raw))
	}
	if code, raw = call(admin, "import", payload); code != 200 || !bytes.Contains(raw, []byte(`"state":"rejected"`)) {
		t.Fatal(code, string(raw))
	}
	// Both kinds update in-place only with a fresh preview and explicit intent.
	writeFixture(t, filepath.Join(home, ".claude.json"), `{"mcpServers":{"example":{"command":"/usr/bin/true","args":["new"],"env":{"VALUE":"fresh"}}}}`)
	code, raw = call(admin, "discover", scope)
	if code != 200 {
		t.Fatal(code)
	}
	if e = json.Unmarshal(raw, &v); e != nil {
		t.Fatal(e)
	}
	updates := []selectedResource{}
	for _, c := range v.Candidates {
		if c.State == "changed" && c.CanUpdate {
			updates = append(updates, selectedResource{Key: c.Origin.Key, Digest: c.Origin.Digest, Revision: c.Revision, Update: true})
		}
	}
	if len(updates) != 2 {
		t.Fatal("missing update candidates", string(raw))
	}
	payload.Selected = updates
	if code, raw = call(admin, "import", payload); code != 200 || strings.Count(string(raw), `"state":"updated"`) != 2 {
		t.Fatal(code, string(raw))
	}
	if code, raw = call(admin, "import", payload); code != 200 || strings.Count(string(raw), `"state":"rejected"`) != 2 {
		t.Fatal("stale update accepted", code, string(raw))
	}
	cfg, e := s.MCPServer(mcps[0].ID)
	if e != nil || cfg.Revision != 2 || cfg.Enabled || cfg.Env["VALUE"] != "fresh" || len(cfg.Args) != 1 {
		t.Fatal("configuration not replaced", e)
	}
	views, e := s.SkillViews(engine.Admin)
	if e != nil {
		t.Fatal(e)
	}
	for _, x := range views {
		if !x.Builtin {
			if x.Revision != 2 || x.Enabled || len(x.Agents) != 0 {
				t.Fatal(x)
			}
			history, e := s.SkillHistory(engine.Admin, x.ID)
			if e != nil || len(history) != 1 || history[0].Revision != 1 {
				t.Fatal(history, e)
			}
			if e = s.RollbackSkill(engine.Admin, x.ID, 2, 1); e != nil {
				t.Fatal(e)
			}
		}
	}
	// Old source digest after rollback is deliberately different from source now.
	code, raw = call(admin, "discover", scope)
	if code != 200 || !bytes.Contains(raw, []byte(`"state":"changed"`)) {
		t.Fatal(code, string(raw))
	}
	if _, e = os.Stat(filepath.Join(skill, "guide.txt")); e != nil {
		t.Fatal(e)
	}
}
func TestResourceDiscoveryProjectAndScope(t *testing.T) {
	home := t.TempDir()
	project := t.TempDir()
	s, e := engine.Open(t.TempDir())
	if e != nil {
		t.Fatal(e)
	}
	defer s.Close()
	writeFixture(t, filepath.Join(project, ".mcp.json"), `{"mcpServers":{"remote":{"url":"https://example.com/mcp"},"relative":{"command":"./server"}}}`)
	writeFixture(t, filepath.Join(project, ".agents", "skills", "demo", "SKILL.md"), "---\nname: demo\ndescription: Demo\n---\nbody\n")
	_, e = s.AddWorkspace(engine.Admin, engine.Workspace{Name: "project", Root: project, Shell: true})
	if e != nil {
		t.Fatal(e)
	}
	srv := Server{Store: s, WiringHomeOverride: home}
	v, e := scanResources(context.Background(), srv, resourceScope{Scope: "project", Node: "local", Workspace: "project"})
	if e != nil {
		t.Fatal(e)
	}
	states := map[string]string{}
	for _, c := range v.Candidates {
		states[c.Name] = c.State
	}
	if states["relative"] != "blocked" || states["remote"] != "ready" || states["demo"] != "ready" {
		t.Fatal(states)
	}
	if _, e = scanResources(context.Background(), srv, resourceScope{Scope: "project", Workspace: "../../"}); e == nil {
		t.Fatal("arbitrary scope accepted")
	}
	if _, e = scanResources(context.Background(), srv, resourceScope{Scope: "unknown"}); e == nil {
		t.Fatal("unknown scope accepted")
	}
	// Root traversal is prevented even when a configured directory links outside.
	writeFixture(t, filepath.Join(home, "outside", "SKILL.md"), "outside")
	if e = os.Symlink(filepath.Join(home, "outside"), filepath.Join(project, "skills")); e != nil {
		t.Fatal(e)
	}
	r, e := os.OpenRoot(project)
	if e != nil {
		t.Fatal(e)
	}
	defer r.Close()
	if _, e = (localResourceFS{root: r}).Read("skills/SKILL.md", 1024); e == nil {
		t.Fatal("escaped root")
	}
}
func TestResourceDiscoveryCodexSubset(t *testing.T) {
	servers, e := parseCodexServers([]byte("[mcp_servers.a]\ncommand = \"/usr/bin/true\"\nargs = [\"--stdio\"]\n[mcp_servers.b]\ncommand = \"/usr/bin/true\"\n[mcp_servers.b.env]\nTOKEN = \"secret\"\n"))
	if e != nil {
		t.Fatal(e)
	}
	if c := mcpCandidate(resourceScope{Scope: "codex"}, "local", "config.toml", "a", servers["a"], false); c.State != "ready" {
		t.Fatal(c)
	}
	if c := mcpCandidate(resourceScope{Scope: "codex"}, "local", "config.toml", "b", servers["b"], false); c.State != "ready" || c.mcp.Env["TOKEN"] != "secret" {
		t.Fatal("environment not migrated")
	}
}

func TestResourceDiscoveryRealSSH(t *testing.T) {
	port, key, cfg, project := testfixture.StartEphemeralSSHD(t)
	writeFixture(t, filepath.Join(project, ".mcp.json"), `{"mcpServers":{"remote-config":{"command":"/usr/bin/true"}}}`)
	writeFixture(t, filepath.Join(project, "skills", "remote-skill", "SKILL.md"), "---\nname: remote-skill\ndescription: remote fixture\n---\nhello\n")
	writeFixture(t, filepath.Join(project, "skills", "remote-skill", "notes.txt"), "notes")
	s, e := engine.Open(t.TempDir())
	if e != nil {
		t.Fatal(e)
	}
	defer s.Close()
	n, e := s.AddNode(engine.Admin, engine.NodeCreate{Name: "discovery-ssh", Mode: "ssh", SSHTarget: "testbox", SSHPort: port, SSHIdentity: key, SSHConfig: cfg, DefaultCwd: project})
	if e != nil {
		t.Fatal(e)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	v, e := scanResources(ctx, Server{Store: s}, resourceScope{Scope: "project", Node: n.Name, Workspace: "remote"})
	if e != nil {
		t.Fatal(e)
	}
	var skill *resourceCandidate
	for i := range v.Candidates {
		c := &v.Candidates[i]
		if c.Name == "remote-skill" {
			skill = c
		}
		if c.Name == "remote-config" && (c.State != "ready" || c.mcp.Cwd != project) {
			t.Fatal(c)
		}
	}
	if skill == nil || skill.State != "ready" || len(skill.Files) != 2 || skill.Origin.Node != n.Name {
		t.Fatal(v)
	}
	id, e := s.ImportDiscoveredSkill(engine.Admin, *skill.skill, skill.Origin)
	if e != nil || id == "" {
		t.Fatal(id, e)
	}
	v, e = scanResources(ctx, Server{Store: s}, resourceScope{Scope: "project", Node: n.Name, Workspace: "remote"})
	if e != nil {
		t.Fatal(e)
	}
	for _, c := range v.Candidates {
		if c.Name == "remote-skill" && c.State == "imported" {
			return
		}
	}
	t.Fatal(v)
}

func TestResourceDiscoveryMigratesRuntimeConfig(t *testing.T) {
	project := t.TempDir()
	cwd := filepath.Join(project, "sub")
	if e := os.Mkdir(cwd, 0700); e != nil {
		t.Fatal(e)
	}
	cwd, _ = filepath.EvalSymlinks(cwd)
	bin, e := os.Executable()
	if e != nil {
		t.Fatal(e)
	}
	s, e := engine.Open(t.TempDir())
	if e != nil {
		t.Fatal(e)
	}
	defer s.Close()
	if _, e = s.AddWorkspace(engine.Admin, engine.Workspace{Name: "project", Root: project, Shell: true}); e != nil {
		t.Fatal(e)
	}
	cfg := map[string]any{"mcpServers": map[string]any{
		"project-config": map[string]any{"command": bin, "args": []string{"-test.run=^TestMCPConfigHelper$", "--", "mcp-config-fixture"}, "cwd": "sub", "env": map[string]string{"MAGTERM_FIXTURE": "migration-secret"}},
		"escaped":        map[string]any{"command": bin, "cwd": project + "/../outside"},
	}}
	raw, _ := json.Marshal(cfg)
	writeFixture(t, filepath.Join(project, ".mcp.json"), string(raw))
	srv := Server{Store: s}
	v, e := scanResources(context.Background(), srv, resourceScope{Scope: "project", Node: "local", Workspace: "project"})
	if e != nil {
		t.Fatal(e)
	}
	var target *resourceCandidate
	for i := range v.Candidates {
		c := &v.Candidates[i]
		if c.Name == "project-config" {
			target = c
		}
		if c.Name == "escaped" && c.State != "blocked" {
			t.Fatal("escaped directory")
		}
	}
	if target == nil || target.State != "ready" {
		t.Fatal("configuration not discovered")
	}
	preview, _ := json.Marshal(v)
	if bytes.Contains(preview, []byte("migration-secret")) {
		t.Fatal("secret exposed in preview")
	}
	imported, e := s.ImportDiscoveredMCP(engine.Admin, *target.mcp, target.Origin)
	if e != nil || imported.Enabled || imported.Env != nil {
		t.Fatal("unsafe import", e)
	}
	if e = s.SetCapabilityBinding(engine.Admin, imported.ID, "local", true); e != nil {
		t.Fatal(e)
	}
	rep, e := invokeLibraryMCP(context.Background(), s, engine.Admin, "local", ExecArgs{Capability: imported.ID, Operation: "config"})
	if e != nil || rep.Text != cwd+"|migration-secret" {
		t.Fatal("runtime configuration not preserved", e)
	}
}
