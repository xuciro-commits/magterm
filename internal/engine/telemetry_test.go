package engine

import "testing"

func TestParseTelemetryDarwin(t *testing.T) {
	raw := `
OS=Darwin
OS_VER=macOS 27.2.1
CPU_MODEL=Apple M6
CPU_CORES=12
LOAD=1.40
MEM_BYTES=17179869184
MEM_FREE_PCT=78
UNIFIED=arm64
VRAM_LIMIT_MB=0
DISK_KB=2000000000 13631488 1%
`
	got := parseTelemetryOutput("macserver", raw)
	if got.CPUModel != "Apple M6" || got.CPUCores != 12 || got.OSVersion != "macOS 27.2.1" {
		t.Fatalf("unexpected static fields: %+v", got)
	}
	if got.MemTotalMB != 16384 || got.MemPercent != nil || got.MemoryPressureFree == nil || *got.MemoryPressureFree != 78 || !got.VRAMUnified || got.VRAMTotalMB != 0 {
		t.Fatalf("unexpected memory/vram fields: %+v", got)
	}
	if got.DiskPercent == nil || *got.DiskPercent != 1 || got.DiskTotalGB < 1900 {
		t.Fatalf("unexpected disk fields: %+v", got)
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
}

func TestTelemetryMissingIsUnknown(t *testing.T) {
	v := parseTelemetryOutput("fixture", "OS=Linux\nLOAD=9.0\nCPU_CORES=4\nMEM_KB=100 nope\nDISK_KB=100 nope")
	if v.CPUPercent != nil || v.MemPercent != nil || v.DiskPercent != nil || v.VRAMTotalMB != 0 {
		t.Fatal(v)
	}
}
