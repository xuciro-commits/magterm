package gateway

import (
	"context"
	"magterm/internal/engine"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

func TestTopologyReadsDoNotDial(t *testing.T) {
	root, e := engine.Open(t.TempDir())
	if e != nil {
		t.Fatal(e)
	}
	defer root.Close()
	var calls atomic.Int32
	remote := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		switch r.URL.Path {
		case "/api/v1/runtime":
			w.Write([]byte(`{"hostname":"fixture","os":"linux","arch":"arm64"}`))
		case "/api/v1/workspaces":
			w.Write([]byte(`[]`))
		case "/api/v1/nodes":
			w.Write([]byte(`[{"name":"leaf","label":"leaf","mode":"ssh","identity":"fixture-id","online":true,"state":"online"}]`))
		default:
			w.WriteHeader(404)
		}
	}))
	defer remote.Close()
	n, e := root.AddNode(engine.Admin, engine.NodeCreate{Name: "edge", Mode: "direct", URL: remote.URL, Token: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"})
	if e != nil {
		t.Fatal(e)
	}
	s := Server{Store: root}
	ctx := context.Background()
	v, e := s.topology(ctx, engine.Admin)
	if e != nil || calls.Load() != 0 || len(v.Devices) != 2 || v.Devices[1].Online {
		t.Fatal("cold read dialed or invented state", v, e)
	}
	RefreshTopology(ctx, root, "")
	before := calls.Load()
	if before == 0 {
		t.Fatal("worker did not probe")
	}
	for i := 0; i < 100; i++ {
		v, e = s.topology(ctx, engine.Admin)
		if e != nil || len(v.Routed) != 1 || !v.Routed[0].Online {
			t.Fatal(v, e)
		}
	}
	if calls.Load() != before {
		t.Fatal("read performed network I/O")
	}
	if _, e = root.DB.Exec("UPDATE topology_cache SET observed_at=? WHERE gateway=?", time.Now().Add(-engine.FleetStatusTTL-time.Second).UnixMilli(), n.Name); e != nil {
		t.Fatal(e)
	}
	v, e = s.topology(ctx, engine.Admin)
	if e != nil || v.Routed[0].Online || calls.Load() != before {
		t.Fatal("expired state not marked stale", v, e)
	}
}

// Registering an empty pure relay must create a visible carrier observation,
// but never a shell-capable node. Topology remains a read-only projection.
func TestConfiguredRelayVisibleWithoutChildren(t *testing.T) {
	store, e := engine.Open(t.TempDir())
	if e != nil {
		t.Fatal(e)
	}
	defer store.Close()
	var calls atomic.Int32
	remote := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.Write([]byte(`{"role":"magterm-relay","status":"ok","version":"fixture"}`))
	}))
	defer remote.Close()
	s := Server{Store: store}
	ctx := context.Background()
	if _, e = s.saveRelayAddress(ctx, remote.URL); e != nil {
		t.Fatal(e)
	}
	before := calls.Load()
	for i := 0; i < 100; i++ {
		v, e := s.topology(ctx, engine.Admin)
		if e != nil || v.ConfiguredRelay != remote.URL || v.RelayStatus == nil || !v.RelayStatus.Online || v.RelayStatus.Version != "fixture" || len(v.Devices) != 1 || len(v.Routed) != 0 {
			t.Fatal(v, e)
		}
	}
	if calls.Load() != before {
		t.Fatal("topology dialed relay")
	}
	v, e := s.topology(ctx, engine.Principal{Name: "restricted", Grants: engine.ClientGrants{AllowedNodes: []string{"local"}}})
	if e != nil || v.RelayStatus != nil || v.ConfiguredRelay != "" {
		t.Fatal("relay admin configuration leaked", v, e)
	}
	remote.Close()
	RefreshTopology(ctx, store, "")
	v, e = s.topology(ctx, engine.Admin)
	if e != nil || v.RelayStatus == nil || v.RelayStatus.Online || v.RelayStatus.State != "offline" {
		t.Fatal("offline relay disappeared or was marked online", v, e)
	}
	if _, e = s.saveRelayAddress(ctx, ""); e != nil {
		t.Fatal(e)
	}
	v, e = s.topology(ctx, engine.Admin)
	if e != nil || v.RelayStatus != nil || v.ConfiguredRelay != "" {
		t.Fatal("removed relay visible", v, e)
	}
}
