package engine

import (
	"sync"
	"time"
)

// A pure carrier is not an executable Node. Keep its observation separate
// from the execution directory and authorization catalog.
type RelayStatus struct {
	Address    string `json:"address"`
	State      string `json:"state"`
	Online     bool   `json:"online"`
	LatencyMS  int64  `json:"latency_ms"`
	Version    string `json:"version,omitempty"`
	Message    string `json:"message,omitempty"`
	ObservedAt int64  `json:"observed_at,omitempty"`
}
type RelayStatusCache struct {
	mu    sync.Mutex
	value RelayStatus
}

func (c *RelayStatusCache) Remember(v RelayStatus) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if v.ObservedAt >= c.value.ObservedAt {
		c.value = v
	}
}
func (c *RelayStatusCache) View(address string) RelayStatus {
	c.mu.Lock()
	v := c.value
	c.mu.Unlock()
	if address == "" || v.Address != address || time.Since(time.UnixMilli(v.ObservedAt)) > FleetStatusTTL {
		return RelayStatus{Address: address, State: "unknown", Message: "等待后台中继身份与连通性探测"}
	}
	return v
}
