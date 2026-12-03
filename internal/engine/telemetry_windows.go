//go:build windows

package engine

import (
	"context"
	"fmt"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

type ProcessTelemetry struct {
	CPUPercent   *float64 `json:"cpu_percent,omitempty"`
	RSSMB        *float64 `json:"rss_mb,omitempty"`
	GPUPercent   *float64 `json:"gpu_percent,omitempty"`
	NPUConnected *bool    `json:"npu_connected,omitempty"`
}

type processSnapshot struct {
	cpuNS int64
	cpuAt time.Time
	cpuOK bool
	rssMB *float64
}

type memoryStatusEx struct {
	Length               uint32
	MemoryLoad           uint32
	TotalPhys            uint64
	AvailPhys            uint64
	TotalPageFile        uint64
	AvailPageFile        uint64
	TotalVirtual         uint64
	AvailVirtual         uint64
	AvailExtendedVirtual uint64
}

type processMemoryCounters struct {
	CB                         uint32
	PageFaultCount             uint32
	PeakWorkingSetSize         uintptr
	WorkingSetSize             uintptr
	QuotaPeakPagedPoolUsage    uintptr
	QuotaPagedPoolUsage        uintptr
	QuotaPeakNonPagedPoolUsage uintptr
	QuotaNonPagedPoolUsage     uintptr
	PagefileUsage              uintptr
	PeakPagefileUsage          uintptr
}

var (
	modKernel32              = windows.NewLazySystemDLL("kernel32.dll")
	procGlobalMemoryStatusEx = modKernel32.NewProc("GlobalMemoryStatusEx")
	procK32GetProcessMemInfo = modKernel32.NewProc("K32GetProcessMemoryInfo")
)

func nativeRSS() *float64 {
	var pmc processMemoryCounters
	pmc.CB = uint32(unsafe.Sizeof(pmc))
	h := windows.CurrentProcess()
	r1, _, _ := procK32GetProcessMemInfo.Call(uintptr(h), uintptr(unsafe.Pointer(&pmc)), uintptr(pmc.CB))
	if r1 == 0 || pmc.WorkingSetSize == 0 {
		return nil
	}
	v := math.Round((float64(pmc.WorkingSetSize)/(1<<20))*10) / 10
	return &v
}

func nativeProcessRegistry() (map[string]uint64, *bool) { return nil, nil }
func nativeHostRegistry(*NodeTelemetry)                 {}

func sampleProcess(_ context.Context) processSnapshot {
	var s processSnapshot
	var cTime, eTime, kTime, uTime windows.Filetime
	if windows.GetProcessTimes(windows.CurrentProcess(), &cTime, &eTime, &kTime, &uTime) == nil {
		s.cpuNS = kTime.Nanoseconds() + uTime.Nanoseconds()
		s.cpuAt = time.Now()
		s.cpuOK = true
	}
	s.rssMB = nativeRSS()
	return s
}

func processDelta(a, b processSnapshot) *ProcessTelemetry {
	p := &ProcessTelemetry{RSSMB: b.rssMB}
	if d := b.cpuAt.Sub(a.cpuAt); a.cpuOK && b.cpuOK && d > 0 && b.cpuNS >= a.cpuNS {
		v := math.Round(float64(b.cpuNS-a.cpuNS)/float64(d)*1000) / 10
		p.CPUPercent = &v
	}
	if p.CPUPercent == nil && p.RSSMB == nil {
		return nil
	}
	return p
}

func sampleLocalWindowsTelemetry(ctx context.Context) NodeTelemetry {
	before := sampleProcess(ctx)
	t := NodeTelemetry{
		Node:      "local",
		SampledAt: time.Now().UnixMilli(),
		CPUCores:  runtime.NumCPU(),
		OSVersion: "Windows",
		CPUModel:  strings.TrimSpace(os.Getenv("PROCESSOR_IDENTIFIER")),
	}
	maj, minVer, build := windows.RtlGetNtVersionNumbers()
	if maj > 0 {
		name := "Windows"
		if maj == 10 && build >= 22000 {
			name = "Windows 11"
		} else if maj == 10 {
			name = "Windows 10"
		}
		t.OSVersion = fmt.Sprintf("%s (Build %d.%d.%d)", name, maj, minVer, build)
	}

	var ms memoryStatusEx
	ms.Length = uint32(unsafe.Sizeof(ms))
	if r1, _, _ := procGlobalMemoryStatusEx.Call(uintptr(unsafe.Pointer(&ms))); r1 != 0 && ms.TotalPhys > 0 {
		t.MemTotalMB = int64(ms.TotalPhys / (1024 * 1024))
		used := ms.TotalPhys - min(ms.AvailPhys, ms.TotalPhys)
		t.MemUsedMB = int64(used / (1024 * 1024))
		pct := math.Round((float64(used)/float64(ms.TotalPhys))*1000) / 10
		t.MemPercent = &pct
	}

	sysDrive := os.Getenv("SystemDrive")
	if sysDrive == "" {
		sysDrive = `C:`
	}
	if rootPtr, err := windows.UTF16PtrFromString(sysDrive + `\`); err == nil {
		var freeAvail, totalBytes, totalFree uint64
		if windows.GetDiskFreeSpaceEx(rootPtr, &freeAvail, &totalBytes, &totalFree) == nil && totalBytes > 0 {
			usedBytes := totalBytes - min(totalFree, totalBytes)
			t.DiskTotalGB = math.Round((float64(totalBytes)/(1024*1024*1024))*10) / 10
			t.DiskUsedGB = math.Round((float64(usedBytes)/(1024*1024*1024))*10) / 10
			pct := math.Round((float64(usedBytes)/float64(totalBytes))*1000) / 10
			t.DiskPercent = &pct
		}
	}

	// Optional NVIDIA GPU probe (fast, bounded, no console window)
	nvPaths := []string{`C:\Windows\System32\nvidia-smi.exe`}
	if p, err := exec.LookPath("nvidia-smi.exe"); err == nil {
		nvPaths = append([]string{p}, nvPaths...)
	}
	for _, nv := range nvPaths {
		if st, err := os.Stat(nv); err == nil && !st.IsDir() {
			gCtx, cancel := context.WithTimeout(ctx, 900*time.Millisecond)
			c := exec.CommandContext(gCtx, nv, "--query-gpu=name,utilization.gpu,memory.used,memory.total", "--format=csv,noheader,nounits")
			setDetachedSysProcAttr(c)
			if out, err := c.Output(); err == nil {
				line := strings.TrimSpace(strings.Split(string(out), "\n")[0])
				parts := strings.Split(line, ",")
				if len(parts) == 4 {
					t.GPUModel = strings.TrimSpace(parts[0])
					if u, e := strconv.ParseFloat(strings.TrimSpace(parts[1]), 64); e == nil && u >= 0 && u <= 100 {
						t.GPUPercent = &u
					}
					vUsed, e1 := strconv.ParseInt(strings.TrimSpace(parts[2]), 10, 64)
					vTot, e2 := strconv.ParseInt(strings.TrimSpace(parts[3]), 10, 64)
					if e1 == nil && e2 == nil && vTot > 0 {
						t.VRAMUsedMB = &vUsed
						t.VRAMTotalMB = vTot
					}
				}
			}
			cancel()
			break
		}
	}

	// Brief 60ms sample window so Process.CPUPercent has a valid delta
	select {
	case <-ctx.Done():
	case <-time.After(60 * time.Millisecond):
	}
	t.Process = processDelta(before, sampleProcess(ctx))
	_ = filepath.Separator
	return t
}

func sampleLocalPlatformTelemetry(ctx context.Context) (NodeTelemetry, bool) {
	return sampleLocalWindowsTelemetry(ctx), true
}
