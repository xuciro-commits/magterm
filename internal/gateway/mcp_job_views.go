package gateway

import (
	"encoding/json"
	"net/http"
	"sort"
	"strings"

	"magterm/internal/engine"
	"magterm/internal/mcp"
)

// The existing jobs list is the shared observation surface. RPC jobs have no
// PID, PTY, workspace or shell exit code; preserve that distinction.
type mcpJobView struct {
	ID         string      `json:"id"`
	Node       string      `json:"node"`
	Actor      string      `json:"actor"`
	Capability string      `json:"capability"`
	Operation  string      `json:"operation"`
	Revision   int64       `json:"revision"`
	Mode       string      `json:"mode"`
	State      string      `json:"state"`
	Created    int64       `json:"created"`
	Updated    int64       `json:"updated"`
	Spec       engine.Spec `json:"spec"`
}

func rpcJobView(j engine.MCPJob) mcpJobView {
	return mcpJobView{ID: j.ID, Node: j.Node, Actor: j.Actor, Capability: j.Capability, Operation: j.Operation, Revision: j.Revision, Mode: "mcp", State: j.State, Created: j.Created, Updated: j.Updated}
}
func unifiedJobs(s *engine.Store, p engine.Principal, node string) ([]any, error) {
	shell, e := s.JobsByNode(p, node)
	if e != nil {
		return nil, e
	}
	rpc, e := s.MCPJobs(p, node, false, 200)
	if e != nil {
		return nil, e
	}
	type entry struct {
		view    any
		active  bool
		created int64
	}
	entries := make([]entry, 0, len(shell)+len(rpc))
	for _, j := range shell {
		entries = append(entries, entry{j, j.Active(), j.Created})
	}
	for _, j := range rpc {
		entries = append(entries, entry{rpcJobView(j), j.Active(), j.Created})
	}
	sort.SliceStable(entries, func(i, j int) bool {
		if entries[i].active != entries[j].active {
			return entries[i].active
		}
		return entries[i].created > entries[j].created
	})
	out := make([]any, 0, min(200, len(entries)))
	for _, x := range entries[:min(200, len(entries))] {
		out = append(out, x.view)
	}
	return out, nil
}
func isRPCJob(id string) bool { return strings.HasPrefix(id, "mcpjob-") }
func (s Server) rpcJobHTTP(w http.ResponseWriter, r *http.Request, p engine.Principal, action string) bool {
	id := r.PathValue("id")
	if !isRPCJob(id) {
		return false
	}
	j, e := s.Store.MCPJob(p, id)
	if e != nil {
		fail(w, e)
		return true
	}
	node := r.URL.Query().Get("node")
	if node == "" {
		node = "local"
	}
	if node != j.Node {
		fail(w, engine.ErrDenied)
		return true
	}
	switch action {
	case "detail":
		write(w, 200, rpcJobView(j))
	case "stop":
		e = s.Store.CancelMCPJob(p, id)
		respond(w, map[string]any{"cancel_requested": e == nil}, e)
	case "result":
		// Admin may inspect metadata and cancel even a revoked/deleted resource,
		// but result payload remains subject to the same live authorization as io.
		cfg, e := mcpServerAccess(s.Store, p, j.Capability)
		if e != nil || cfg.Revision != j.Revision || cfg.Node != j.Node {
			write(w, 200, map[string]any{"job": rpcJobView(j), "result_unavailable": true, "message": "资源授权或版本已变化，结果不可读取"})
			return true
		}
		var result *mcp.CallToolResult
		if len(j.Result) > 0 {
			result = &mcp.CallToolResult{}
			if e = json.Unmarshal(j.Result, result); e != nil {
				fail(w, e)
				return true
			}
		}
		write(w, 200, map[string]any{"job": rpcJobView(j), "result": result, "message": j.Error})
	default:
		fail(w, engine.ErrDenied)
	}
	return true
}
