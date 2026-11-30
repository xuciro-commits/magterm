package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"magterm/internal/engine"
	"magterm/internal/gateway"
)

func TestWaitGatewayVersion(t *testing.T) {
	var calls atomic.Int32
	h := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		v := map[string]string{"status": "ok", "version": engine.Version, "protocol_version": gateway.ProtocolVersion, "catalog_hash": gateway.ProtocolCatalogHash(false)}
		if calls.Add(1) == 1 {
			v["catalog_hash"] = "stale"
		}
		_ = json.NewEncoder(w).Encode(v)
	}))
	defer h.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if e := waitGatewayVersion(ctx, h.URL); e != nil {
		t.Fatal(e)
	}
	if calls.Load() < 2 {
		t.Fatal("accepted stale catalog")
	}
}
func TestWaitGatewayVersionRejectsOldDaemon(t *testing.T) {
	h := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]string{"status": "ok", "version": "0.8.4"})
	}))
	defer h.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	if e := waitGatewayVersion(ctx, h.URL); e == nil {
		t.Fatal("accepted old daemon")
	}
}
