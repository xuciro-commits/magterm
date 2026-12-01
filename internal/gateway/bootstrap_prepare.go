package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"magterm/internal/engine"
)

// This is called by an already authorized hosting connector. No new remote
// execution channel is acquired here. Source is sensitive and must be sent
// only through that connector, never logged.
type BootstrapPrepareRequest struct {
	Invitation   string                `json:"invitation"`
	Runtime      string                `json:"runtime"`
	Capabilities BootstrapCapabilities `json:"capabilities"`
	Policy       BootstrapPolicy       `json:"policy"`
}
type BootstrapPayload struct {
	BootstrapDecision
	Runtime string `json:"runtime,omitempty"`
	Source  string `json:"source,omitempty"`
}

func PrepareBootstrap(ctx context.Context, dir string, r BootstrapPrepareRequest) (BootstrapPayload, error) {
	v, e := DecodeInvitation(r.Invitation, time.Now())
	if e != nil {
		return BootstrapPayload{}, e
	}
	if r.Runtime != "shell" && r.Runtime != "python" && r.Runtime != "node" {
		return BootstrapPayload{}, errors.New("宿主未提供已授权的执行入口")
	}
	d := PlanInvitationBootstrap(r.Capabilities, r.Policy, v.AssistancePolicy)
	out := BootstrapPayload{BootstrapDecision: d, Runtime: r.Runtime}
	if d.Method == "manual" || d.Method == "host_adapter_required" {
		return out, nil
	}
	inv := engine.DeviceInvite{AssistancePolicy: v.AssistancePolicy, Name: v.Name, Role: v.Role, Code: v.Code, Expires: v.Expires}
	if r.Runtime != "shell" {
		// For interpreter-only delivery, reuse an explicitly authorized native
		// program if it is already present. No package manager, shell escape, or
		// additional interpreter runner is installed.
		if d.Method != "native_existing" {
			out.BootstrapDecision = BootstrapDecision{Method: "host_adapter_required", Reason: "当前宿主需提供已授权的原生程序交付入口或专用执行 API；不尝试绕开限制"}
			return out, nil
		}
		token, _ := json.Marshal(r.Invitation)
		version, _ := json.Marshal(engine.Version)
		args := []string{"magterm", "join", "--invite-stdin"}
		if !v.Temporary() {
			args = append(args, "--background")
		}
		argv, _ := json.Marshal(args)
		switch r.Runtime {
		case "python":
			out.Source = fmt.Sprintf("import subprocess\nversion = subprocess.run(['magterm', '--version'], check=True, stdout=subprocess.PIPE, text=True).stdout.strip()\nif version != %s:\n    raise RuntimeError('Magterm version mismatch; no fallback')\nsubprocess.run(%s, input=%s, text=True, check=True)\n", version, argv, token)
		case "node":
			out.Source = fmt.Sprintf("const cp = require('node:child_process');\nconst version = cp.execFileSync('magterm', ['--version'], {encoding:'utf8'}).trim();\nif (version !== %s) throw Error('Magterm version mismatch; no fallback');\nconst args = %s;\nconst r = cp.spawnSync(args[0], args.slice(1), {input:%s, stdio:['pipe','inherit','inherit']});\nif (r.error || r.status !== 0) throw Error('Magterm join did not complete');\n", version, argv, token)
		}
		return out, nil
	}
	switch d.Method {
	case "native_existing":
		out.Source = deviceBootstrapMode(v.Hub, inv, nil, true)
	case "native_stream", "native_temp_stream":
		a, e := prepareDeviceArtifact(ctx, dir, r.Capabilities.OS, r.Capabilities.Arch, func(string) {})
		if e == nil {
			out.Source = deviceBootstrapArtifact(v.Hub, inv, &a)
			return out, nil
		}
		var network relayDownloadError
		if !errors.As(e, &network) || ctx.Err() != nil {
			return BootstrapPayload{}, e
		}
		r.Capabilities.Stream = false
		out.BootstrapDecision = PlanInvitationBootstrap(r.Capabilities, r.Policy, v.AssistancePolicy)
		if out.Method != "native_download" && out.Method != "native_temp_download" {
			return out, nil
		}
		out.Source = deviceBootstrap(v.Hub, inv)
	case "native_download", "native_temp_download":
		out.Source = deviceBootstrap(v.Hub, inv)
	}
	return out, nil
}
