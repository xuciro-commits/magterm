//go:build darwin || linux

package endpoint

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

func TestUnixLegacyConfigIdentity(t *testing.T) {
	home := filepath.Join(t.TempDir(), "用户 Space")
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))
	exe, dir := filepath.Join(home, ".local", "bin", "magterm"), filepath.Join(home, ".magterm")
	path, cfg, err := legacyUnixConfig(runtime.GOOS, exe, dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := createServiceFile(path, cfg); err != nil {
		t.Fatal(err)
	}
	if actual, err := legacyUnixOwned(runtime.GOOS, path, exe, dir); err != nil || actual != cfg {
		t.Fatalf("valid legacy: %v", err)
	}
	foreign := strings.Replace(cfg, " agent\n", " serve\n", 1)
	if runtime.GOOS == "darwin" {
		foreign = strings.Replace(cfg, "<string>agent</string>", "<string>serve</string>", 1)
	}
	if foreign == cfg {
		t.Fatal("fixture failed to create controller variant")
	}
	if err := os.WriteFile(path, []byte(foreign), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := legacyUnixOwned(runtime.GOOS, path, exe, dir); err == nil {
		t.Fatal("foreign controller claimed")
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if _, err := legacyUnixOwned(runtime.GOOS, path, exe, dir); err == nil {
		t.Fatal("unproven orphan claimed")
	}
}

func TestNativeUnixServiceConfig(t *testing.T) {
	home := filepath.Join(t.TempDir(), "用户 Space & $percent%")
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))
	exe := filepath.Join(home, ".local", "bin", "magterm-agent")
	dir := filepath.Join(home, ".magterm")
	if err := os.MkdirAll(filepath.Dir(exe), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(exe, []byte("#!/bin/sh\nexit 0\n"), 0755); err != nil {
		t.Fatal(err)
	}
	path, cfg, err := endpointServiceConfig(runtime.GOOS, exe, dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := createServiceFile(path, cfg); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	switch runtime.GOOS {
	case "darwin":
		if out, err := exec.CommandContext(ctx, "/usr/bin/plutil", "-lint", path).CombinedOutput(); err != nil {
			t.Fatalf("native plist: %v %s", err, out)
		}
		raw, err := exec.CommandContext(ctx, "/usr/libexec/PlistBuddy", "-c", "Print :ProgramArguments:0", path).Output()
		if err != nil || strings.TrimSpace(string(raw)) != exe {
			t.Fatalf("path roundtrip: %v %q", err, raw)
		}
		raw, err = exec.CommandContext(ctx, "/usr/libexec/PlistBuddy", "-c", "Print :EnvironmentVariables:MAGTERM_HOME", path).Output()
		if err != nil || strings.TrimSpace(string(raw)) != dir {
			t.Fatalf("home roundtrip: %v %q", err, raw)
		}
	case "linux":
		if _, err := exec.LookPath("systemd-analyze"); err != nil {
			t.Skip("systemd-analyze unavailable")
		}
		if out, err := exec.CommandContext(ctx, "systemd-analyze", "verify", path).CombinedOutput(); err != nil {
			t.Fatalf("native systemd unit: %v %s", err, out)
		}
	}
	if err := legacyExecutableIdle(ctx, exe); err != nil {
		t.Fatal(err)
	}
}

func TestUnixLegacyArchivePreservesDatabaseAndRestores(t *testing.T) {
	dir := filepath.Join(t.TempDir(), ".magterm")
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	for name, body := range map[string]string{"magterm.db": "historical db", "magterm.db-wal": "wal", "joined_relay.json": "old pairing"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
	}
	m := new(UnixLegacyMigration)
	if err := m.archiveData(dir); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(dir); !os.IsNotExist(err) {
		t.Fatal("old home not archived")
	}
	if b, err := os.ReadFile(filepath.Join(m.archive, "previous", "magterm.db")); err != nil || string(b) != "historical db" {
		t.Fatal("database not preserved", err)
	}
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "joined_relay.json"), []byte("failed pairing"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := m.restoreData(); err != nil {
		t.Fatal(err)
	}
	if b, err := os.ReadFile(filepath.Join(dir, "magterm.db-wal")); err != nil || string(b) != "wal" {
		t.Fatal("WAL not restored", err)
	}
	if b, err := os.ReadFile(filepath.Join(dir, "joined_relay.json")); err != nil || string(b) != "old pairing" {
		t.Fatal("old pairing not restored", err)
	}
	if _, err := os.Stat(filepath.Join(m.archive, "failed-endpoint", "joined_relay.json")); !os.IsNotExist(err) {
		t.Fatal("failed credential left behind")
	}
}
