package gateway

import (
	"context"
	"magterm/internal/engine"
	"strings"
)

// Expose only the caller's current local workspaces and node grants.
// A remote gateway or SSH host has its own resolution semantics: do
// not advertise the local workspace root as an enforceable remote root.
func ownExecutionScope(ctx context.Context, s *engine.Store, p engine.Principal, node string) (map[string]any, error) {
	fresh, err := s.CurrentPrincipalContext(ctx, p)
	if err != nil {
		return nil, engine.WithEffect(err, engine.EffectNone)
	}
	out := map[string]any{"allowed_nodes": fresh.Grants.AllowedNodes}
	if fresh.Admin && !fresh.Delegated {
		out["allowed_nodes"] = []string{"*"}
	}
	roots := []string{}
	if !fresh.Delegated && fresh.AllowsNode("local") {
		ws, err := s.Workspaces(fresh)
		if err != nil {
			return nil, err
		}
		for _, w := range ws {
			roots = append(roots, w.Root)
			if w.Name == fresh.Workspace {
				out["default_cwd"] = w.Root
				out["workspace"] = w.Name
			}
		}
	}
	out["allowed_roots"] = roots
	node = strings.TrimSpace(node)
	if node != "" && node != "local" && fresh.AllowsNode(node) && !fresh.Delegated {
		// Native SSH resolves its default directory on the remote host.
		// Relay/proxy targets must report their own scope, not ours.
		if n, e := s.Node(node); e == nil && n.IsNativeSSH() {
			out["target_node"] = node
			out["target_default_cwd"] = n.DefaultCwd
		}
	}
	out["root_scope"] = "local initial cwd; remote scope resolved by target; not a filesystem sandbox"
	return out, nil
}
