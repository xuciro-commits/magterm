package engine

import (
	"context"
	"encoding/json"
	"math"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestParseTelemetryDarwin(t *testing.T) {
	raw := `
OS=Darwin
OS_VER=macOS 27.2.1
CPU_MODEL=Apple M6
CPU_CORES=12
LOAD=1.40
CPU_PCT=14.2
MEM_BYTES=17179869184
MEM_USED_BYTES=4294967296
MEM_FREE_PCT=78
UNIFIED=arm64
VRAM_LIMIT_MB=0
DISK_KB=2000000000 13631488 1%
NET_BPS=204800 51200
`
	got := parseTelemetryOutput("macserver", raw)
	if got.CPUModel != "Apple M6" || got.CPUCores != 12 || got.OSVersion != "macOS 27.2.1" {
		t.Fatalf("unexpected static fields: %+v", got)
	}
	if got.CPUPercent == nil || *got.CPUPercent != 14.2 {
		t.Fatalf("unexpected cpu: %+v", got)
	}
	if got.MemTotalMB != 16384 || got.MemUsedMB != 4096 || got.MemPercent == nil || *got.MemPercent != 25 || got.MemoryPressureFree == nil || *got.MemoryPressureFree != 78 || !got.VRAMUnified || got.VRAMTotalMB != 0 {
		t.Fatalf("unexpected memory/vram fields: %+v", got)
	}
	if got.DiskPercent == nil || *got.DiskPercent != 1 || got.DiskTotalGB < 1900 {
		t.Fatalf("unexpected disk fields: %+v", got)
	}
	if got.NetRxBps == nil || *got.NetRxBps != 204800 || got.NetTxBps == nil || *got.NetTxBps != 51200 {
		t.Fatalf("unexpected net fields: %+v", got)
	}
}

func TestParseTelemetryLinuxWithGPU(t *testing.T) {
	raw := `
OS=Linux
OS_VER=Ubuntu 24.04 LTS
CPU_MODEL=AMD EPYC 7763
CPU_CORES=4
LOAD=0.80
CPU_PCT=31.5
MEM_KB=8388608 2097152
GPU=NVIDIA RTX 4090|4096|24576
DISK_KB=104857600 26214400 25%
NET_BPS=1048576 262144
`
	got := parseTelemetryOutput("la-server", raw)
	if got.CPUModel != "AMD EPYC 7763" || got.CPUPercent == nil || *got.CPUPercent != 31.5 {
		t.Fatalf("unexpected cpu: %+v", got)
	}
	if got.MemTotalMB != 8192 || got.MemUsedMB != 2048 || got.MemPercent == nil || *got.MemPercent != 25 {
		t.Fatalf("unexpected mem: %+v", got)
	}
	if got.GPUModel != "NVIDIA RTX 4090" || got.VRAMUsedMB == nil || *got.VRAMUsedMB != 4096 || got.VRAMTotalMB != 24576 || got.VRAMUnified {
		t.Fatalf("unexpected gpu: %+v", got)
	}
	if got.DiskTotalGB != 100 || got.DiskUsedGB != 25 || got.DiskPercent == nil || *got.DiskPercent != 25 {
		t.Fatalf("unexpected disk: %+v", got)
	}
	if got.NetRxBps == nil || *got.NetRxBps != 1048576 || got.NetTxBps == nil || *got.NetTxBps != 262144 {
		t.Fatalf("unexpected net: %+v", got)
	}
}

func TestTelemetryMissingIsUnknown(t *testing.T) {
	v := parseTelemetryOutput("fixture", "OS=Linux\nLOAD=9.0\nCPU_CORES=4\nMEM_KB=100 nope\nDISK_KB=100 nope\nNET_BPS=-1 nope")
	if v.CPUPercent != nil || v.MemPercent != nil || v.DiskPercent != nil || v.VRAMTotalMB != 0 || v.NetRxBps != nil || v.NetTxBps != nil {
		t.Fatal(v)
	}
}

func TestTelemetryAcceleratorsUnknownVsZero(t *testing.T) {
	v := parseTelemetryOutput("fixture", "OS=Darwin\nGPU_PCT=0\nGPU_CORES=18\nNPU_CORES=16")
	if v.GPUPercent == nil || *v.GPUPercent != 0 || v.GPUCores != 18 || v.NPUCores != 16 || v.Process != nil {
		t.Fatal(v)
	}
	missing := parseTelemetryOutput("fixture", "OS=Darwin\nGPU_PCT=NaN\nGPU_CORES=-1\nNPU_CORES=wrong")
	if missing.GPUPercent != nil || missing.GPUCores != 0 || missing.NPUCores != 0 || missing.Process != nil {
		t.Fatal(missing)
	}
}

func TestLocalTelemetrySharedSample(t *testing.T) {
	s, e := Open(t.TempDir())
	if e != nil {
		t.Fatal(e)
	}
	defer s.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	var wg sync.WaitGroup
	samples := make(chan NodeTelemetry, 5)
	for i := 0; i < 5; i++ {
		wg.Add(1)
		go func() { defer wg.Done(); samples <- s.SampleNodeTelemetry(ctx, "local") }()
	}
	wg.Wait()
	close(samples)
	var at int64
	for v := range samples {
		if v.Error != "" || v.Process == nil || v.Process.RSSMB == nil || v.CPUPercent == nil {
			t.Fatalf("incomplete native telemetry: %+v", v)
		}
		if at != 0 && at != v.SampledAt {
			t.Fatal("duplicate sampling")
		}
		at = v.SampledAt
		raw, _ := json.Marshal(v)
		t.Log(string(raw))
	}
	if v := s.SampleNodeTelemetry(ctx, "local"); v.SampledAt != at {
		t.Fatal("warm cache missed")
	}
}
func TestNativeRSSMatchesSystem(t *testing.T) {
	v := nativeRSS()
	if v == nil || *v <= 0 {
		t.Fatal("RSS missing")
	}
	raw, e := exec.Command("ps", "-p", strconv.Itoa(os.Getpid()), "-o", "rss=").Output()
	if e != nil {
		t.Skip(e)
	}
	kb, e := strconv.ParseFloat(strings.TrimSpace(string(raw)), 64)
	if e != nil || kb <= 0 {
		t.Skip("system RSS unavailable")
	}
	mb := kb / 1024
	if math.Abs(*v-mb) > max(8, mb*0.30) {
		t.Fatalf("native RSS %.3f vs ps %.3f MiB", *v, mb)
	}
	t.Logf("native RSS %.3f MiB; ps %.3f MiB", *v, mb)
}

// Exercise the actual probe pipeline, not just the parsed key/value result.
// macOS awk used to compare idle percentage as a string (8043adb).
func TestDarwinCPUProbeNumericIdle(t *testing.T) {
	sh, e := exec.LookPath("sh")
	if e != nil {
		t.Skip("POSIX shell unavailable")
	}
	if _, e = exec.LookPath("awk"); e != nil {
		t.Skip("awk unavailable")
	}
	var line string
	for _, s := range strings.Split(telemetryProbeScript, "\n") {
		if strings.Contains(s, "LC_ALL=C top -l 2") {
			line = strings.TrimSpace(s)
			break
		}
	}
	if line == "" {
		t.Fatal("CPU probe missing")
	}
	dir := t.TempDir()
	if e = os.WriteFile(dir+string(os.PathSeparator)+"top", []byte("#!/bin/sh\nprintf 'CPU usage: 0.0%% user, 0.0%% sys, 50.0%% idle\\nCPU usage: 0.0%% user, 0.0%% sys, %s idle\\n' \"$FIXTURE_IDLE\"\n"), 0700); e != nil {
		t.Fatal(e)
	}
	for _, tc := range []struct{ idle, want string }{{"9.9%", "CPU_PCT=90.1"}, {"99.2%", "CPU_PCT=0.8"}, {"100%", "CPU_PCT=0.0"}, {"0%", "CPU_PCT=100.0"}, {"101%", ""}, {"unknown", ""}} {
		c := exec.Command(sh, "-c", line)
		c.Env = append(os.Environ(), "PATH="+dir+string(os.PathListSeparator)+os.Getenv("PATH"), "FIXTURE_IDLE="+tc.idle)
		out, e := c.CombinedOutput()
		if e != nil || strings.TrimSpace(string(out)) != tc.want {
			t.Fatalf("idle %q got %q want %q err %v", tc.idle, out, tc.want, e)
		}
	}
}
