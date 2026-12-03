//go:build darwin || linux

package engine

import (
	"context"
	"math"
	"regexp"
	"time"

	"golang.org/x/sys/unix"
)

// ProcessTelemetry measures only this native gateway process. It never
// enumerates command lines, captures application content, or stores history.
// Separately hosted WebViews, workers and customer jobs are not attributed here.
type ProcessTelemetry struct {
	CPUPercent   *float64 `json:"cpu_percent,omitempty"` // 100 = one fully used core
	RSSMB        *float64 `json:"rss_mb,omitempty"`
	GPUPercent   *float64 `json:"gpu_percent,omitempty"`   // accounted GPU time / interval
	NPUConnected *bool    `json:"npu_connected,omitempty"` // observed direct connection, not utilization
}

type processSnapshot struct {
	cpuNS int64
	cpuAt time.Time
	cpuOK bool
	rssMB *float64
	gpuAt time.Time
	gpu   map[string]uint64
	ane   *bool
}

func sampleProcess(ctx context.Context) processSnapshot {
	var s processSnapshot
	var r unix.Rusage
	if unix.Getrusage(unix.RUSAGE_SELF, &r) == nil {
		s.cpuNS = r.Utime.Nano() + r.Stime.Nano()
		s.cpuAt = time.Now()
		s.cpuOK = true
	}
	s.rssMB = nativeRSS()
	if ctx.Err() == nil {
		s.gpu, s.ane = nativeProcessRegistry()
		if s.gpu != nil {
			s.gpuAt = time.Now()
		}
	}
	return s
}

var registryOwner = regexp.MustCompile(`^pid ([0-9]+),`)

func ownerMatch(owner, pid string) (bool, bool) {
	m := registryOwner.FindStringSubmatch(owner)
	if m == nil {
		return false, false
	}
	return m[1] == pid, true
}
func processDelta(a, b processSnapshot) *ProcessTelemetry {
	p := &ProcessTelemetry{RSSMB: b.rssMB, NPUConnected: b.ane}
	if d := b.cpuAt.Sub(a.cpuAt); a.cpuOK && b.cpuOK && d > 0 && b.cpuNS >= a.cpuNS {
		v := math.Round(float64(b.cpuNS-a.cpuNS)/float64(d)*1000) / 10
		p.CPUPercent = &v
	}
	if d := b.gpuAt.Sub(a.gpuAt); a.gpu != nil && b.gpu != nil && d > 0 && len(a.gpu) == len(b.gpu) {
		var total uint64
		ok := true
		for id, v := range b.gpu {
			old, found := a.gpu[id]
			if !found || v < old || v-old > math.MaxUint64-total {
				ok = false
				break
			}
			total += v - old
		}
		if ok {
			v := math.Round(math.Min(100, float64(total)/float64(d)*100)*10) / 10
			p.GPUPercent = &v
		}
	}
	if p.CPUPercent == nil && p.RSSMB == nil && p.GPUPercent == nil && p.NPUConnected == nil {
		return nil
	}
	return p
}

func sampleLocalPlatformTelemetry(_ context.Context) (NodeTelemetry, bool) {
	return NodeTelemetry{}, false
}
