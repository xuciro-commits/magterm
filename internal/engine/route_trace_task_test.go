package engine

import (
	"encoding/json"
	"testing"
)

func TestRouteTraceRequestKeepsTaskAndDoneButNotSecrets(t *testing.T) {
	var rt RouteTrace
	id := rt.Begin("alice", "local", "exec")
	rt.Request(id, json.RawMessage(`{"command":"ls","task":"只读：查看目录","done":"拿到文件列表","env":{"TOKEN":"secret"},"stdin":"secret"}`))
	_, d, ok := rt.Detail(id)
	if !ok {
		t.Fatal("active call must be readable")
	}
	var task, done string
	if json.Unmarshal(d.Request["task"], &task) != nil || task != "只读：查看目录" {
		t.Fatalf("task must be kept for display, got %s", d.Request["task"])
	}
	if json.Unmarshal(d.Request["done"], &done) != nil || done != "拿到文件列表" {
		t.Fatalf("done must be kept for display, got %s", d.Request["done"])
	}
	for _, k := range []string{"env", "stdin"} {
		if string(d.Request[k]) != `"[未记录]"` {
			t.Fatalf("%s must stay redacted, got %s", k, d.Request[k])
		}
	}
}

func TestRouteTraceRequestRejectsNonStringTask(t *testing.T) {
	var rt RouteTrace
	id := rt.Begin("alice", "local", "exec")
	rt.Request(id, json.RawMessage(`{"task":{"x":1}}`))
	_, d, _ := rt.Detail(id)
	if string(d.Request["task"]) != `"[无效类型，未记录]"` {
		t.Fatalf("non-string task must be marked invalid, got %s", d.Request["task"])
	}
}
