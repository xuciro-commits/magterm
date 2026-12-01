package engine

import (
	"sync"
	"time"
)

const FleetStatusTTL = 20 * time.Second

type observedNode struct {
	view NodeView
	at   time.Time
}
type FleetStatusCache struct {
	mu    sync.Mutex
	views map[string]observedNode
}

func (c *FleetStatusCache) Remember(v NodeView) {
	if v.Name == "" || v.Identity == "" {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.views == nil {
		c.views = map[string]observedNode{}
	}
	c.views[v.Name] = observedNode{v, time.Now()}
}
func (c *FleetStatusCache) Forget(name string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.views, name)
}
func (c *FleetStatusCache) View(n Node) NodeView {
	c.mu.Lock()
	v, ok := c.views[n.Name]
	c.mu.Unlock()
	if !ok || v.view.Identity != n.Identity {
		return NodeView{Node: n, State: "unknown", ConnState: "unknown", Message: "等待后台连接探测"}
	}
	out := v.view
	out.Node = n
	if time.Since(v.at) > FleetStatusTTL {
		out.Online = false
		out.State = "unknown"
		out.ConnState = "unknown"
		out.Message = "连接状态待刷新"
	}
	return out
}
func (s *Store) CachedFleetViews(p Principal, base string) ([]NodeView, error) {
	out := s.localFleetView(p, base)
	nodes, e := s.Nodes()
	if e != nil {
		return out, e
	}
	for _, n := range nodes {
		if p.AllowsNode(n.Name) {
			out = append(out, s.FleetStatus.View(n))
		}
	}
	return out, nil
}
