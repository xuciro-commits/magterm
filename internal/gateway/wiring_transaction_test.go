package gateway

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"magterm/internal/engine"
)

func writeFixture(t *testing.T, path, data string) {
	t.Helper()
	if e := os.MkdirAll(filepath.Dir(path), 0700); e != nil {
		t.Fatal(e)
	}
	if e := os.WriteFile(path, []byte(data), 0600); e != nil {
		t.Fatal(e)
	}
}
func readFixture(t *testing.T, path string) string {
	t.Helper()
	b, e := os.ReadFile(path)
	if e != nil {
		t.Fatal(e)
	}
	return string(b)
}
func TestWiringJSONThreeWay(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(t.TempDir(), "config.json")
	writeFixture(t, path, `{"mcpServers":{"magterm":{"command":"original","args":["x"]},"other":{"command":"other"},"quickrun":{"command":"legacy"}},"large":9007199254740993}`)
	target := jsonTarget(path, "mcpServers")
	before, e := target.read()
	if e != nil {
		t.Fatal(e)
	}
	first := jsonDesired("/bin/magterm", []string{"mcp"})
	if e = applyWiring(dir, "one", target, first); e != nil {
		t.Fatal(e)
	}
	second := jsonDesired("/bin/magterm", []string{"mcp", "--client", "one"})
	if e = applyWiring(dir, "one", target, second); e != nil {
		t.Fatal(e)
	}
	if e = applyWiring(dir, "two", target, first); !errors.Is(e, errWiringConflict) {
		t.Fatal("other owner overwrite", e)
	}
	raw := readFixture(t, path)
	raw = strings.Replace(raw, `"command": "other"`, `"command": "updated"`, 1)
	writeFixture(t, path, raw)
	if out := restoreWiring(dir, "one", target); out.State != "restored" {
		t.Fatal(out)
	}
	cur, e := target.read()
	if e != nil || !sameEntry(cur, before) {
		t.Fatal(cur, e)
	}
	raw = readFixture(t, path)
	for _, want := range []string{"updated", "legacy", "9007199254740993"} {
		if !strings.Contains(raw, want) {
			t.Fatal("lost unrelated value", want, raw)
		}
	}
	if e = applyWiring(dir, "one", target, first); e != nil {
		t.Fatal(e)
	}
	modified := strings.Replace(readFixture(t, path), "/bin/magterm", "user-change", 1)
	writeFixture(t, path, modified)
	if out := restoreWiring(dir, "one", target); out.State != "conflict" {
		t.Fatal(out)
	}
	if readFixture(t, path) != modified {
		t.Fatal("overwrote user change")
	}
	if e = applyWiring(dir, "one", target, second); !errors.Is(e, errWiringConflict) {
		t.Fatal("rewire overwrote user change", e)
	}
}
func TestWiringCodexPreservesUnrelatedText(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(t.TempDir(), "config.toml")
	base := "model = \"example\"\n# user comment\n[mcp_servers.other]\ncommand = \"old\"\n"
	writeFixture(t, path, base)
	target := codexTarget(path)
	desired := codexDesired("/bin/magterm", []string{"mcp"})
	if e := applyWiring(dir, "codex", target, desired); e != nil {
		t.Fatal(e)
	}
	raw := readFixture(t, path)
	raw = strings.Replace(raw, "\"old\"", "\"new\"", 1) + "\n[extra]\nfoo = 1\n"
	writeFixture(t, path, raw)
	if out := restoreWiring(dir, "codex", target); out.State != "restored" {
		t.Fatal(out)
	}
	if got := readFixture(t, path); got != strings.Replace(base, "\"old\"", "\"new\"", 1)+"\n[extra]\nfoo = 1\n" {
		t.Fatal(got)
	}
	untracked := base + "[mcp_servers.magterm]\ncommand = \"private\"\n"
	writeFixture(t, path, untracked)
	if e := applyWiring(dir, "codex", target, desired); !errors.Is(e, errWiringConflict) {
		t.Fatal(e)
	}
	if got := restoreWiring(dir, "codex", target); got.State != "untracked" || readFixture(t, path) != untracked {
		t.Fatal(got)
	}
}
func TestWiringGroupRollbackAndPendingRecovery(t *testing.T) {
	dir := t.TempDir()
	p1 := filepath.Join(t.TempDir(), "one.json")
	p2 := filepath.Join(t.TempDir(), "two.json")
	a, b := jsonTarget(p1, "servers"), jsonTarget(p2, "servers")
	desired := jsonDesired("magterm", []string{"mcp"})
	want := func(wiringEntry) (wiringEntry, error) { return desired, nil }
	pa, e := planWiring(dir, "agent", a, want, false)
	if e != nil {
		t.Fatal(e)
	}
	pb, e := planWiring(dir, "agent", b, want, false)
	if e != nil {
		t.Fatal(e)
	}
	pb.target.write = func(wiringEntry, wiringEntry) error { return errors.New("injected failure") }
	out := executeWiring(dir, "agent", []wiringPlan{pa, pb})
	if len(out) != 4 || out[1].State != "error" || out[2].State != "rolled_back" || out[3].State != "rolled_back" {
		t.Fatal(out)
	}
	if cur, e := a.read(); e != nil || cur.Present {
		t.Fatal("first write not rolled back", cur, e)
	}
	if _, exists, e := readJournal(journalPath(dir, a)); e != nil || exists {
		t.Fatal("journal not restored", exists, e)
	}
	// Simulate crash after host mutation, before journal completion.
	j := wiringJournal{Owner: "agent", Pending: &desired}
	if e = saveJournal(journalPath(dir, a), j); e != nil {
		t.Fatal(e)
	}
	if e = a.write(wiringEntry{}, desired); e != nil {
		t.Fatal(e)
	}
	if out := restoreWiring(dir, "agent", a); out.State != "restored" {
		t.Fatal(out)
	}
	if cur, e := a.read(); e != nil || cur.Present {
		t.Fatal(cur, e)
	}
}
func TestWiringLegacyRevokeKeepsConfigAndRevokesToken(t *testing.T) {
	s, e := engine.Open(t.TempDir())
	if e != nil {
		t.Fatal(e)
	}
	defer s.Close()
	home := t.TempDir()
	path := filepath.Join(home, ".claude.json")
	writeFixture(t, path, `{"mcpServers":{"magterm":{"command":"user-modified"}}}`)
	old := readFixture(t, path)
	_, e = s.AddWorkspace(engine.Admin, engine.Workspace{Name: "fixture", Root: home, Shell: true})
	if e != nil {
		t.Fatal(e)
	}
	_, e = s.CreateLocalClient(engine.Admin, "claude-code", "fixture", "claude")
	if e != nil {
		t.Fatal(e)
	}
	client, e := engine.ReadLocalToken(s.Dir, "claude-code")
	if e != nil {
		t.Fatal(e)
	}
	admin, _ := s.AdminToken()
	h := Server{Store: s, AdminToken: admin, WiringHomeOverride: home}.Handler()
	req := httptest.NewRequest("DELETE", "http://localhost/api/v1/clients/claude-code", nil)
	req.Header.Set("Authorization", "Bearer "+admin)
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	var result struct {
		Deleted, Revoked bool
		Wiring           []wiringOutcome `json:"wiring_outcomes"`
	}
	if e = json.Unmarshal(w.Body.Bytes(), &result); e != nil || w.Code != 200 || result.Deleted || !result.Revoked || len(result.Wiring) != 1 || result.Wiring[0].State != "untracked" {
		t.Fatal(w.Code, w.Body.String(), e)
	}
	if readFixture(t, path) != old {
		t.Fatal("untracked config changed")
	}
	req = httptest.NewRequest("GET", "http://localhost/api/v1/me", nil)
	req.Header.Set("Authorization", "Bearer "+client)
	w = httptest.NewRecorder()
	h.ServeHTTP(w, req)
	if w.Code != http.StatusUnauthorized {
		t.Fatal("revoked credential still usable", w.Code)
	}
	req = httptest.NewRequest("DELETE", "http://localhost/api/v1/clients/claude-code?retain_config=true", nil)
	req.Header.Set("Authorization", "Bearer "+admin)
	w = httptest.NewRecorder()
	h.ServeHTTP(w, req)
	if w.Code != 200 || !strings.Contains(w.Body.String(), `"deleted":true`) || readFixture(t, path) != old {
		t.Fatal(w.Code, w.Body.String())
	}
}
