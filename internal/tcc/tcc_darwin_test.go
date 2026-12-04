//go:build darwin

package tcc

import (
	"os"
	"path/filepath"
	"testing"
)

func TestFullDiskAccessProbeThreeStates(t *testing.T) {

	// Deterministically test all 3 probe outcomes (granted / not_verified / unknown) without touching ~/Library!
	tmpDir := t.TempDir()
	readable := filepath.Join(tmpDir, "readable.probe")
	if err := os.WriteFile(readable, []byte("unused"), 0o600); err != nil {
		t.Fatal(err)
	}
	if s1, lim1 := probeFullDiskAccessPath(readable); s1 != StateGranted || lim1 == "" {
		t.Fatalf("expected StateGranted on readable probe, got (%q, %q)", s1, lim1)
	}

	missing := filepath.Join(tmpDir, "does_not_exist.probe")
	if s2, _ := probeFullDiskAccessPath(missing); s2 != StateUnknown {
		t.Fatalf("expected StateUnknown on missing probe path, got %q", s2)
	}

	if os.Geteuid() != 0 {
		noPerm := filepath.Join(tmpDir, "noperm.probe")
		if err := os.WriteFile(noPerm, []byte("unused"), 0o000); err != nil {
			t.Fatal(err)
		}
		defer os.Chmod(noPerm, 0o600)
		if s3, _ := probeFullDiskAccessPath(noPerm); s3 != StateNotVerified {
			t.Fatalf("expected StateNotVerified on EPERM probe, got %q", s3)
		}
	}
}
