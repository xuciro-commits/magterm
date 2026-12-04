package gateway

import (
	"encoding/json"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"magterm/internal/engine"
)

func TestClaudeProfileDiscovery(t *testing.T) {
	home := t.TempDir()
	base := filepath.Join(home, "Library", "Application Support")
	main := filepath.Join(base, "Claude", "claude_desktop_config.json")
	third := filepath.Join(base, "Claude-3p", "claude_desktop_config.json")
	twin := filepath.Join(base, "Claude-Magpie-3p", "claude_desktop_config.json")
	for _, p := range []string{main, third, twin} {
		writeFixture(t, p, "{}")
	}
	code := filepath.Join(home, ".claude.json")
	isolated := filepath.Join(home, ".claude-magpie-desktop", ".claude.json")
	external := filepath.Join(t.TempDir(), "config")
	if err := os.MkdirAll(external, 0700); err != nil {
		t.Fatal(err)
	}
	writeFixture(t, isolated, "{}")
	writeFixture(t, filepath.Join(home, ".claude", "projects", "ignored", ".claude.json"), "{}")
	if got := claudeProfilePaths(home, main, "claude-desktop", "darwin", "", ""); !slices.Equal(got, []string{main, third, twin}) {
		t.Fatal(got)
	}
	if got := claudeProfilePaths(home, code, "claude-code", "darwin", external, ""); !slices.Equal(got, []string{code, filepath.Join(external, ".claude.json"), isolated}) {
		t.Fatal(got)
	}
	if got := claudeProfilePaths(home, code, "claude-code", "darwin", filepath.Join(home, ".claude"), ""); !slices.Equal(got, []string{code, isolated}) {
		t.Fatal(got)
	}
	local := filepath.Join(home, "AppData", "Local")
	win := filepath.Join(local, "Claude-3p", "claude_desktop_config.json")
	writeFixture(t, win, "{}")
	if got := claudeProfilePaths(home, main, "claude-desktop", "windows", "", local); !slices.Equal(got, []string{main, win}) {
		t.Fatal(got)
	}
}

func TestClaudeMultiProfileRewireAndRestore(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("macOS profiles")
	}
	store, err := engine.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	home := t.TempDir()
	_, err = store.AddWorkspace(engine.Admin, engine.Workspace{Name: "home", Root: home})
	if err != nil {
		t.Fatal(err)
	}
	client, err := store.CreateLocalClient(engine.Admin, "claude-desktop", "home", "claude")
	if err != nil {
		t.Fatal(err)
	}
	code, err := store.CreateLocalClient(engine.Admin, "claude-code", "home", "claude")
	if err != nil {
		t.Fatal(err)
	}
	admin, _ := store.AdminToken()
	srv := Server{Store: store, AdminToken: admin, WiringHomeOverride: home, BaseURL: "http://127.0.0.1:18780"}
	h := srv.Handler()
	request := func(name string) LocalView {
		t.Helper()
		r := httptest.NewRequest("POST", "http://localhost/api/v1/integrations/local/"+name+"/rewire", nil)
		r.Header.Set("Authorization", "Bearer "+admin)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		var v LocalView
		if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &v) != nil {
			t.Fatal(w.Code, w.Body.String())
		}
		return v
	}
	primary := agentConfigTargetPath(home, client)
	original := "{\"mcpServers\":{\"magpie-memory\":{\"command\":\"memory\"}},\"custom\":true}"
	writeFixture(t, primary, original)
	if v := request(client.Name); v.WireStatus != "wired" {
		t.Fatal(v.WiringOutcomes)
	}
	token, _ := engine.ReadLocalToken(store.Dir, client.Name)
	base := filepath.Dir(filepath.Dir(primary))
	third := filepath.Join(base, "Claude-3p", "claude_desktop_config.json")
	twin := filepath.Join(base, "Claude-Magpie-3p", "claude_desktop_config.json")
	for _, p := range []string{third, twin} {
		writeFixture(t, p, original)
	}
	v := LocalView{LocalClient: client}
	srv.populateAgentLifecycle(&v)
	if v.WireStatus != "conflict" || len(v.WiringOutcomes) != 2 {
		t.Fatal(v.WireStatus, v.WiringOutcomes)
	}
	if v = request(client.Name); v.WireStatus != "wired" || len(v.WiringOutcomes) != 3 {
		t.Fatal(v.WireStatus, v.WiringOutcomes)
	}
	after, _ := engine.ReadLocalToken(store.Dir, client.Name)
	if after != token {
		t.Fatal("rotated identity")
	}
	codePrimary := agentConfigTargetPath(home, code)
	codeTwin := filepath.Join(home, ".claude-magpie-desktop", ".claude.json")
	for _, p := range []string{codePrimary, codeTwin} {
		writeFixture(t, p, original)
	}
	if v = request(code.Name); v.WireStatus != "wired" || len(v.WiringOutcomes) != 2 {
		t.Fatal(v.WiringOutcomes)
	}
	for _, p := range []string{primary, third, twin, codePrimary, codeTwin} {
		raw := readFixture(t, p)
		if !strings.Contains(raw, "magpie-memory") || !strings.Contains(raw, "magterm") || !strings.Contains(raw, "custom") {
			t.Fatal(p, raw)
		}
	}
	for _, c := range []engine.LocalClient{client, code} {
		if out := srv.unwireLocalAgent(c); !wiringAll(out, "restored") {
			t.Fatal(out)
		}
	}
	for _, p := range []string{primary, third, twin, codePrimary, codeTwin} {
		raw := readFixture(t, p)
		if !strings.Contains(raw, "magpie-memory") || strings.Contains(raw, "\"magterm\"") || !strings.Contains(raw, "custom") {
			t.Fatal(p, raw)
		}
	}
}
