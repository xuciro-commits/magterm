package engine

import (
	"maps"
	"sync"
	"time"
)

// Authenticated metadata only. A completed gateway call is distinct from a
// completed MCP call, and neither alone proves upstream response delivery.
type PayloadObservation struct {
	Count uint64 `json:"count"`
	At    int64  `json:"at"`
}
type MCPObservation struct {
	Payloads          map[string]PayloadObservation `json:"payloads,omitempty"`
	DiscoveredAt      int64                         `json:"discovered_at,omitempty"`
	InitializedAt     int64                         `json:"initialized_at,omitempty"`
	CatalogHash       string                        `json:"catalog_hash,omitempty"`
	ToolsListedAt     int64                         `json:"tools_listed_at,omitempty"`
	LastCallAt        int64                         `json:"last_call_at,omitempty"`
	LastGatewayCallAt int64                         `json:"last_gateway_call_at,omitempty"`
	Calls             uint64                        `json:"calls"`
	ToolErrors        uint64                        `json:"tool_errors"`
}
type MCPObservations struct {
	mu      sync.Mutex
	byActor map[string]MCPObservation
	changed chan struct{}
}

func (o *MCPObservations) Record(actor, method string, failed bool) {
	o.RecordCatalog(actor, method, failed, "")
}

func (o *MCPObservations) RecordCatalog(actor, method string, failed bool, catalogHash string) {
	if actor == "" {
		return
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.byActor == nil {
		o.byActor = make(map[string]MCPObservation)
	}
	v := o.byActor[actor]
	now := time.Now().UnixMilli()
	switch method {
	case "server/discover":
		v.DiscoveredAt = now
	case "initialize":
		v.InitializedAt = now
	case "tools/list":
		v.ToolsListedAt = now
		v.CatalogHash = catalogHash
	case "tools/call":
		v.LastCallAt = now
		v.Calls++
		if failed {
			v.ToolErrors++
		}
	case "gateway/call":
		v.LastGatewayCallAt = now
	default:
		return
	}
	// Limit inactive historical entries; no command, payload or credential is retained.
	if len(o.byActor) >= 2048 {
		for k, x := range o.byActor {
			if max(x.DiscoveredAt, x.InitializedAt, x.ToolsListedAt, x.LastCallAt, x.LastGatewayCallAt) < now-86400000 {
				delete(o.byActor, k)
			}
		}
	}
	if _, ok := o.byActor[actor]; !ok && len(o.byActor) >= 2048 {
		return
	}
	o.byActor[actor] = v
	o.notifyLocked()
}
func (o *MCPObservations) notifyLocked() {
	if o.changed != nil {
		close(o.changed)
	}
	o.changed = make(chan struct{})
}
func (o *MCPObservations) Watch() <-chan struct{} {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.changed == nil {
		o.changed = make(chan struct{})
	}
	return o.changed
}
func (o *MCPObservations) Get(actor string) MCPObservation {
	o.mu.Lock()
	defer o.mu.Unlock()
	v := o.byActor[actor]
	v.Payloads = maps.Clone(v.Payloads)
	return v
}
func (o *MCPObservations) Reset(actor string) {
	o.mu.Lock()
	defer o.mu.Unlock()
	delete(o.byActor, actor)
	o.notifyLocked()
}

// Records prepared result metadata, not evidence of model delivery.
func (o *MCPObservations) RecordPayload(actor string, kinds []string) {
	if actor == "" || len(kinds) == 0 {
		return
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.byActor == nil {
		o.byActor = map[string]MCPObservation{}
	}
	v, ok := o.byActor[actor]
	if !ok && len(o.byActor) >= 2048 {
		return
	}
	if v.Payloads == nil {
		v.Payloads = map[string]PayloadObservation{}
	}
	now := time.Now().UnixMilli()
	for _, kind := range kinds {
		p := v.Payloads[kind]
		p.Count++
		p.At = now
		v.Payloads[kind] = p
	}
	o.byActor[actor] = v
	o.notifyLocked()
}
