//go:build darwin || linux

package engine

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"
)

func TestProcessTelemetryOwnershipAndDelta(t *testing.T) {
	for _, tc := range []struct {
		owner        string
		match, valid bool
	}{{"pid 42, target", true, true}, {"pid 420, unrelated", false, true}, {"unavailable", false, false}} {
		m, v := ownerMatch(tc.owner, "42")
		if m != tc.match || v != tc.valid {
			t.Fatal(tc)
		}
	}
	a := map[string]uint64{"100001": 200000000}
	b := map[string]uint64{"100001": 450000000}
	now := time.Now()
	p := processDelta(processSnapshot{cpuOK: true, cpuNS: 0, cpuAt: now, gpuAt: now, gpu: a}, processSnapshot{cpuOK: true, cpuNS: 50000000, cpuAt: now.Add(time.Second), gpuAt: now.Add(time.Second), gpu: b})
	if p == nil || p.CPUPercent == nil || *p.CPUPercent != 5 || p.GPUPercent == nil || *p.GPUPercent != 25 {
		t.Fatalf("%+v", p)
	}
	p = processDelta(processSnapshot{gpuAt: now, gpu: a}, processSnapshot{gpuAt: now.Add(time.Second), gpu: map[string]uint64{"100003": 100}})
	if p != nil {
		t.Fatal("counter identity changed; must not invent usage")
	}
	payload, _ := json.Marshal(processDelta(processSnapshot{gpuAt: now, gpu: a}, processSnapshot{gpuAt: now.Add(time.Second), gpu: b}))
	if strings.Contains(string(payload), "unrelated") || strings.Contains(string(payload), "0x10000") {
		t.Fatal("raw registry identity leaked")
	}
}

func TestProcessTelemetryLive(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 6*time.Second)
	defer cancel()
	a := sampleProcess(ctx)
	time.Sleep(100 * time.Millisecond)
	p := processDelta(a, sampleProcess(ctx))
	if p == nil || p.CPUPercent == nil || p.RSSMB == nil || *p.RSSMB <= 0 {
		t.Fatalf("missing process CPU/RSS: %+v", p)
	}
	b, _ := json.Marshal(p)
	t.Logf("own-process metrics: %s", b)
}

func BenchmarkProcessSample(b *testing.B) {
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		sampleProcess(context.Background())
	}
}
