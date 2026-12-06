package relay

import (
	"context"
	"crypto/tls"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func waitWarmFixture(t *testing.T, label string, ok func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !ok() {
		if time.Now().After(deadline) {
			t.Fatalf("timeout waiting for %s", label)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestMCPWarmStreamsCompatibilityIsolationCancellation(t *testing.T) {
	h := NewHubWithCapacity(16)
	raw := h.HTTPHandler("warm-test")
	var legacyPub atomic.Value
	legacyPub.Store("")
	// Simulate reverse dial setup latency without relying on the actual WAN.
	managed, err := OpenManagedTLS(filepath.Join(t.TempDir(), "relay-tls"))
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v2/mcp-stream" {
			time.Sleep(100 * time.Millisecond)
		}
		if r.URL.Path == "/v2/mcp-ingress" && r.Header.Get("X-Magterm-Ctrl-Pub") == legacyPub.Load().(string) {
			// An old relay ignores negotiation; the client must still use cold tickets.
			r.Header.Del("X-Magterm-MCP-Warm")
		}
		raw.ServeHTTP(w, r)
	}))
	srv.Listener = tls.NewListener(srv.Listener, managed.Config())
	srv.Start()
	srv.URL = strings.Replace(srv.URL, "http:", "https:", 1)
	defer srv.Close()
	addr := srv.URL + "#" + managed.Pin()
	keyA, err := LoadOrCreateFabricKey("")
	if err != nil {
		t.Fatal(err)
	}
	keyB, err := LoadOrCreateFabricKey("")
	if err != nil {
		t.Fatal(err)
	}
	legacyPub.Store(keyB.PubHex)
	defer legacyPub.Store("")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	pollStarted := make(chan struct{}, 1)
	pollCanceled := make(chan struct{}, 1)
	var writes atomic.Int64
	makeHandler := func(marker string) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/m/api/notice-wait" {
				pollStarted <- struct{}{}
				<-r.Context().Done()
				pollCanceled <- struct{}{}
				return
			}
			if r.Method == http.MethodPost {
				writes.Add(1)
			}
			if r.Header.Get("Authorization") != "Bearer fixture-"+marker {
				http.Error(w, "unauthorized", 401)
				return
			}
			_, _ = io.WriteString(w, marker)
		})
	}
	go RunMCPIngressClient(ctx, addr, keyA, makeHandler("A"), nil)
	go RunMCPIngressClient(ctx, addr, keyB, makeHandler("B"), nil)
	waitWarmFixture(t, "two ingresses and two prewarmed slots", func() bool { return h.OnlineMCPIngresses() == 2 && h.mcpWarmReady.Load() == 2 })
	hc := &http.Client{Timeout: 5 * time.Second, Transport: &http.Transport{TLSClientConfig: &tls.Config{InsecureSkipVerify: true}}}
	defer hc.CloseIdleConnections()
	endpoint := func(key FabricKey, p string) string { return srv.URL + "/m/" + MCPIngressID(key.PubHex) + "/api/" + p }
	call := func(key FabricKey, marker, method, op, auth string) (int, string, time.Duration) {
		t.Helper()
		r, _ := http.NewRequest(method, endpoint(key, op), nil)
		r.Header.Set("Authorization", auth)
		start := time.Now()
		res, err := hc.Do(r)
		if err != nil {
			t.Fatal(err)
		}
		b, err := io.ReadAll(res.Body)
		res.Body.Close()
		if err != nil {
			t.Fatal(err)
		}
		if res.StatusCode == 200 && string(b) != marker {
			t.Fatalf("cross-ingress result: %q != %q", b, marker)
		}
		return res.StatusCode, res.Header.Get("Server-Timing"), time.Since(start)
	}
	code, mode, warmLatency := call(keyA, "A", "POST", "status", "Bearer fixture-A")
	if code != 200 || !strings.Contains(mode, "desc=warm") || writes.Load() != 1 {
		t.Fatal(code, mode, writes.Load())
	}
	code, mode, coldLatency := call(keyB, "B", "GET", "status", "Bearer fixture-B")
	if code != 200 || !strings.Contains(mode, "desc=cold") {
		t.Fatal(code, mode)
	}
	t.Logf("TLS loopback + artificial 100ms reverse setup: warm=%s cold=%s", warmLatency, coldLatency)
	code, _, _ = call(keyA, "A", "GET", "status", "Bearer fixture-B")
	if code != 401 {
		t.Fatal("authorization crossed ingress", code)
	}
	waitWarmFixture(t, "warm refill", func() bool { return h.mcpWarmReady.Load() == 2 })
	pollCtx, pollCancel := context.WithCancel(ctx)
	defer pollCancel()
	req, _ := http.NewRequestWithContext(pollCtx, "GET", endpoint(keyA, "notice-wait"), nil)
	pollDone := make(chan struct{})
	go func() {
		defer close(pollDone)
		res, _ := hc.Do(req)
		if res != nil {
			res.Body.Close()
		}
	}()
	select {
	case <-pollStarted:
	case <-time.After(3 * time.Second):
		t.Fatal("poll not delivered")
	}
	code, _, _ = call(keyA, "A", "GET", "status", "Bearer fixture-A")
	if code != 200 {
		t.Fatal("long poll blocked other request", code)
	}
	pollCancel()
	select {
	case <-pollCanceled:
	case <-time.After(3 * time.Second):
		t.Fatal("poll context not canceled")
	}
	<-pollDone
	cancel()
	waitWarmFixture(t, "all upgraded connections reclaimed", func() bool {
		return h.ConnectionCount() == 0 && h.mcpWarmReady.Load() == 0 && h.OnlineMCPIngresses() == 0
	})
	h.mu.Lock()
	defer h.mu.Unlock()
	if len(h.mcpStreams) != 0 || len(h.mcpWarmBudget) != 0 {
		t.Fatal("reverse tickets or budget leaked", len(h.mcpStreams), len(h.mcpWarmBudget))
	}
}
