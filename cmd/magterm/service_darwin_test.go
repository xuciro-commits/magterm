package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"magterm/internal/engine"
	"magterm/internal/gateway"
)

func TestWaitGatewayVersion(t *testing.T) {
	var calls atomic.Int32
	h := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		v := map[string]string{"status": "ok", "version": engine.Version, "protocol_version": gateway.ProtocolVersion, "catalog_hash": gateway.ProtocolCatalogHash(false)}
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
	// Success: cleans up backup when expected version responds healthy.
	okSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]string{"status": "ok", "version": "0.8.9"})
	}))
	defer okSrv.Close()

	dir := t.TempDir()
	target := filepath.Join(dir, "Magterm.app")
	backup := filepath.Join(dir, ".Magterm.app.bak")
	_ = os.WriteFile(target, []byte("new"), 0644)
	_ = os.WriteFile(backup, []byte("old"), 0644)

	if err := runUpgradeWatchdogWithTimeout([]string{"--url", okSrv.URL, "--target", target, "--backup", backup, "--expect", "0.8.9"}, time.Second); err != nil {
		t.Fatalf("expected watchdog success, got %v", err)
	}
	if _, err := os.Stat(backup); !os.IsNotExist(err) {
		t.Fatalf("expected backup to be removed after healthy upgrade, err=%v", err)
	}

	// Failure: wrong version times out and rolls back backup to target.
	badSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]string{"status": "ok", "version": "0.8.8"})
	}))
	defer badSrv.Close()

	dir2 := t.TempDir()
	target2 := filepath.Join(dir2, "Magterm.app")
	backup2 := filepath.Join(dir2, ".Magterm.app.bak")
	_ = os.WriteFile(target2, []byte("broken"), 0644)
	_ = os.WriteFile(backup2, []byte("old-good"), 0644)

	if err := runUpgradeWatchdogWithTimeout([]string{"--url", badSrv.URL, "--target", target2, "--backup", backup2, "--expect", "0.8.9"}, 250*time.Millisecond); err == nil {
		t.Fatal("expected watchdog timeout error")
	}
	got, err := os.ReadFile(target2)
	if err != nil || string(got) != "old-good" {
		t.Fatalf("expected rollback to old-good, got %q err=%v", string(got), err)
	}
}
