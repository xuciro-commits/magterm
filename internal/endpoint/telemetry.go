package endpoint

import (
	"context"
	"os"
	"runtime"
	"time"
)

type ProcessMetrics struct {
	HeapMB     float64 `json:"heap_mb"`
	SysMB      float64 `json:"sys_mb"`
	Goroutines int     `json:"goroutines"`
}

type TelemetrySnapshot struct {
	Node      string          `json:"node"`
	SampledAt int64           `json:"sampled_at"`
	CPUModel  string          `json:"cpu_model,omitempty"`
	CPUCores  int             `json:"cpu_cores,omitempty"`
	OSVersion string          `json:"os_version,omitempty"`
	Process   *ProcessMetrics `json:"process,omitempty"`
}

func SampleLocalTelemetry(_ context.Context) TelemetrySnapshot {
	var ms runtime.MemStats
	runtime.ReadMemStats(&ms)
	host, _ := os.Hostname()
	return TelemetrySnapshot{
		Node:      "local",
		SampledAt: time.Now().UnixMilli(),
		CPUModel:  runtime.GOARCH,
		CPUCores:  runtime.NumCPU(),
		OSVersion: runtime.GOOS + "/" + runtime.GOARCH + " (" + host + ")",
		Process: &ProcessMetrics{
			HeapMB:     float64(ms.HeapAlloc) / (1024 * 1024),
			SysMB:      float64(ms.Sys) / (1024 * 1024),
			Goroutines: runtime.NumGoroutine(),
		},
	}
}
