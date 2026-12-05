package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"magterm/internal/engine"
	"magterm/internal/gateway"
	"magterm/internal/mcp"
)

type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func TestAsyncMCPObserverNonBlockingBoundedAndVisibleDrops(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	entered := make(chan struct{})
	var enteredOnce sync.Once
	var errOut lockedBuffer
	var calls atomic.Int32
	obs := newAsyncMCPObserver(ctx, &errOut, func(obsCtx context.Context, _ string, _ bool) error {
		calls.Add(1)
		enteredOnce.Do(func() { close(entered) })
		<-obsCtx.Done()
		return obsCtx.Err()
	})

	// Enqueue first item and deterministically wait until worker enters callback.
	obs.Enqueue(context.Background(), "tools/call", false)
	select {
	case <-entered:
	case <-time.After(time.Second):
		t.Fatal("observer worker did not enter callback")
	}

	start := time.Now()
	for i := 0; i < asyncObserveQueueCap+5; i++ {
		obs.Enqueue(context.Background(), "tools/call", false)
	}
	if elapsed := time.Since(start); elapsed > 50*time.Millisecond {
		t.Fatalf("Enqueue blocked hot path: %v", elapsed)
	}
	if obs.dropped.Load() != 5 {
		t.Fatalf("expected exactly 5 backpressure drops, got %d", obs.dropped.Load())
	}

	cancel()
	waitStart := time.Now()
	obs.Wait(500 * time.Millisecond)
	if time.Since(waitStart) > 400*time.Millisecond {
		t.Fatalf("shutdown Wait hung despite canceled life context")
	}
	if !strings.Contains(errOut.String(), "[magterm.bridge.observe]") || !strings.Contains(errOut.String(), "dropped=21") {
		t.Fatalf("expected explicit dropped visibility on stderr, got: %q", errOut.String())
	}
	if obs.dropped.Load() != 21 || obs.failed.Load() != 1 {
		t.Fatal("shutdown loss accounting", obs.dropped.Load(), obs.failed.Load())
	}
	if calls.Load() == 0 {
		t.Fatalf("expected background worker to process at least one observation")
	}
}

func TestIsLoopbackBaseExactHostnameAndSafeAutoHealRetry(t *testing.T) {
	for _, valid := range []string{"http://127.0.0.1:18780", "http://localhost:18780", "http://[::1]:18780"} {
		if !isLoopbackBase(valid) {
			t.Fatalf("expected loopback true for %q", valid)
		}
	}
	for _, invalid := range []string{"http://127.0.0.1.evil.com", "https://localhost.attacker.io/127.0.0.1", "http://10.0.0.1:18780", "not-a-url"} {
		if isLoopbackBase(invalid) {
			t.Fatalf("expected loopback false for %q", invalid)
		}
	}

	// EffectNone (never connected) -> safe to heal & retry.
	if !shouldAutoHealRetry("http://127.0.0.1:18780", engine.WithEffect(errors.New("服务不可用：connection refused"), engine.EffectNone)) {
		t.Fatal("expected EffectNone conn_refused to allow auto-heal retry")
	}
	// EffectUnknown (connected then EOF — action may have already executed) -> MUST NOT auto-replay!
	if shouldAutoHealRetry("http://127.0.0.1:18780", engine.WithEffect(errors.New("服务不可用：EOF"), engine.EffectUnknown)) {
		t.Fatal("EffectUnknown EOF must never auto-replay")
	}
}

func TestLogSlowBridgeCallSanitizedAndQuietWhenFast(t *testing.T) {
	var buf bytes.Buffer
	logSlowBridgeCall(&buf, "exec", 150*time.Millisecond, 150*time.Millisecond, 0, 0, nil)
	if buf.Len() != 0 {
		t.Fatalf("fast ok call should emit zero log noise, got: %q", buf.String())
	}

	logSlowBridgeCall(&buf, "io", 2500*time.Millisecond, 2490*time.Millisecond, 0, 0, errors.New("mt_cli_secret_token timeout"))
	out := buf.String()
	if !strings.Contains(out, "[magterm.bridge.slow] tool=io total_ms=2500 dispatch_ms=2490") || !strings.Contains(out, "err=timeout") {
		t.Fatalf("unexpected slow bridge log: %q", out)
	}
	if strings.Contains(out, "mt_cli_secret_token") {
		t.Fatalf("secret leaked into slow bridge log: %q", out)
	}
}

func TestLocalBridgeLostReceiptDoesNotReplay(t *testing.T) {
	var sideEffects, heals atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		sideEffects.Add(1)
		conn, _, err := w.(http.Hijacker).Hijack()
		if err != nil {
			t.Error(err)
			return
		}
		_ = conn.Close()
	}))
	defer srv.Close()
	remote := gateway.NewRemote(srv.URL, "fixture")
	_, err := dispatchLocalBridge(context.Background(), remote, "exec", json.RawMessage(`{"command":"fixture"}`), func(context.Context, string) error { heals.Add(1); return nil }, io.Discard)
	if err == nil || engine.ErrorEffect(err) != engine.EffectUnknown || sideEffects.Load() != 1 || heals.Load() != 0 {
		t.Fatal(err, sideEffects.Load(), heals.Load())
	}
}

func TestAsyncMCPObserverStockCatalogAndCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	hashes := make(chan string, 1)
	entered, exited := make(chan struct{}), make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var p struct {
			Method string
			Hash   string `json:"catalog_hash"`
		}
		if e := json.NewDecoder(r.Body).Decode(&p); e != nil {
			t.Error(e)
			return
		}
		if p.Method == "tools/list" {
			hashes <- p.Hash
			w.Write([]byte("{}"))
			return
		}
		if p.Method != "tools/call" {
			// Modern MCP performs server/discover before tools/list. Only the
			// explicitly injected tools/call observation should block.
			w.Write([]byte("{}"))
			return
		}
		close(entered)
		<-r.Context().Done()
		close(exited)
	}))
	defer srv.Close()
	remote := gateway.NewRemote(srv.URL, "fixture")
	o := newAsyncMCPObserver(ctx, io.Discard, remote.ReportMCPObservation)
	// Actual MCP middleware supplies the catalog fingerprint. A synthetic
	// metadata setter would fail to test that complete projection.
	ms := gateway.ObserveMCP(gateway.NewMCP(func(context.Context, string, json.RawMessage) (gateway.ToolReply, error) {
		return gateway.ToolReply{Text: "ok"}, nil
	}), o.Enqueue)
	a, b := mcp.NewInMemoryTransports()
	ss, e := ms.Connect(ctx, a, nil)
	if e != nil {
		t.Fatal(e)
	}
	defer ss.Close()
	cs, e := mcp.NewClient(nil, nil).Connect(ctx, b, nil)
	if e != nil {
		t.Fatal(e)
	}
	defer cs.Close()
	if _, e = cs.ListTools(ctx, nil); e != nil {
		t.Fatal(e)
	}
	select {
	case hash := <-hashes:
		if hash != gateway.ProtocolCatalogHash() {
			t.Fatal(hash)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("catalog observation missing")
	}
	o.Enqueue(context.Background(), "tools/call", false)
	select {
	case <-entered:
	case <-time.After(time.Second):
		t.Fatal("HTTP observer did not enter")
	}
	cancel()
	select {
	case <-exited:
	case <-time.After(500 * time.Millisecond):
		t.Fatal("actual HTTP observation ignored life cancellation")
	}
	o.Wait(time.Second)
	if o.failed.Load() != 1 {
		t.Fatal(o.failed.Load())
	}
}

func TestInstalledBridgeTargetRejectsCustomInstance(t *testing.T) {
	home := t.TempDir()
	t.Setenv("MAGTERM_HOME", home)
	if !installedBridgeTarget(defaultURL, home) {
		t.Fatal("installed target rejected")
	}
	for _, base := range []string{"http://127.0.0.1:12345", "http://localhost:18780/other", "http://localhost:18780?fixture=1", "http://remote:18780"} {
		if installedBridgeTarget(base, home) {
			t.Fatal("custom listener accepted", base)
		}
	}
	if installedBridgeTarget(defaultURL, t.TempDir()) {
		t.Fatal("custom store accepted")
	}
}
