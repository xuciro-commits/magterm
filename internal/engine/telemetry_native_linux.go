//go:build linux

package engine

import (
	"os"
	"strconv"
	"strings"
)

func nativeRSS() *float64 {
	b, e := os.ReadFile("/proc/self/statm")
	if e != nil {
		return nil
	}
	f := strings.Fields(string(b))
	if len(f) < 2 {
		return nil
	}
	pages, e := strconv.ParseUint(f[1], 10, 64)
	if e != nil || pages == 0 {
		return nil
	}
	v := float64(pages) * float64(os.Getpagesize()) / (1 << 20)
	return &v
}
func nativeProcessRegistry() (map[string]uint64, *bool) { return nil, nil }
func nativeHostRegistry(*NodeTelemetry)                 {}
