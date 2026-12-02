package gateway

import (
	"encoding/json"
	"net/http"

	"magterm/internal/engine"
	"magterm/internal/mcp"
)

func (s Server) rpcJobHTTP(w http.ResponseWriter, r *http.Request, p engine.Principal, action string) bool {
	id := r.PathValue("id")
	if !engine.IsRPCTask(id) {
		return false
	}
	node := r.URL.Query().Get("node")
	task, e := s.Store.Task(p, id, node)
	if e != nil {
		fail(w, e)
		return true
	}
	j := *task.RPC

	switch action {
	case "detail":
		write(w, 200, task)
	case "stop":
		_, e = s.Store.CancelTask(p, id, node)
		respond(w, map[string]any{"cancel_requested": e == nil}, e)
	case "result":
		// Admin may inspect metadata and cancel even a revoked/deleted resource,
		// but result payload remains subject to the same live authorization as io.
		if !rpcJobAuthorized(s.Store, p, j) {
			write(w, 200, map[string]any{"job": task, "result_unavailable": true, "message": "资源授权或版本已变化，结果不可读取"})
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
		write(w, 200, map[string]any{"job": task, "result": result, "message": j.Error})
	default:
		fail(w, engine.ErrDenied)
	}
	return true
}
