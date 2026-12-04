package tcc

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestInspectConservativeThreeStateContract(t *testing.T) {
	st, err := Inspect(false)
	if err != nil {
		t.Fatalf("Inspect(false) failed: %v", err)
	}
	if st.PID <= 0 || st.ResponsiblePID <= 0 {
		t.Fatalf("unexpected PID values: %+v", st)
	}
	if st.Requested {
		t.Fatalf("read-only Inspect(false) must never set Requested=true")
	}

	for _, tc := range []struct {
		key  string
		want string
		ok   bool
	}{
		{"full_disk_access", SettingsURLFullDiskAccess, true},
		{"fda", SettingsURLFullDiskAccess, true},
		{"accessibility", SettingsURLAccessibility, true},
		{"screen_capture", SettingsURLScreenCapture, true},
		{"screen_recording", SettingsURLScreenCapture, true},
		{"arbitrary://evil", "", false},
	} {
		got, ok := SettingsURL(tc.key)
		if ok != tc.ok || got != tc.want {
			t.Fatalf("SettingsURL(%q) = (%q, %v), want (%q, %v)", tc.key, got, ok, tc.want, tc.ok)
		}
	}

	if runtime.GOOS == "darwin" {
		if !st.Supported || len(st.Items) != 3 {
			t.Fatalf("expected 3 items on darwin, got %+v", st)
		}
		for _, it := range st.Items {
			switch it.State {
			case StateGranted, StateNotVerified, StateUnknown:
			default:
				t.Fatalf("unexpected state %q on item %+v", it.State, it)
			}
			if it.Granted != (it.State == StateGranted) {
				t.Fatalf("Granted bool inconsistent with State on %+v", it)
			}
			if !strings.HasPrefix(it.SettingsURL, "x-apple.systempreferences:com.apple.preference.security?Privacy_") {
				t.Fatalf("unexpected settings_url on %+v", it)
			}
		}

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
}
