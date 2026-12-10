package gateway

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"magterm/internal/authinit"
	"magterm/internal/engine"
)

func TestDiscoveryFirstReadinessMatrix(t *testing.T) {
	for _, tc := range []struct {
		name, os, desktop, perm, state, last, want string
		tools, request, legacy                     bool
	}{
		{"ready", "windows", "ready", "screen_capture", "granted", "", "ready", true, false, false},
		{"old", "darwin", "", "", "", "", "not_verified", false, false, true},
		{"no-tool", "windows", "ready", "screen_capture", "granted", "", "absent", false, false, false},
		{"request", "darwin", "not_verified", "screen_capture", "not_verified", "", "permission_missing", true, true, false},
		{"selfcheck-failed", "darwin", "not_verified", "screen_capture", "not_verified", "selfcheck_failed", "not_verified", true, true, false},
		{"restart", "darwin", "not_verified", "screen_capture", "pending_restart", "", "not_verified", true, true, false},
		{"lock", "darwin", "locked", "screen_capture", "granted", "", "unsupported", true, false, false},
		{"headless", "linux", "unsupported", "screen_capture", "granted", "", "unsupported", true, false, false},
		{"wayland", "linux", "wayland", "screen_capture", "granted", "", "unsupported", true, false, false},
		{"unknown-lock", "darwin", "not_verified", "screen_capture", "granted", "", "not_verified", true, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rt := &engine.RuntimeSummary{OS: tc.os, Authorization: &authinit.Status{Items: []authinit.Item{{ID: tc.perm, State: tc.state, CanRequest: tc.request, LastResult: tc.last}}}}
			if !tc.legacy {
				rt.NativeTools = &authinit.NativeTools{Capture: tc.tools, Desktop: tc.desktop}
			}
			n := discoveryNode{rt, discoveryReady}
			g, _ := nativeGuideByID("native-screen")
			if f := nativeFact(n, g); f.state != tc.want {
				t.Fatalf("got %+v, want %s", f, tc.want)
			}
			items := nativeCatalogItems("test", n)
			if items[0].Layer != "environment" || items[0].State != tc.want {
				t.Fatal(items[0])
			}
			if tc.want != "ready" && strings.HasPrefix(items[0].Call, "exec(") {
				t.Fatal("unverified direct action", items[0].Call)
			}
		})
	}
	g, _ := nativeGuideByID("native-screen")
	if f := nativeFact(discoveryNode{state: discoveryStale}, g); f.state != discoveryStale {
		t.Fatal(f)
	}
}

func TestDiscoveryFirstScopedSearch(t *testing.T) {
	s, e := engine.Open(t.TempDir())
	if e != nil {
		t.Fatal(e)
	}
	defer s.Close()
	_, e = s.AddWorkspace(engine.Admin, engine.Workspace{Name: "test", Root: t.TempDir()})
	if e != nil {
		t.Fatal(e)
	}
	_, e = s.NewClient(engine.Admin, "tester", "test")
	if e != nil {
		t.Fatal(e)
	}
	p := engine.Principal{Name: "tester", Workspace: "test"}
	ctx := context.Background()
	items, e := catalogItemsForQuery(ctx, s, p, catalogRequest{Node: "local", Query: "截图"})
	if e != nil {
		t.Fatal(e)
	}
	found := false
	for _, it := range items {
		if it.ID == catalogID("builtin", "local", "native-screen") {
			found = true
			if it.Layer != "environment" {
				t.Fatal(it)
			}
		}
	}
	if !found {
		t.Fatal("native guide missing")
	}
	if _, e = observeDiscoveryNode(ctx, s, p, "forbidden"); !errors.Is(e, engine.ErrDenied) {
		t.Fatalf("unauthorized target: %v", e)
	}
	for _, tc := range []struct{ query, want string }{
		{"验证码", "human.ask"},
		{"主人发消息提醒协助", "human.ask"},
		{"复用项目能力", "catalog.search"},
	} {
		rep, e := catalogSearch(ctx, s, p, catalogRequest{Query: tc.query, Limit: 5})
		if e != nil {
			t.Fatal(e)
		}
		page := decodeCatalogPage(t, rep)
		if len(page.Items) == 0 || page.Items[0].ID != tc.want {
			t.Errorf("query %q expected %s, got %+v", tc.query, tc.want, page.Items)
		}
	}
	grants := engine.DefaultClientGrants()
	grants.AllowedNodes = []string{}
	if e = s.EditClientWithGrants(engine.Admin, p.Name, p.Name, p.Workspace, &grants); e != nil {
		t.Fatal(e)
	}
	if _, e = observeDiscoveryNode(ctx, s, p, "local"); !errors.Is(e, engine.ErrDenied) {
		t.Fatalf("revoked target: %v", e)
	}

	p.Delegated = true
	if _, e = observeDiscoveryNode(ctx, s, p, "local"); !errors.Is(e, engine.ErrDenied) {
		t.Fatalf("delegated target: %v", e)
	}
	if wantsNativeDiscovery("一个无关问题", "") {
		t.Fatal("unsolicited observation")
	}
	if !wantsNativeDiscovery("请帮我截图", "") {
		t.Fatal("missed context")
	}
}

func TestDiscoveryOfflineNodeHasNoNativeAction(t *testing.T) {
	s, err := engine.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	endpoint := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer endpoint.Close()
	node, err := s.AddNode(engine.Admin, engine.NodeCreate{Name: "offline-fixture", Mode: "direct", URL: endpoint.URL, Token: "fixture-only"})
	if err != nil {
		t.Fatal(err)
	}
	d := Local(s, engine.Admin)
	ctx := context.Background()
	page := decodeCatalogPage(t, reliabilityCall(t, d, ctx, "nodes", map[string]any{
		"action": "search", "node": node.Name, "query": "启动应用",
	}))
	id := catalogID("builtin", node.Name, "native-launch")
	if len(page.Items) == 0 || page.Items[0].ID != id || page.Items[0].State != "offline" || !strings.HasPrefix(page.Items[0].Call, "nodes(") {
		t.Fatalf("offline node was not identified before execution: %+v", page.Items)
	}
	rep := reliabilityCall(t, d, ctx, "nodes", map[string]any{"action": "inspect", "node": node.Name, "id": id})
	if rep.Structured["state"] != "offline" || !strings.Contains(rep.Text, "连接恢复") || strings.Contains(rep.Text, "exec(") {
		t.Fatalf("offline response suggests an execution path: %s", rep.Text)
	}
}

func TestDiscoveryBuiltinReadyPreservedWithoutOverDowngrade(t *testing.T) {
	s, e := engine.Open(t.TempDir())
	if e != nil {
		t.Fatal(e)
	}
	defer s.Close()
	_, e = s.AddWorkspace(engine.Admin, engine.Workspace{Name: "test", Root: t.TempDir()})
	if e != nil {
		t.Fatal(e)
	}
	_, e = s.NewClient(engine.Admin, "tester", "test")
	if e != nil {
		t.Fatal(e)
	}
	for _, id := range []string{"glass", "cua-driver"} {
		if e = s.SetCapabilityBinding(engine.Admin, id, "local", true); e != nil {
			t.Fatal(e)
		}
		if e = s.UpdateCapabilityProbe(engine.Admin, id, "local", "ready", "1.0"); e != nil {
			t.Fatal(e)
		}
	}
	grants := engine.DefaultClientGrants()
	if e = s.EditClientWithGrants(engine.Admin, "tester", "tester", "test", &grants); e != nil {
		t.Fatal(e)
	}
	if e = s.SetCapabilityGrant(engine.Admin, "tester", "cua-driver", "local", true); e != nil {
		t.Fatal(e)
	}
	p := engine.Principal{Name: "tester", Workspace: "test"}
	ctx := context.Background()

	// Unscoped search (n == nil): probed ready non-TCC builtin stays ready with direct exec Call,
	// while cua-driver stays not_verified (independent TCC subject) with inspect Call.
	items, e := catalogItemsForQuery(ctx, s, p, catalogRequest{Query: "glass"})
	if e != nil {
		t.Fatal(e)
	}
	var sawGlass, sawCua bool
	for _, it := range items {
		if it.ID == catalogID("builtin", "local", "glass") {
			sawGlass = true
			if it.State != discoveryReady || !strings.HasPrefix(it.Call, "exec(") {
				t.Fatalf("ready glass over-downgraded without node observation: %+v", it)
			}
		}
		if it.ID == catalogID("builtin", "local", "cua-driver") && resolveCuaBinary() != "" {
			sawCua = true
			if it.State != discoveryUnverified || !strings.HasPrefix(it.Call, "nodes(") {
				t.Fatalf("cua-driver must require independent TCC verification: %+v", it)
			}
		}
	}
	if !sawGlass {
		t.Fatal("missing glass builtin item")
	}
	_ = sawCua

	// Node-scoped search (observation != nil): ready glass keeps direct exec Call too.
	scoped, e := catalogItemsForQuery(ctx, s, p, catalogRequest{Node: "local", Query: "glass"})
	if e != nil {
		t.Fatal(e)
	}
	for _, it := range scoped {
		if it.ID == catalogID("builtin", "local", "glass") {
			if it.State != discoveryReady || !strings.HasPrefix(it.Call, "exec(") {
				t.Fatalf("scoped ready glass lost direct exec Call: %+v", it)
			}
		}
	}
}
