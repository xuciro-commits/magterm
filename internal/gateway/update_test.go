package gateway

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"sync/atomic"
	"testing"
	"time"

	"magterm/internal/engine"
	"magterm/internal/update"
)

func makeTestZip(t *testing.T, ver string) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	hdr := &zip.FileHeader{Name: "Magterm.app/Contents/MacOS/magterm", Method: zip.Deflate}
	hdr.SetMode(0755)
	w, err := zw.CreateHeader(hdr)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.Write([]byte("#!/bin/sh\necho " + ver + "\n")); err != nil {
		t.Fatal(err)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func TestUpdateManagerLifecycleAndBusyWait(t *testing.T) {
	if runtime.GOOS != "darwin" || runtime.GOARCH != "arm64" {
		t.Skip("macOS arm64 bundle test")
	}
	zipBytes := makeTestZip(t, "0.9.0")
	sum := sha256.Sum256(zipBytes)
	sumHex := hex.EncodeToString(sum[:])

	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/repos/xuciro-commits/magterm/releases/latest":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"tag_name": "v0.9.0",
				"name":     "Magterm v0.9.0",
				"body":     "- 在线不停机升级\n- 右上角通知按钮",
				"html_url": srv.URL + "/releases/tag/v0.9.0",
				"assets": []map[string]any{
					{"name": "Magterm-macos-arm64.zip", "browser_download_url": srv.URL + "/Magterm-macos-arm64.zip", "size": len(zipBytes)},
					{"name": "SHA256SUMS.txt", "browser_download_url": srv.URL + "/SHA256SUMS.txt", "size": 90},
				},
			})
		case "/Magterm-macos-arm64.zip":
			_, _ = w.Write(zipBytes)
		case "/SHA256SUMS.txt":
			_, _ = w.Write([]byte(sumHex + "  Magterm-macos-arm64.zip\n"))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	workDir := t.TempDir()
	targetApp := filepath.Join(t.TempDir(), "Magterm.app")
	if err := os.MkdirAll(filepath.Join(targetApp, "Contents", "MacOS"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(targetApp, "Contents", "MacOS", "magterm"), []byte("old"), 0755); err != nil {
		t.Fatal(err)
	}

	var busy atomic.Int32
	busy.Store(1)
	var restarted atomic.Int32
	cfg := update.Config{
		APIBase:        srv.URL,
		WebBase:        srv.URL,
		CurrentVersion: "0.8.5",
		WorkDir:        workDir,
	}
	mgr := NewUpdateManager(nil, cfg, targetApp, true, true, func(string, string) error {
		restarted.Add(1)
		return nil
	})
	mgr.busyFunc = func() (int, int) { return int(busy.Load()), 0 }
	mgr.idleSettle = 20 * time.Millisecond
	mgr.pollInterval = 10 * time.Millisecond

	snap, err := mgr.Check(context.Background())
	if err != nil || snap.State != "found" || snap.Latest != "0.9.0" || !snap.SocketActivated {
		t.Fatalf("unexpected check snapshot: %+v err=%v", snap, err)
	}

	if _, err := mgr.Apply("idle"); err != nil {
		t.Fatalf("Apply failed: %v", err)
	}
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if mgr.Snapshot().State == "waiting" {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	if s := mgr.Snapshot(); s.State != "waiting" || !s.Waiting || s.BusyJobs != 1 {
		t.Fatalf("expected waiting while busy, got %+v", s)
	}
	if restarted.Load() != 0 {
		t.Fatal("restarted while jobs still busy")
	}

	busy.Store(0)
	deadline = time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if restarted.Load() == 1 {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	if restarted.Load() != 1 {
		t.Fatalf("expected automatic restart after idle, snap=%+v", mgr.Snapshot())
	}
	raw, err := os.ReadFile(filepath.Join(targetApp, "Contents", "MacOS", "magterm"))
	if err != nil || !bytes.Contains(raw, []byte("0.9.0")) {
		t.Fatalf("target app was not atomically swapped: %q err=%v", string(raw), err)
	}
}

func TestUpdateManagerRollbackOnRestartError(t *testing.T) {
	if runtime.GOOS != "darwin" || runtime.GOARCH != "arm64" {
		t.Skip("macOS arm64 bundle test")
	}
	staged := filepath.Join(t.TempDir(), "Magterm.app")
	if err := os.MkdirAll(filepath.Join(staged, "Contents", "MacOS"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(staged, "Contents", "MacOS", "magterm"), []byte("new"), 0755); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(t.TempDir(), "Magterm.app")
	if err := os.MkdirAll(filepath.Join(target, "Contents", "MacOS"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(target, "Contents", "MacOS", "magterm"), []byte("old"), 0755); err != nil {
		t.Fatal(err)
	}

	mgr := NewUpdateManager(nil, update.Config{CurrentVersion: "0.8.5"}, target, true, false, func(string, string) error {
		return errors.New("restart failed")
	})
	mgr.swapAndRestart(staged)
	snap := mgr.Snapshot()
	if snap.State != "error" || snap.Error == "" {
		t.Fatalf("expected error state after restart failure, got %+v", snap)
	}
	raw, err := os.ReadFile(filepath.Join(target, "Contents", "MacOS", "magterm"))
	if err != nil || string(raw) != "old" {
		t.Fatalf("expected rollback to old binary, got %q err=%v", string(raw), err)
	}
}

func TestUpdateHTTPHandlers(t *testing.T) {
	store, err := engine.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	tok, err := store.AdminToken()
	if err != nil {
		t.Fatal(err)
	}
	h := Server{Store: store, AdminToken: tok}.Handler()

	req := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:18780/api/v1/update", nil)
	req.Header.Set("Authorization", "Bearer "+tok)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != 200 {
		t.Fatalf("GET /api/v1/update status=%d body=%s", rec.Code, rec.Body.String())
	}
	var snap UpdateSnapshot
	if err := json.Unmarshal(rec.Body.Bytes(), &snap); err != nil || snap.State != "idle" {
		t.Fatalf("unexpected snapshot: %+v err=%v", snap, err)
	}
}

func TestUpgradeCountsActiveRPC(t *testing.T) {
	s, e := engine.Open(t.TempDir())
	if e != nil {
		t.Fatal(e)
	}
	defer s.Close()
	j, _, e := s.StartMCPJob(engine.Admin, engine.MCPServer{ID: "fixture", Node: "local", Revision: 1}, "wait", "", "fixture", time.Minute, func() error { return nil }, func(ctx context.Context) ([]byte, bool, error) { <-ctx.Done(); return nil, false, ctx.Err() })
	if e != nil {
		t.Fatal(e)
	}
	mgr := NewUpdateManager(s, update.Config{}, "", false, false, nil)
	if n, _ := mgr.defaultBusyCounts(); n != 1 {
		t.Fatal("active RPC missing", n)
	}
	if e = s.CancelMCPJob(engine.Admin, j.ID); e != nil {
		t.Fatal(e)
	}
	if _, e = s.WaitMCPJob(context.Background(), engine.Admin, j.ID, 3000); e != nil {
		t.Fatal(e)
	}
	if n, _ := mgr.defaultBusyCounts(); n != 0 {
		t.Fatal("RPC still counted", n)
	}
}

func TestUpdateCheckCoalescesAndPreservesInstallState(t *testing.T) {
	var requests atomic.Int32
	var rejected atomic.Bool
	entered, release := make(chan struct{}), make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := requests.Add(1)
		if n == 1 {
			close(entered)
			<-release
		}
		if rejected.Load() {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		if r.Header.Get("If-None-Match") == "fixture" {
			w.WriteHeader(http.StatusNotModified)
			return
		}
		w.Header().Set("ETag", "fixture")
		_ = json.NewEncoder(w).Encode(map[string]any{"tag_name": "v0.9.0", "name": "fixture", "assets": []map[string]any{}})
	}))
	defer srv.Close()
	mgr := NewUpdateManager(nil, update.Config{APIBase: srv.URL, WebBase: srv.URL, CurrentVersion: "0.8.9"}, "", false, false, nil)
	if mgr.checkInterval != 6*time.Hour {
		t.Fatal("background interval changed")
	}
	type outcome struct {
		snap UpdateSnapshot
		err  error
	}
	done := make(chan outcome, 2)
	go func() { v, e := mgr.Check(context.Background()); done <- outcome{v, e} }()
	<-entered
	if !mgr.Snapshot().Checking {
		t.Fatal("missing checking status")
	}
	secondCtx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() { v, e := mgr.Check(secondCtx); done <- outcome{v, e} }()
	time.Sleep(20 * time.Millisecond)
	close(release)
	for i := 0; i < 2; i++ {
		v := <-done
		if v.err != nil || v.snap.State != "found" || v.snap.Latest != "0.9.0" {
			t.Fatal(v)
		}
	}
	if requests.Load() != 1 {
		t.Fatal("duplicate release requests", requests.Load())
	}
	if v, e := mgr.Check(context.Background()); e != nil || v.State != "found" || requests.Load() != 2 {
		t.Fatal(v, e)
	}
	rejected.Store(true)
	if v, e := mgr.Check(context.Background()); e == nil || v.CheckError == "" || v.State != "found" || v.Error != "" {
		t.Fatal("check failure obscured available release", v, e)
	}
	mgr.mu.Lock()
	mgr.state = "waiting"
	mgr.stagedVer = "0.9.0"
	mgr.stagedPath = "/fixture"
	mgr.mu.Unlock()
	if v, e := mgr.Check(context.Background()); e != nil || v.State != "waiting" || requests.Load() != 3 {
		t.Fatal("check disturbed staged upgrade", v, e)
	}
}

func TestUpdateRollbackReceiptSurvivesManagerRestart(t *testing.T) {
	dir := t.TempDir()
	if e := update.WriteAttempt(dir, update.AttemptReceipt{From: "1.2.11", Target: "1.2.12", Phase: "rollback", Outcome: "rolled_back", Reason: "新版服务重新登记失败，已恢复旧版"}); e != nil {
		t.Fatal(e)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"tag_name": "v1.2.12", "name": "fixture", "assets": []any{}})
	}))
	defer srv.Close()
	m := NewUpdateManager(nil, update.Config{WorkDir: dir, CurrentVersion: "1.2.11", APIBase: srv.URL, WebBase: srv.URL}, "", false, false, nil)
	v, e := m.Check(context.Background())
	if e != nil || v.State != "error" || v.LastAttempt == nil || v.LastAttempt.Outcome != "rolled_back" || v.Latest != "1.2.12" {
		t.Fatal(v, e)
	}
}

func TestUpdateManualRefreshDoesNotJoinStaleConditionalResult(t *testing.T) {
	var requests atomic.Int32
	entered, release := make(chan struct{}), make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := requests.Add(1)
		switch n {
		case 1:
			w.Header().Set("ETag", "old")
			_ = json.NewEncoder(w).Encode(map[string]any{"tag_name": "v1.2.22"})
		case 2:
			if r.Header.Get("If-None-Match") != "old" {
				t.Error("background check lost ETag")
			}
			close(entered)
			<-release
			w.WriteHeader(http.StatusNotModified)
		default:
			if r.Header.Get("If-None-Match") != "" || r.Header.Get("Cache-Control") != "no-cache, max-age=0" {
				t.Error("manual check did not revalidate")
			}
			w.Header().Set("ETag", "new")
			_ = json.NewEncoder(w).Encode(map[string]any{"tag_name": "v1.2.23"})
		}
	}))
	defer srv.Close()
	mgr := NewUpdateManager(nil, update.Config{APIBase: srv.URL, WebBase: srv.URL, CurrentVersion: "1.2.22", WorkDir: t.TempDir()}, "", false, false, nil)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if v, e := mgr.Check(ctx); e != nil || v.Latest != "1.2.22" {
		t.Fatal(v, e)
	}
	bg := make(chan error, 1)
	go func() { _, e := mgr.Check(ctx); bg <- e }()
	<-entered
	done := make(chan UpdateSnapshot, 1)
	go func() {
		v, e := mgr.CheckFresh(ctx)
		if e != nil {
			t.Error(e)
		}
		done <- v
	}()
	close(release)
	if e := <-bg; e != nil {
		t.Fatal(e)
	}
	if v := <-done; v.Latest != "1.2.23" || v.State != "found" || v.CheckError != "" {
		t.Fatal(v)
	}
	if requests.Load() != 3 {
		t.Fatal(requests.Load())
	}
	mgr.mu.Lock()
	mgr.state = "waiting"
	mgr.mu.Unlock()
	if v, e := mgr.CheckFresh(ctx); e != nil || v.State != "waiting" || requests.Load() != 3 {
		t.Fatal(v, e)
	}
}
