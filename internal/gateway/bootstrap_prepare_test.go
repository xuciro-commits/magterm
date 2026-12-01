package gateway

import (
	"context"
	"magterm/internal/engine"
	"strings"
	"testing"
	"time"
)

func TestTemporaryBootstrapNegotiation(t *testing.T) {
	inv := engine.DeviceInvite{Name: "test", Role: "terminal", Code: strings.Repeat("a", 48), Expires: time.Now().Add(time.Minute).UnixMilli(), AssistancePolicy: engine.AssistancePolicy{Lifetime: "once"}}
	tok := EncodeInvitation("https://example.test", inv)
	c := BootstrapCapabilities{OS: "linux", Arch: "amd64", Stream: true, Download: true}
	for _, tc := range []struct {
		p      BootstrapPolicy
		method string
	}{
		{BootstrapPolicy{Native: true, Install: true, Stream: true}, "manual"},
		{BootstrapPolicy{Native: true, Stage: true, Stream: true}, "native_temp_stream"},
		{BootstrapPolicy{Native: true, Stage: true, Download: true}, "native_temp_download"},
		{BootstrapPolicy{HostAdapter: true}, "host_adapter_required"},
	} {
		if got := PlanInvitationBootstrap(c, tc.p, inv.AssistancePolicy); got.Method != tc.method {
			t.Fatal(got)
		}
	}
	for _, runtime := range []string{"shell", "python", "node"} {
		p, e := PrepareBootstrap(context.Background(), t.TempDir(), BootstrapPrepareRequest{Invitation: tok, Runtime: runtime, Capabilities: BootstrapCapabilities{NativeReady: true}, Policy: BootstrapPolicy{Native: true}})
		if e != nil || p.Method != "native_existing" || !strings.Contains(p.Source, "join") || strings.Contains(p.Source, "join --background") {
			t.Fatal("temporary source", runtime, e)
		}
		p, e = PrepareBootstrap(context.Background(), t.TempDir(), BootstrapPrepareRequest{Invitation: tok, Runtime: runtime, Capabilities: BootstrapCapabilities{NativeReady: true}, Policy: BootstrapPolicy{HostAdapter: true}})
		if e != nil || p.Method != "host_adapter_required" || p.Source != "" {
			t.Fatal("denied native fallback", runtime, e)
		}
	}
}
