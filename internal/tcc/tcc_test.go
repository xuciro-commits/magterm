package tcc

import (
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

	}
}
