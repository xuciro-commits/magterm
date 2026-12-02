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
	raw := `<plist><array>
 <dict><key>IORegistryEntryID</key><integer>1048577</integer>
 <key>AppUsage</key><array><dict><key>API</key><string>Metal</string><key>accumulatedGPUTime</key><integer>200000000</integer></dict></array>
 <key>IOUserClientCreator</key><string>pid 42, target</string></dict>
 <dict><key>IORegistryEntryID</key><integer>1048578</integer>
 <key>AppUsage</key><array><dict><key>accumulatedGPUTime</key><integer>90000000000</integer></dict></array>
 <key>IOUserClientCreator</key><string>pid 420, unrelated-private-name</string></dict>
 </array></plist>`
	a := parseGPUCounters(raw, "42")
	if len(a) != 1 || a["100001"] != 200000000 {
		t.Fatal(a)
	}
	b := parseGPUCounters(strings.Replace(raw, "200000000", "450000000", 1), "42")
	now := time.Now()
	p := processDelta(processSnapshot{cpuOK: true, cpuNS: 0, cpuAt: now, gpuAt: now, gpu: a}, processSnapshot{cpuOK: true, cpuNS: 50000000, cpuAt: now.Add(time.Second), gpuAt: now.Add(time.Second), gpu: b})
	if p == nil || p.CPUPercent == nil || *p.CPUPercent != 5 || p.GPUPercent == nil || *p.GPUPercent != 25 {
		t.Fatalf("%+v", p)
	}
	p = processDelta(processSnapshot{gpuAt: now, gpu: a}, processSnapshot{gpuAt: now.Add(time.Second), gpu: map[string]uint64{"100003": 100}})
	if p != nil {
		t.Fatal("counter identity changed; must not invent usage")
	}
	if parseGPUCounters("unavailable", "42") != nil {
		t.Fatal("missing GPU source became zero")
	}
	if parseGPUCounters(strings.Replace(raw, `<key>IOUserClientCreator</key><string>pid 42, target</string>`, "", 1), "42") != nil {
		t.Fatal("unattributed client treated as idle")
	}
	if v := parseANEConnection(`<plist><array><dict><key>IOUserClientCreator</key><string>pid 420, unrelated</string></dict></array></plist>`, "42"); v == nil || *v {
		t.Fatal("ANE connection misattributed")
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
