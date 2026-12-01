package gateway

import (
	"context"
	"errors"
	"strings"

	"magterm/internal/engine"
)

// The caller has already explicitly authorized SSH setup on this device.
// Probe only in that same execution context; never treat a denied execution
// as permission to try a different interpreter or install mechanism.
func deviceBootstrapProbe() string {
	return "version=" + shellWord(engine.Version) + "\n" + `set -eu
bin=$(command -v magterm 2>/dev/null || true)
if [ -z "$bin" ] && [ -x "$HOME/.local/bin/magterm" ]; then bin="$HOME/.local/bin/magterm"; fi
if [ -z "$bin" ] && [ -x /Applications/Magterm.app/Contents/MacOS/magterm ]; then bin=/Applications/Magterm.app/Contents/MacOS/magterm; fi
if [ -n "$bin" ]; then
  actual=$("$bin" --version) || exit 1
  if [ "$actual" = "$version" ]; then printf 'MAGTERM_BOOTSTRAP:existing\n'; exit 0; fi
fi
os=$(uname -s | tr '[:upper:]' '[:lower:]')
case "$os" in linux|darwin) ;; *) exit 1;; esac
case "$(uname -m)" in arm64|aarch64) arch=arm64;; x86_64|amd64) arch=amd64;; *) exit 1;; esac
for tool in openssl tar awk mktemp install mkdir; do command -v "$tool" >/dev/null || exit 1; done
if ! command -v sha256sum >/dev/null && ! command -v shasum >/dev/null; then exit 1; fi
transfer=no; download=no
if command -v base64 >/dev/null; then transfer=yes; fi
if command -v curl >/dev/null; then download=yes; fi
printf 'MAGTERM_BOOTSTRAP:%s:%s:%s:%s\n' "$os" "$arch" "$transfer" "$download"
`
}

type deviceBootstrapPlan struct {
	existing           bool
	os, arch           string
	transfer, download bool
}

func parseDeviceBootstrapPlan(out string) (deviceBootstrapPlan, error) {
	var found *deviceBootstrapPlan
	for _, line := range strings.Split(out, "\n") {
		raw, ok := strings.CutPrefix(line, "MAGTERM_BOOTSTRAP:")
		if !ok {
			continue
		}
		if found != nil {
			return deviceBootstrapPlan{}, errors.New("目标返回多个安装能力结果，不自动接入")
		}
		if raw == "existing" {
			v := deviceBootstrapPlan{existing: true}
			found = &v
			continue
		}
		p := strings.Split(raw, ":")
		if len(p) != 4 || (p[0] != "linux" && p[0] != "darwin") || (p[1] != "amd64" && p[1] != "arm64") || (p[2] != "yes" && p[2] != "no") || (p[3] != "yes" && p[3] != "no") {
			return deviceBootstrapPlan{}, errors.New("目标返回不支持的安装能力")
		}
		v := deviceBootstrapPlan{os: p[0], arch: p[1], transfer: p[2] == "yes", download: p[3] == "yes"}
		found = &v
	}
	if found != nil {
		return *found, nil
	}
	return deviceBootstrapPlan{}, errors.New("目标未返回有效的安装能力；请确认宿主授权与可执行环境")
}

func (s Server) bootstrapSSHDevice(ctx context.Context, n engine.NodeCreate, password, hub string, inv engine.DeviceInvite) error {
	out, e := runSSHSetupOutput(ctx, n, password, deviceBootstrapProbe(), false, func(string) {})
	if e != nil {
		return errors.New("目标环境探测失败或执行被拒绝；请人工确认，不自动尝试其他执行入口")
	}
	plan, e := parseDeviceBootstrapPlan(out)
	if e != nil {
		return e
	}
	// An explicitly authorized SSH installer may run a native program and
	// deliver verified release files over the same connection.
	caps := BootstrapCapabilities{NativeReady: plan.existing, OS: plan.os, Arch: plan.arch, Stream: plan.transfer, Download: plan.download}
	policy := BootstrapPolicy{Native: true, Install: true, Stream: true, Download: true}
	decision := PlanBootstrap(caps, policy)
	if decision.Method == "native_existing" {
		return runSSHSetup(ctx, n, password, deviceBootstrapMode(hub, inv, nil, true))
	}
	if decision.Method == "native_stream" {
		a, e := prepareDeviceArtifact(ctx, s.Store.Dir, plan.os, plan.arch, func(string) {})
		if e == nil {
			return runSSHSetup(ctx, n, password, deviceBootstrapArtifact(hub, inv, &a))
		}
		var network relayDownloadError
		if !errors.As(e, &network) || ctx.Err() != nil {
			return e
		}
	}
	caps.Stream = false
	if PlanBootstrap(caps, policy).Method == "native_download" {
		return runSSHSetup(ctx, n, password, deviceBootstrap(hub, inv))
	}
	return errors.New("没有可用的已授权制品交付方式；请宿主提供受信执行器或允许的安装通道")
}
