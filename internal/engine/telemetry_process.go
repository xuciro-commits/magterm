//go:build darwin || linux

package engine

import (
	"context"
	"encoding/xml"
	"fmt"
	"math"
	"os"
	"os/exec"
	"regexp"
	"runtime"
	"strconv"
	"strings"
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
	pid := strconv.Itoa(os.Getpid())
	if b, e := exec.CommandContext(ctx, "/bin/ps", "-p", pid, "-o", "rss=").Output(); e == nil {
		if kb, e := strconv.ParseInt(strings.TrimSpace(string(b)), 10, 64); e == nil && kb >= 0 {
			mb := float64(kb) / 1024
			s.rssMB = &mb
		}
	}
	if runtime.GOOS == "darwin" && runtime.GOARCH == "arm64" {
		// Registry client counters are best effort and OS-version dependent.
		// Keep only this process's numeric counters, not other client identifiers.
		if b, e := exec.CommandContext(ctx, "/usr/sbin/ioreg", "-r", "-c", "AGXDeviceUserClient", "-d", "1", "-a").Output(); e == nil {
			s.gpu = parseGPUCounters(string(b), pid)
			s.gpuAt = time.Now()
		}
		if b, e := exec.CommandContext(ctx, "/usr/sbin/ioreg", "-r", "-c", "H11ANEInUserClient", "-d", "1", "-a").Output(); e == nil {
			s.ane = parseANEConnection(string(b), pid)
		}
	}
	return s
}

var registryOwner = regexp.MustCompile(`^pid ([0-9]+),`)

type registryClient struct {
	id    uint64
	owner string
	usage *registryUsage
}
type registryUsage struct {
	Counters []registryCounter `xml:"dict"`
}
type registryCounter struct{ ns *uint64 }

// Decode only the named property values needed by telemetry. Do not retain
// other properties, child registry dictionaries, or owner names in output.
func readRegistryDict(d *xml.Decoder, start xml.StartElement, read func(string, xml.StartElement) error) error {
	var key string
	for {
		tok, e := d.Token()
		if e != nil {
			return e
		}
		switch t := tok.(type) {
		case xml.StartElement:
			if t.Name.Local == "key" {
				if e = d.DecodeElement(&key, &t); e != nil {
					return e
				}
				continue
			}
			if e = read(key, t); e != nil {
				return e
			}
			key = ""
		case xml.EndElement:
			if t.Name == start.Name {
				return nil
			}
		}
	}
}
func (c *registryClient) UnmarshalXML(d *xml.Decoder, start xml.StartElement) error {
	return readRegistryDict(d, start, func(k string, v xml.StartElement) error {
		switch k {
		case "IORegistryEntryID":
			return d.DecodeElement(&c.id, &v)
		case "IOUserClientCreator":
			return d.DecodeElement(&c.owner, &v)
		case "AppUsage":
			if v.Name.Local != "array" {
				return fmt.Errorf("unexpected GPU usage format")
			}
			c.usage = &registryUsage{}
			return d.DecodeElement(c.usage, &v)
		default:
			return d.Skip()
		}
	})
}
func (c *registryCounter) UnmarshalXML(d *xml.Decoder, start xml.StartElement) error {
	return readRegistryDict(d, start, func(k string, v xml.StartElement) error {
		if k == "accumulatedGPUTime" {
			var ns uint64
			if e := d.DecodeElement(&ns, &v); e != nil {
				return e
			}
			c.ns = &ns
			return nil
		}
		return d.Skip()
	})
}
func readRegistryClients(raw string) []registryClient {
	var p struct {
		Clients []registryClient `xml:"array>dict"`
	}
	if xml.Unmarshal([]byte(raw), &p) != nil || len(p.Clients) == 0 {
		return nil
	}
	return p.Clients
}

// Missing, malformed, or unattributable counters are unknown, not zero.
func parseGPUCounters(raw, pid string) map[string]uint64 {
	clients := readRegistryClients(raw)
	if clients == nil {
		return nil
	}
	out := map[string]uint64{}
	for _, c := range clients {
		m := registryOwner.FindStringSubmatch(c.owner)
		if m == nil {
			return nil
		}
		if m[1] != pid {
			continue
		}
		if c.id == 0 || c.usage == nil {
			return nil
		}
		var sum uint64
		for _, v := range c.usage.Counters {
			if v.ns == nil || *v.ns > math.MaxUint64-sum {
				return nil
			}
			sum += *v.ns
		}
		id := strconv.FormatUint(c.id, 16)
		if _, ok := out[id]; ok {
			return nil
		}
		out[id] = sum
	}
	return out
}
func parseANEConnection(raw, pid string) *bool {
	clients := readRegistryClients(raw)
	if clients == nil {
		return nil
	}
	for _, c := range clients {
		m := registryOwner.FindStringSubmatch(c.owner)
		if m == nil {
			return nil
		}
		if m[1] == pid {
			v := true
			return &v
		}
	}
	v := false
	return &v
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
