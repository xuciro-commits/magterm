package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"magterm/internal/engine"
	"magterm/internal/gateway"
	"magterm/internal/update"
)

func TestWaitGatewayVersion(t *testing.T) {
	var calls atomic.Int32
	h := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		v := map[string]string{"status": "ok", "version": engine.Version, "protocol_version": gateway.ProtocolVersion, "catalog_hash": gateway.ProtocolCatalogHash()}
		if calls.Add(1) == 1 {
			v["catalog_hash"] = "stale"
		}
		_ = json.NewEncoder(w).Encode(v)
	}))
	defer h.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if e := waitGatewayVersion(ctx, h.URL); e != nil {
		t.Fatal(e)
	}
	if calls.Load() < 2 {
		t.Fatal("accepted stale catalog")
	}
}
func TestWaitGatewayVersionRejectsOldDaemon(t *testing.T) {
	h := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]string{"status": "ok", "version": "0.8.4"})
	}))
	defer h.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	if e := waitGatewayVersion(ctx, h.URL); e == nil {
		t.Fatal("accepted old daemon")
	}
}

func TestIsLocalUnavailable(t *testing.T) {
	if !isLocalUnavailable("http://127.0.0.1:18780", errors.New("dial tcp 127.0.0.1:18780: connect: connection refused")) {
		t.Fatal("expected local connection refused to be healable")
	}
	if isLocalUnavailable("https://remote.example.com", errors.New("connection refused")) {
		t.Fatal("must not auto-heal remote URL")
	}
	if isLocalUnavailable("http://127.0.0.1:18780", errors.New("permission denied")) {
		t.Fatal("must not auto-heal non-connection error")
	}
}

func TestUpgradeWatchdogSuccessAndRollback(t *testing.T) {
	okSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]string{"status": "ok", "version": "0.8.9"})
	}))
	defer okSrv.Close()

	dir := t.TempDir()
	target := filepath.Join(dir, "Magterm.app")
	backup := filepath.Join(dir, ".Magterm.app.bak")
	_ = os.WriteFile(target, []byte("new"), 0644)
	_ = os.WriteFile(backup, []byte("old"), 0644)

	if err := runUpgradeWatchdogWithTimeout([]string{"--url", okSrv.URL, "--target", target, "--backup", backup, "--expect", "0.8.9", "--receipt-dir", dir}, time.Second); err != nil {
		t.Fatalf("expected watchdog success, got %v", err)
	}
	if r, e := update.ReadAttempt(dir); e != nil || r.Outcome != "succeeded" || r.Target != "0.8.9" {
		t.Fatal(r, e)
	}
	if raw, err := os.ReadFile(backup); err != nil || string(raw) != "old" {
		t.Fatalf("expected rollback backup retained: %q %v", raw, err)
	}

	badSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]string{"status": "ok", "version": "0.8.8"})
	}))
	defer badSrv.Close()

	dir2 := t.TempDir()
	target2 := filepath.Join(dir2, "Magterm.app")
	backup2 := filepath.Join(dir2, ".Magterm.app.bak")
	_ = os.WriteFile(target2, []byte("broken"), 0644)
	_ = os.WriteFile(backup2, []byte("old-good"), 0644)

	if err := runUpgradeWatchdogWithTimeout([]string{"--url", badSrv.URL, "--target", target2, "--backup", backup2, "--expect", "0.8.9", "--receipt-dir", dir2}, 250*time.Millisecond); err == nil {
		t.Fatal("expected watchdog timeout error")
	}
	if r, e := update.ReadAttempt(dir2); e != nil || r.Outcome != "rolled_back" || r.Phase != "rollback" {
		t.Fatal(r, e)
	}
	got, err := os.ReadFile(target2)
	if err != nil || string(got) != "old-good" {
		t.Fatalf("expected rollback to old-good, got %q err=%v", string(got), err)
	}
}

func TestUninstallServiceRetainsDataAndDisablesSelfHeal(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "service.plist")
	data := filepath.Join(dir, "data")
	if e := os.WriteFile(p, []byte("plist"), 0600); e != nil {
		t.Fatal(e)
	}
	if e := os.WriteFile(data, []byte("retained"), 0600); e != nil {
		t.Fatal(e)
	}
	if e := requireInstalledService(p); e != nil {
		t.Fatal(e)
	}
	live := true
	stops := 0
	loaded := func(context.Context, string) bool { return live }
	stop := func(context.Context, string) error {
		if requireInstalledService(p) == nil {
			t.Fatal("self-heal still enabled during stop")
		}
		stops++
		live = false
		return nil
	}
	for i := 0; i < 2; i++ {
		if e := uninstallService(context.Background(), p, "fixture", loaded, stop); e != nil {
			t.Fatal(e)
		}
	}
	if stops != 1 || requireInstalledService(p) == nil {
		t.Fatal("service unexpectedly reinstalled", stops)
	}
	if b, e := os.ReadFile(data); e != nil || string(b) != "retained" {
		t.Fatal("data removed", e)
	}
}
func TestUninstallServiceReportsFailedStop(t *testing.T) {
	p := filepath.Join(t.TempDir(), "service.plist")
	if e := os.WriteFile(p, []byte("plist"), 0600); e != nil {
		t.Fatal(e)
	}
	err := errors.New("fixture stop failed")
	if e := uninstallService(context.Background(), p, "fixture", func(context.Context, string) bool { return true }, func(context.Context, string) error { return err }); !errors.Is(e, err) {
		t.Fatal(e)
	}
	if requireInstalledService(p) == nil {
		t.Fatal("failed uninstall reenabled self-heal")
	}
}

func TestDisconnectLocalIntegrations(t *testing.T) {
	busy := false
	revoked := 0
	h := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer fixture" {
			w.WriteHeader(403)
			return
		}
		switch r.URL.Path {
		case "/api/v1/update":
			n := 0
			if busy {
				n = 1
			}
			_ = json.NewEncoder(w).Encode(map[string]int{"busy_jobs": n, "busy_sessions": 0})
		case "/api/v1/clients":
			_ = json.NewEncoder(w).Encode([]engine.Client{{Name: "one"}, {Name: "two"}})
		case "/api/v1/clients/one/revoke", "/api/v1/clients/two/revoke":
			if r.Method != "POST" {
				t.Error("unexpected method")
			}
			revoked++
			_ = json.NewEncoder(w).Encode(map[string]any{"revoked": true, "wiring_outcomes": []map[string]string{{"state": "conflict"}}})
		default:
			w.WriteHeader(404)
		}
	}))
	defer h.Close()
	remote := gateway.NewRemote(h.URL, "fixture")
	busy = true
	if e := disconnectLocalIntegrations(context.Background(), remote); e == nil || revoked != 0 {
		t.Fatal("busy service disconnected", e)
	}
	busy = false
	if e := disconnectLocalIntegrations(context.Background(), remote); e != nil || revoked != 2 {
		t.Fatal(e, revoked)
	}
}

func TestServicePlistProcessTypeAndLegacyCompatibility(t *testing.T) {
	home := "/Users/fixture/.magterm"
	cur := renderServicePlist(macAppExecutable, home)
	if !strings.Contains(cur, "<key>ProcessType</key><string>Interactive</string>") {
		t.Fatalf("expected ProcessType Interactive in rendered service plist:\n%s", cur)
	}
	legacy := legacyRenderServicePlistMode(macAppExecutable, home, "serve")
	if strings.Contains(legacy, "ProcessType") {
		t.Fatalf("legacy service plist must match historical layout without ProcessType:\n%s", legacy)
	}
	if !isOwnedServicePlist(cur, macAppExecutable, home, "serve") || !isOwnedServicePlist(legacy, macAppExecutable, home, "serve") {
		t.Fatal("owned service plist check rejected current or legacy serve plist")
	}
	if isOwnedServicePlist(cur, "/tmp/foreign-magterm", home, "serve") {
		t.Fatal("owned service plist check accepted foreign executable")
	}
}
