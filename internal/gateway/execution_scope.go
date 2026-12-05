package gateway

import (
	"context"
	"strings"

	"magterm/internal/engine"
)

// Expose only the caller's current local workspaces and node grants.
// A remote gateway or SSH host has its own resolution semantics: do
// not advertise the local workspace root as an enforceable remote root.
type executionScope struct {
	AllowedNodes     []string `json:"allowed_nodes"`
	AllowedRoots     []string `json:"allowed_roots"`
	DefaultCwd       string   `json:"default_cwd,omitempty"`
	Workspace        string   `json:"workspace,omitempty"`
	TargetNode       string   `json:"target_node,omitempty"`
	TargetDefaultCwd string   `json:"target_default_cwd,omitempty"`
	RootScope        string   `json:"root_scope"`
}

func ownExecutionScope(ctx context.Context, s *engine.Store, p engine.Principal, node string) (executionScope, error) {
	fresh, err := s.CurrentPrincipalContext(ctx, p)
	if err != nil {
		return executionScope{}, engine.WithEffect(err, engine.EffectNone)
	}
	out := executionScope{AllowedNodes: fresh.Grants.AllowedNodes, AllowedRoots: []string{}}
	if out.AllowedNodes == nil {
		out.AllowedNodes = []string{"local"}
	}
	if fresh.Admin && !fresh.Delegated {
		out.AllowedNodes = []string{"*"}
	}
	roots := []string{}
	if !fresh.Delegated && fresh.AllowsNode("local") {
		ws, err := s.Workspaces(fresh)
		if err != nil {
			return executionScope{}, err
		}
		for _, w := range ws {
			roots = append(roots, w.Root)
			if w.Name == fresh.Workspace {
				out.DefaultCwd = w.Root
				out.Workspace = w.Name
			}
		}
	}
	out.AllowedRoots = roots
	node = strings.TrimSpace(node)
	if node != "" && node != "local" && fresh.AllowsNode(node) && !fresh.Delegated {
		// Native SSH resolves its default directory on the remote host.
		// Relay/proxy targets must report their own scope, not ours.
		if n, e := s.Node(node); e == nil && n.IsNativeSSH() {
			out.TargetNode = node
			out.TargetDefaultCwd = n.DefaultCwd
		}
	}
	out.RootScope = "local initial cwd; remote scope resolved by target; not a filesystem sandbox"
	return out, nil
}
