package engine

import (
	"sync"
	"time"
)

// RouteTrace records metadata only. Never records command arguments, environment,
// credentials, stdin or output. IDs are unique for this daemon's lifetime.
type RouteTrace struct {
	mu   sync.Mutex
	next uint64
	rows []RouteCall
}

type RouteCall struct {
	ID       uint64   `json:"id"`
	Actor    string   `json:"actor"`
	Node     string   `json:"node"`
	Tool     string   `json:"tool"`
	Phase    string   `json:"phase"`
	Routed   bool     `json:"routed"`
	Hops     []string `json:"hops,omitempty"`
	Started  int64    `json:"started"`
	RoutedAt int64    `json:"routed_at,omitempty"`
	Ended    int64    `json:"ended,omitempty"`
}

func (t *RouteTrace) Begin(actor, node, tool string) uint64 {
	t.mu.Lock()
	defer t.mu.Unlock()
	if node != "local" && !validName.MatchString(node) && !ValidDeviceRoute(node) {
		node = "(invalid)"
	}
	t.next++
	if len(t.rows) >= 256 {
		copy(t.rows, t.rows[1:])
		t.rows = t.rows[:255]
	}
	t.rows = append(t.rows, RouteCall{ID: t.next, Actor: actor, Node: node, Tool: tool, Phase: "received", Started: time.Now().UnixMilli()})
	return t.next
}
func (t *RouteTrace) Route(id uint64, hops ...string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	for i := len(t.rows) - 1; i >= 0; i-- {
		if t.rows[i].ID == id {
			t.rows[i].Routed = true
			t.rows[i].Hops = append([]string(nil), hops...)
			t.rows[i].RoutedAt = time.Now().UnixMilli()
			t.rows[i].Phase = "routed"
			return
		}
	}
}
func (t *RouteTrace) End(id uint64, failed bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	for i := len(t.rows) - 1; i >= 0; i-- {
		if t.rows[i].ID == id {
			t.rows[i].Ended = time.Now().UnixMilli()
			t.rows[i].Phase = "returned"
			if failed {
				t.rows[i].Phase = "failed"
			}
			return
		}
	}
}
func (t *RouteTrace) Snapshot() []RouteCall {
	t.mu.Lock()
	defer t.mu.Unlock()
	return append([]RouteCall{}, t.rows...)
}
