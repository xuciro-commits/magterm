package gateway

import (
	"errors"
	"magterm/internal/engine"
)

// BootstrapProbeSource is intentionally observation-only. A hosting platform
// chooses the probe for the runtime it has explicitly exposed. Presence of a
// module or executable is not an authorization or proof it may be run.
func BootstrapProbeSource(runtime string) (string, error) {
	switch runtime {
	case "shell":
		return `set -eu
yesno(){ if command -v "$1" >/dev/null 2>&1; then printf true; else printf false; fi; }
printf '{"runtime":"shell","shell":true,"python":%s,"node":%s,"native_candidate":%s,"network":"unknown","policy":"unknown"}\n' "$(yesno python3)" "$(yesno node)" "$(yesno magterm)"
`, nil
	case "python":
		return `import json, platform
print(json.dumps({"runtime":"python","os":platform.system().lower(),"arch":platform.machine(),"python":True,"network":"unknown","policy":"unknown"}))
`, nil
	case "node":
		return `console.log(JSON.stringify({runtime:"node",os:process.platform,arch:process.arch,node:true,network:"unknown",policy:"unknown"}))
`, nil
	default:
		return "", errors.New("宿主未提供支持的探测入口（shell/python/node）")
	}
}

// The source report and host policy are separate. Only an affirmative grant
// permits a native execution or installation; a denied grant never falls back
// to another runtime. Host adapters are not reported as installed runners.
type BootstrapCapabilities struct {
	NativeReady bool   `json:"native_ready"`
	OS          string `json:"os"`
	Arch        string `json:"arch"`
	Stream      bool   `json:"stream"`
	Download    bool   `json:"download"`
}
type BootstrapPolicy struct {
	Native      bool `json:"native"`
	Install     bool `json:"install"`
	Stream      bool `json:"stream"`
	Download    bool `json:"download"`
	HostAdapter bool `json:"host_adapter"`
	Stage       bool `json:"stage"`
}
type BootstrapDecision struct {
	Method string `json:"method"`
	Reason string `json:"reason,omitempty"`
}

func PlanBootstrap(c BootstrapCapabilities, p BootstrapPolicy) BootstrapDecision {
	return PlanInvitationBootstrap(c, p, engine.AssistancePolicy{})
}

// Temporary staging is distinct from permission to install permanently.
// A source-only host that cannot execute native code requires its own
// authorized execution API adapter; do not try another runtime to evade it.
func PlanInvitationBootstrap(c BootstrapCapabilities, p BootstrapPolicy, life engine.AssistancePolicy) BootstrapDecision {
	if p.Native && c.NativeReady {
		return BootstrapDecision{Method: "native_existing"}
	}
	deliveryAllowed := p.Install
	if life.Temporary() {
		deliveryAllowed = p.Stage
	}
	if p.Native && deliveryAllowed && (c.OS == "linux" || c.OS == "darwin") && (c.Arch == "amd64" || c.Arch == "arm64") {
		if p.Stream && c.Stream {
			if life.Temporary() {
				return BootstrapDecision{Method: "native_temp_stream"}
			}
			return BootstrapDecision{Method: "native_stream"}
		}
		if p.Download && c.Download {
			if life.Temporary() {
				return BootstrapDecision{Method: "native_temp_download"}
			}
			return BootstrapDecision{Method: "native_download"}
		}
	}
	if p.HostAdapter {
		return BootstrapDecision{Method: "host_adapter_required", Reason: "宿主须提供已授权的执行接口；当前未建立解释器执行适配器"}
	}
	return BootstrapDecision{Method: "manual", Reason: "没有匹配的已授权执行与交付能力"}
}
