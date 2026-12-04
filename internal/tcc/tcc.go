package tcc

const (
	StateGranted     = "granted"
	StateNotVerified = "not_verified"
	StateUnknown     = "unknown"
)

// PermissionItem describes a single macOS Privacy & Security (TCC) capability
// with explicit three-valued state ("granted" | "not_verified" | "unknown"),
// honest scope limitations, and an allowlisted System Settings pane deep link.
type PermissionItem struct {
	ID          string `json:"id"`
	Title       string `json:"title"`
	Tier        string `json:"tier"`  // "recommended" | "optional_desktop"
	State       string `json:"state"` // "granted" | "not_verified" | "unknown"
	Granted     bool   `json:"granted"`
	CanPrompt   bool   `json:"can_prompt"`
	SettingsURL string `json:"settings_url,omitempty"`
	Purpose     string `json:"purpose"`
	Limitation  string `json:"limitation,omitempty"`
}

// Status describes the native OS process responsibility, bundle signature,
// and conservative read-only permission observations without reading TCC DB
// contents, spawning external runtimes, or mutating OS TCC state.
type Status struct {
	Supported             bool             `json:"supported"`
	Platform              string           `json:"platform"`
	PID                   int              `json:"pid"`
	ResponsiblePID        int              `json:"responsible_pid"`
	ResponsibleExecutable string           `json:"responsible_executable,omitempty"`
	AppBundle             string           `json:"app_bundle,omitempty"`
	SigningIdentifier     string           `json:"signing_identifier,omitempty"`
	TeamIdentifier        string           `json:"team_identifier,omitempty"`
	FullDiskAccess        bool             `json:"full_disk_access"`
	FullDiskAccessState   string           `json:"full_disk_access_state,omitempty"` // "granted" | "not_verified" | "unknown"
	Accessibility         bool             `json:"accessibility"`
	AccessibilityState    string           `json:"accessibility_state,omitempty"`
	ScreenCapture         bool             `json:"screen_capture"`
	ScreenCaptureState    string           `json:"screen_capture_state,omitempty"`
	DesktopReady          bool             `json:"desktop_ready"`
	Requested             bool             `json:"requested"`
	OpenedSettingsURL     string           `json:"opened_settings_url,omitempty"`
	Items                 []PermissionItem `json:"items,omitempty"`
}

const (
	SettingsURLFullDiskAccess = "x-apple.systempreferences:com.apple.preference.security?Privacy_AllFiles"
	SettingsURLAccessibility  = "x-apple.systempreferences:com.apple.preference.security?Privacy_Accessibility"
	SettingsURLScreenCapture  = "x-apple.systempreferences:com.apple.preference.security?Privacy_ScreenCapture"
)

// SettingsURL maps a canonical or shorthand permission key onto an allowlisted
// macOS System Settings Privacy deep link.
func SettingsURL(item string) (string, bool) {
	switch item {
	case "full_disk_access", "fda", "all_files":
		return SettingsURLFullDiskAccess, true
	case "accessibility", "ax":
		return SettingsURLAccessibility, true
	case "screen_capture", "screen_recording", "screen":
		return SettingsURLScreenCapture, true
	default:
		return "", false
	}
}

func boolToVerifiedState(ok bool) string {
	if ok {
		return StateGranted
	}
	return StateNotVerified
}
