package gateway

import (
	"context"
	"errors"
	"magterm/internal/authinit"
	"magterm/internal/engine"
	"os"
	"strings"
	"testing"
	"time"
)

func TestStaleCUARecoveryProjection(t *testing.T) {
	v := capabilityView{Descriptor: CapabilityDescriptor{ID: "cua-driver"}, CapabilityBinding: engine.CapabilityBinding{ID: "cua-driver", Node: "local", Enabled: true, State: "stale"}, ProxyAllowed: true, ShellAllowed: true}
	// Descriptor and binding have separate fields; the real view constructor
	// fills both, exactly as in capabilityViews.
	fresh := discoveryNode{state: discoveryReady, runtime: &engine.RuntimeSummary{OS: "darwin", NativeTools: &authinit.NativeTools{CUA: true, CUAProxy: true}}}
	if f := projectCapabilityState(v, &fresh); f.state != discoveryUnverified {
		t.Fatalf("fresh executable observation did not recover stale binding: %+v", f)
	}
	if f := projectCapabilityState(v, &discoveryNode{state: discoveryReady}); f.state != discoveryStale {
		t.Fatalf("legacy evidence must remain stale: %+v", f)
	}
	if f := projectCapabilityState(v, &discoveryNode{state: discoveryStale}); f.state != discoveryStale {
		t.Fatalf("offline must remain stale: %+v", f)
	}
	fresh.runtime.NativeTools.CUAProxy = false
	if f := projectCapabilityState(v, &fresh); f.state != discoveryUnsupported {
		t.Fatalf("pure endpoint must not advertise proxy: %+v", f)
	}
	v.ProxyAllowed = false
	if f := projectCapabilityState(v, &fresh); f.state != discoveryPermission {
		t.Fatalf("grant revoked: %+v", f)
	}
}

func TestStaleCUAInspectUsesGrantedReadOnlyDirectory(t *testing.T) {
	installMockCuaBinary(t)
	assertStaleCUADirectory(t)
}

func TestStaleCUALiveReadOnlyDirectory(t *testing.T) {
	if os.Getenv("MAGTERM_TEST_LIVE_CUA_DIRECTORY") != "1" {
		t.Skip("requires installed CUA; explicit read-only probe")
	}
	if resolveCuaBinary() == "" {
		t.Fatal("CUA executable unavailable")
	}
	assertStaleCUADirectory(t)
}

func assertStaleCUADirectory(t *testing.T) {
	t.Helper()
	s, err := engine.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if _, err = s.AddWorkspace(engine.Admin, engine.Workspace{Name: "shell", Root: t.TempDir()}); err != nil {
		t.Fatal(err)
	}
	if _, err = s.NewClient(engine.Admin, "agent", "shell"); err != nil {
		t.Fatal(err)
	}
	p := engine.Principal{Name: "agent", Workspace: "shell", Grants: engine.ClientGrants{AllowedNodes: []string{"local"}}}
	if err = s.SetCapabilityGrant(engine.Admin, "agent", "cua-driver", "local", true); err != nil {
		t.Fatal(err)
	}
	if err = s.UpdateCapabilityProbe(engine.Admin, "cua-driver", "local", "ready", "old"); err != nil {
		t.Fatal(err)
	}
	// Manipulate only this disposable test store's age.
	old := time.Now().Add(-48 * time.Hour).UnixMilli()
	if _, err = s.DB.Exec("UPDATE capability_bindings SET checked_at=? WHERE capability='cua-driver' AND node='local'", old); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	r, err := catalogInspect(ctx, s, p, catalogRequest{Action: "inspect", ID: catalogID("builtin", "local", "cua-driver")})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(r.Text, "state=not_verified") || !strings.Contains(r.Text, "operations=") || !strings.Contains(r.Text, "run_steps") {
		t.Fatalf("granted stale proxy did not enumerate real directory: %s", r.Text)
	}
	if strings.Contains(r.Text, "state=ready") {
		t.Fatal("directory probe fabricated system permission")
	}
	bindings, err := s.CapabilityBindings()
	if err != nil {
		t.Fatal(err)
	}
	for _, b := range bindings {
		if b.ID == "cua-driver" && b.Node == "local" && b.CheckedAt != old {
			t.Fatal("nonadmin probe mutated binding")
		}
	}
	if err = s.SetCapabilityGrant(engine.Admin, "agent", "cua-driver", "local", false); err != nil {
		t.Fatal(err)
	}
	if _, err = catalogInspect(ctx, s, p, catalogRequest{Action: "inspect", ID: catalogID("builtin", "local", "cua-driver")}); !errors.Is(err, engine.ErrDenied) {
		t.Fatalf("revoked grant unexpectedly enumerated: %v", err)
	}
}
