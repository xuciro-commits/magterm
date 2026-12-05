package main

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"magterm/internal/engine"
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
	obs := newAsyncMCPObserver(ctx, &errOut, func(obsCtx context.Context, _ string, _ bool) {
		calls.Add(1)
		enteredOnce.Do(func() { close(entered) })
		<-obsCtx.Done()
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
	if !strings.Contains(errOut.String(), "[magterm.bridge.observe]") || !strings.Contains(errOut.String(), "dropped=5") {
		t.Fatalf("expected explicit dropped visibility on stderr, got: %q", errOut.String())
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
