package engine

import "testing"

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
