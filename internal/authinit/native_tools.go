package authinit

import (
	"os"
	"os/exec"
	"runtime"
	"strings"
)

// NativeTools contains only bounded, fixed executable availability probes.
// It does not invoke programs, request permissions or install dependencies.
// A nil pointer on an older endpoint means unobserved, not absent.
type NativeTools struct {
	CUA      bool   `json:"cua"`
	Browser  bool   `json:"browser"`
	Capture  bool   `json:"capture"`
	Input    bool   `json:"input"`
	Launch   bool   `json:"launch"`
	Desktop  string `json:"desktop,omitempty"`
	CUAProxy bool   `json:"cua_proxy"`
}

func ObserveNativeTools(proxy bool) *NativeTools {
	has := func(names ...string) bool {
		for _, name := range names {
			if _, err := exec.LookPath(name); err == nil {
				return true
			}
		}
		return false
	}
	hasFile := func(p string) bool {
		st, err := os.Stat(p)
		return err == nil && !st.IsDir()
	}
	t := &NativeTools{
		CUAProxy: proxy,
		Desktop:  desktopSessionState(),
		Browser:  has("agent-browser", "agent-browser.exe", "agent-browser.cmd", "/opt/homebrew/bin/agent-browser", "/usr/local/bin/agent-browser"),
	}
	if env := strings.TrimSpace(os.Getenv("MAGTERM_CUA_BIN")); env != "" {
		t.CUA = hasFile(env)
	} else if runtime.GOOS == "darwin" {
		t.CUA = has("cua-driver", "/opt/homebrew/bin/cua-driver", "/usr/local/bin/cua-driver", "/Applications/CuaDriver.app/Contents/MacOS/cua-driver")
	}
	switch runtime.GOOS {
	case "darwin":
		t.Capture = has("/usr/sbin/screencapture")
		t.Input = has("/usr/bin/osascript")
		t.Launch = has("/usr/bin/open", "/bin/launchctl")
	case "windows":
		t.Capture = has("powershell.exe")
		t.Input = has("powershell.exe")
		t.Launch = has("powershell.exe")
	case "linux":
		t.Capture = has("xwd")
		t.Input = has("xdotool")
		t.Launch = has("systemd-run", "xdg-open")
	}
	return t
}
