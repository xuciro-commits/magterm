package gateway

import (
	"encoding/json"
	"testing"
)

// 端到端：带 task/done 的真实 exec 经 Local 分发后，调用记录的请求里必须保留这两个字段，
// 否则命令卡片永远显示不出任务与完成标准。
func TestRouteTraceKeepsTaskAndDoneFromRealExec(t *testing.T) {
	st, wsDir := openCollabTestEnv(t)
	p := reliabilityClient(t, st, "alice")
	d := Local(st, p)
	ctx := v2Context("trace-task-e2e")
	reliabilityCall(t, d, ctx, "exec", map[string]any{"cwd": wsDir, "task": "端到端任务", "done": "拿到结果", "command": "true"})

	var seen []string
	for _, r := range st.Routes.Snapshot() {
		if r.Actor != "alice" || r.Tool != "exec" {
			continue
		}
		req := r.Detail().Request
		keys := make([]string, 0, len(req))
		for k := range req {
			keys = append(keys, k)
		}
		seen = append(seen, r.Phase+":"+r.Handle+":"+join(keys))
		var task, done string
		_ = json.Unmarshal(req["task"], &task)
		_ = json.Unmarshal(req["done"], &done)
		if task == "端到端任务" && done == "拿到结果" {
			return
		}
	}
	t.Fatalf("task/done missing from every exec call record; saw %v", seen)
}

func join(v []string) string {
	out := ""
	for i, s := range v {
		if i > 0 {
			out += ","
		}
		out += s
	}
	return out
}
