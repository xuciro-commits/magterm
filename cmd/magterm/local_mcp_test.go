package main

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestAsyncMCPObserverNonBlockingAndBounded(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	block := make(chan struct{})
	var calls atomic.Int32
	obs := newAsyncMCPObserver(ctx, func(_ context.Context, _ string, _ bool) {
		calls.Add(1)
		<-block
	})

	start := time.Now()
	for i := 0; i < asyncObserveQueueCap+10; i++ {
		obs.Enqueue(context.Background(), "tools/call", false)
	}
	if elapsed := time.Since(start); elapsed > 50*time.Millisecond {
		t.Fatalf("Enqueue blocked hot path: %v", elapsed)
	}
	if obs.dropped.Load() == 0 {
		t.Fatalf("expected bounded backpressure drops when observer is blocked")
	}

	cancel()
	close(block)
	obs.Wait()
	if calls.Load() == 0 {
		t.Fatalf("expected background worker to process at least one observation")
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
