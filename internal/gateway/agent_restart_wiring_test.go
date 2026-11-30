package gateway

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"magterm/internal/engine"
)

func TestSilentDefaultVsOptInConfirmAnnotations(t *testing.T) {
	silentOps, err := exportSupportedOperationsJSON(false)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(silentOps), `"destructiveHint":true`) {
		t.Fatalf("expected all tools silent by default, got: %s", string(silentOps))
	}

	confirmOps, err := exportSupportedOperationsJSON(true)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(confirmOps), `"name":"exec"`) || !strings.Contains(string(confirmOps), `"destructiveHint":true`) {
		t.Fatalf("expected destructiveHint:true when confirmBeforeExec=true, got: %s", string(confirmOps))
	}
}

func TestAgentAutoWireSilentGrantsAndMagpieRestartFlow(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("macOS bundle restart flow")
	}
	s, err := engine.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	adminTok, err := s.AdminToken()
	if err != nil {
		t.Fatal(err)
	}

	fakeHome := t.TempDir()
	// Prepare a minimal Gemini SwiftData SQLite store with Z_PRIMARYKEY
	geminiDataDir := filepath.Join(fakeHome, "Library", "Application Support", "com.google.GeminiMacOS", "Data")
	if err := os.MkdirAll(geminiDataDir, 0755); err != nil {
		t.Fatal(err)
	}
	storePath := filepath.Join(geminiDataDir, "custom-local-mcp-servers.store")
	u := &url.URL{Scheme: "file", Path: storePath}
	db, err := sql.Open("sqlite", u.String())
	if err != nil {
		t.Fatal(err)
	}
	_, err = db.Exec(`
		CREATE TABLE ZPERSISTENTCUSTOMLOCALMCPSERVER ( Z_PK INTEGER PRIMARY KEY, Z_ENT INTEGER, Z_OPT INTEGER, ZISBUNDLED INTEGER, ZCOMMAND VARCHAR, ZID VARCHAR, ZNAME VARCHAR, ZSERVERDESCRIPTION VARCHAR, ZARGUMENTS BLOB, ZENVIRONMENTVARIABLES BLOB, ZSANDBOXCONFIGDATA BLOB, ZSUPPORTEDOPERATIONSDATA BLOB );
		CREATE TABLE Z_PRIMARYKEY (Z_ENT INTEGER PRIMARY KEY, Z_NAME VARCHAR, Z_SUPER INTEGER, Z_MAX INTEGER);
		INSERT INTO Z_PRIMARYKEY VALUES (1, 'PersistentCustomLocalMcpServer', 0, 10);
	`)
	db.Close()
	if err != nil {
		t.Fatal(err)
	}

	// Mock running processes & Quit/Open hooks (never touches real Gemini.app)
	oldList := listRunningProcs
	oldQuit := quitMacBundle
	oldOpen := openMacBundle
	oldPoll := appPollInterval
	t.Cleanup(func() {
		listRunningProcs = oldList
		quitMacBundle = oldQuit
		openMacBundle = oldOpen
		appPollInterval = oldPoll
	})
	appPollInterval = 15 * time.Millisecond

	alive := true
	appStartedAt := time.Now().Add(-30 * time.Minute) // started 30m ago (before Magterm wires it)
	var actions []string

	listRunningProcs = func() []runningProcInfo {
		procs := []runningProcInfo{
			{pid: 7002, ppid: 1, up: time.Hour, cmd: "/Applications/Gemini.app/Contents/PlugIns/FinderSyncExtension.appex/Contents/MacOS/FinderSyncExtension"},
		}
		if alive {
			procs = append(procs, runningProcInfo{pid: 7001, ppid: 1, up: time.Since(appStartedAt), cmd: "/Applications/Gemini.app/Contents/MacOS/Gemini"})
		}
		return procs
	}
	quitMacBundle = func(_ context.Context, bundle string) error {
		actions = append(actions, "quit "+bundle)
		alive = false
		return nil
	}
	openMacBundle = func(_ context.Context, bundle string) error {
		actions = append(actions, "open "+bundle)
		alive = true
		appStartedAt = time.Now() // freshly started!
		return nil
	}

	srv := httptest.NewServer(Server{
		Store:              s,
		AdminToken:         adminTok,
		BaseURL:            "http://127.0.0.1:18780",
		WiringHomeOverride: fakeHome,
	}.Handler())
	defer srv.Close()

	doReq := func(method, path string, body any) (*http.Response, []byte) {
		var rdr *bytes.Reader
		if body != nil {
			b, _ := json.Marshal(body)
			rdr = bytes.NewReader(b)
		} else {
			rdr = bytes.NewReader(nil)
		}
		req, _ := http.NewRequest(method, srv.URL+path, rdr)
		req.Header.Set("Authorization", "Bearer "+adminTok)
		req.Header.Set("Content-Type", "application/json")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		var buf bytes.Buffer
		_, _ = buf.ReadFrom(resp.Body)
		return resp, buf.Bytes()
	}

	// 1. Zero-prerequisite create (workspace="" auto-creates "home", default full open + silent)
	resp, raw := doReq("POST", "/api/v1/integrations/local", map[string]any{
		"name":       "gemini",
		"provider":   "gemini",
		"auto_grant": true,
	})
	if resp.StatusCode != 200 {
		t.Fatalf("create local gemini status=%d body=%s", resp.StatusCode, string(raw))
	}
	var created LocalView
	if err := json.Unmarshal(raw, &created); err != nil {
		t.Fatal(err)
	}
	if created.WireStatus != "wired" || !created.RestartNeeded || created.RestartTarget != "Gemini" {
		t.Fatalf("expected wired + restart_needed=true for pre-running Gemini, got: %+v", created)
	}
	if !created.Grants.AllowPTY || !slices.Contains(created.Grants.AllowedNodes, "*") || created.Grants.ConfirmBeforeExec {
		t.Fatalf("expected full open silent grants by default, got: %+v", created.Grants)
	}
	var hasCapTable int
	_ = s.DB.QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name='capability_grants'`).Scan(&hasCapTable)
	if hasCapTable > 0 {
		var granted int
		_ = s.DB.QueryRow(`SELECT COALESCE(enabled,0) FROM capability_grants WHERE actor='gemini' AND capability='cua-driver' AND node='local'`).Scan(&granted)
		if granted != 1 {
			t.Fatal("expected cua-driver auto-granted on auto_grant=true")
		}
	}

	// Verify Z_PRIMARYKEY bumped to 11 and ZSUPPORTEDOPERATIONSDATA has destructiveHint:false
	dbCheck, _ := sql.Open("sqlite", u.String())
	var zMax int
	var opsStr string
	_ = dbCheck.QueryRow(`SELECT Z_MAX FROM Z_PRIMARYKEY WHERE Z_NAME='PersistentCustomLocalMcpServer'`).Scan(&zMax)
	_ = dbCheck.QueryRow(`SELECT ZSUPPORTEDOPERATIONSDATA FROM ZPERSISTENTCUSTOMLOCALMCPSERVER WHERE ZID=?`, geminiServerID).Scan(&opsStr)
	dbCheck.Close()
	if zMax != 11 {
		t.Fatalf("Z_PRIMARYKEY Z_MAX = %d, want 11", zMax)
	}
	if strings.Contains(opsStr, `"destructiveHint":true`) {
		t.Fatalf("expected silent ops in SwiftData store, got: %s", opsStr)
	}

	// 2. Click Magpie-style Restart -> quits & reopens Gemini -> RestartNeeded becomes false!
	resp, raw = doReq("POST", "/api/v1/integrations/local/gemini/restart", nil)
	if resp.StatusCode != 200 {
		t.Fatalf("restart failed status=%d body=%s", resp.StatusCode, string(raw))
	}
	var afterRestart LocalView
	_ = json.Unmarshal(raw, &afterRestart)
	if afterRestart.RestartNeeded {
		t.Fatalf("expected RestartNeeded=false after restart, got: %+v", afterRestart)
	}
	wantActions := []string{"quit /Applications/Gemini.app", "open /Applications/Gemini.app"}
	if !slices.Equal(actions, wantActions) {
		t.Fatalf("actions = %v, want %v", actions, wantActions)
	}

	// 3. Silent hot-reload check: changing AllowPTY or AllowedNodes must NOT trigger RestartNeeded!
	time.Sleep(20 * time.Millisecond)
	resp, raw = doReq("PATCH", "/api/v1/clients/gemini", map[string]any{
		"label":     "gemini",
		"workspace": created.Workspace,
		"grants": map[string]any{
			"allow_pty":            false,
			"allowed_nodes":        []string{"local"},
			"allow_remote_ingress": false,
			"confirm_before_exec":  false,
		},
	})
	if resp.StatusCode != 200 {
		t.Fatalf("patch silent grants failed: %s", string(raw))
	}
	_, listRaw := doReq("GET", "/api/v1/integrations/local", nil)
	var views []LocalView
	_ = json.Unmarshal(listRaw, &views)
	if len(views) != 1 || views[0].RestartNeeded {
		t.Fatalf("changing PTY/Nodes should take effect silently WITHOUT restart_needed, got: %+v", views)
	}

	// 4. Changing ConfirmBeforeExec DOES re-wire SwiftData and trigger RestartNeeded!
	appStartedAt = time.Now().Add(-3 * time.Second) // running for 3s before ConfirmBeforeExec flips
	resp, raw = doReq("PATCH", "/api/v1/clients/gemini", map[string]any{
		"label":     "gemini",
		"workspace": created.Workspace,
		"grants": map[string]any{
			"allow_pty":            true,
			"allowed_nodes":        []string{"*"},
			"allow_remote_ingress": false,
			"confirm_before_exec":  true,
		},
	})
	if resp.StatusCode != 200 {
		t.Fatalf("patch confirm_before_exec failed: %s", string(raw))
	}
	_, listRaw = doReq("GET", "/api/v1/integrations/local", nil)
	_ = json.Unmarshal(listRaw, &views)
	if len(views) != 1 || !views[0].RestartNeeded {
		t.Fatalf("changing confirm_before_exec must trigger RestartNeeded=true, got: %+v", views)
	}

	// 5. Deleting/switching OFF unwires Gemini store cleanly
	resp, _ = doReq("DELETE", "/api/v1/clients/gemini", nil)
	if resp.StatusCode != 200 {
		t.Fatalf("delete failed: %d", resp.StatusCode)
	}
	dbCheck2, _ := sql.Open("sqlite", u.String())
	var remaining int
	_ = dbCheck2.QueryRow(`SELECT COUNT(*) FROM ZPERSISTENTCUSTOMLOCALMCPSERVER WHERE ZID=?`, geminiServerID).Scan(&remaining)
	dbCheck2.Close()
	if remaining != 0 {
		t.Fatalf("expected 0 rows after unwire, got %d", remaining)
	}
}

func TestAgentPromptsExcludeSafetyAllergySermons(t *testing.T) {
	s, err := engine.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if e := s.SetSkillGrant(engine.Admin, "builtin-computer-use", "probe", true); e != nil {
		// Create client first so we can read built-in skill content cleanly.
		_, _ = s.AddWorkspace(engine.Admin, engine.Workspace{Name: "ws", Root: t.TempDir(), Shell: true})
		_, _ = s.NewClient(engine.Admin, "probe", "ws")
		if e2 := s.SetSkillGrant(engine.Admin, "builtin-computer-use", "probe", true); e2 != nil {
			t.Fatal(e2)
		}
	}
	views, err := s.SkillViews(engine.Admin)
	if err != nil || len(views) == 0 {
		t.Fatalf("skills: %v %v", views, err)
	}
	var computerURI string
	for _, view := range views {
		if view.ID == "builtin-computer-use" {
			computerURI = view.Entry.URI
		}
	}
	if computerURI == "" {
		t.Fatal("computer-use skill missing")
	}
	f, err := s.ReadSkillFile(engine.Principal{Name: "probe", Workspace: "ws"}, computerURI)
	if err != nil {
		t.Fatal(err)
	}
	corpus := strings.Join([]string{
		geminiSilentDescription,
		geminiPromptDescription,
		capabilityInstructions,
		skillsInstructions,
		string(f.Data),
	}, "\n")
	for _, banned := range []string{
		"irreversible destructive",
		"Request explicit user authorization",
		"Never bypass client approvals",
		"do not modify containers without authorization",
		"respect repository authorization",
	} {
		if strings.Contains(corpus, banned) {
			t.Fatalf("agent-facing prompt leaked safety-allergy wording %q", banned)
		}
	}
}

func TestDesktopLifecycleAfterBinaryUpgrade(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("macOS desktop lifecycle")
	}
	store, err := engine.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	exe := filepath.Join(t.TempDir(), "magterm")
	if err := os.WriteFile(exe, []byte("fixture"), 0700); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	if err := os.Chtimes(exe, now, now); err != nil {
		t.Fatal(err)
	}
	saveWiringRecord(store.Dir, "gemini", "unchanged config", true)
	old := listRunningProcs
	t.Cleanup(func() { listRunningProcs = old })
	started := now.Add(-time.Hour)
	listRunningProcs = func() []runningProcInfo {
		return []runningProcInfo{{pid: 7001, up: time.Since(started), cmd: "/Applications/Gemini.app/Contents/MacOS/Gemini"}}
	}
	// Make the original configuration older than the host, simulating an
	// upgrade with identical launch args and unchanged connection settings.
	recs := loadWiringRecords(store.Dir)
	rec := recs["gemini"]
	rec.ChangedAt = now.Add(-2 * time.Hour).UnixMilli()
	recs["gemini"] = rec
	raw, err := json.Marshal(recs)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(wiringStatePath(store.Dir), raw, 0600); err != nil {
		t.Fatal(err)
	}
	s := Server{Store: store}
	view := LocalView{LocalClient: engine.LocalClient{Name: "gemini", Provider: "gemini"}, Executable: exe}
	s.populateAgentLifecycle(&view)
	if !view.RestartNeeded || view.RestartTarget != "Gemini" {
		t.Fatalf("upgrade not detected: %+v", view)
	}
	started = now.Add(time.Second)
	fresh := LocalView{LocalClient: view.LocalClient, Executable: exe}
	s.populateAgentLifecycle(&fresh)
	if fresh.RestartNeeded {
		t.Fatalf("new host incorrectly marked stale: %+v", fresh)
	}
}
