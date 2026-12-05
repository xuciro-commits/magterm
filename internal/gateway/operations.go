package gateway

import (
	"encoding/json"
	"strings"
	"sync"

	"magterm/internal/capability"
	"magterm/internal/engine"
)

type operationSpec struct{ key, title, terms, example string }

type operationContract struct {
	Key      string         `json:"key"`
	ReadOnly bool           `json:"read_only"`
	Schema   map[string]any `json:"input_schema"`
	Aliases  []string       `json:"help_aliases,omitempty"`
	Route    string         `json:"route"`
}

var catalogHelp []operationSpec

func init() {
	ownerOperations = buildOwnerOperations()
	catalogOperations = buildCatalogOperations()
	nodeOperations = buildNodeOperations()
	sessionOperations = buildSessionOperations()
	catalogHelp = append(append(append(append(append(append(memoHelpEntries(), collabHelpEntries()...), ownerHelpEntries()...), catalogHelpEntries()...), nodeHelpEntries()...), sessionHelpEntries()...), []operationSpec{
		feedbackHelp,

		{"update.diagnostics", "Diagnose update / 升级故障现场", "update upgrade failed rollback diagnostics 更新 升级 失败 回滚 诊断", `exec(node="local",command="magterm update-diagnostics") — authorized local shell; records persist across daemon restarts.`},

		{"job.resume", "Resume a running job / 续读任务", "job cursor io background 后台 进度 续读", `io(node="ORIGINAL_NODE",id="JOB_ID",cursor=NEXT_CURSOR)`},
		{"job.status", "Check or await task completion / 任务状态与终态等待", "job status completion wait terminal 状态 等结束 不读日志", `io(node="ORIGINAL_NODE",id="JOB_ID",stream="status",yield_ms=15000) — omit yield_ms for immediate state; bounded wait ignores stdout activity, returns task state only; use ordinary io to read output afterward. No cursor or input with status.`},
		{"process.exec", "Execute a command / 执行命令", "shell command run terminal 命令 执行", `exec(command="...")`},
		{"process.argv", "Execute argv / 执行参数数组", "argv command binary 参数 程序", `exec(argv=["program","arg"])`},
		{"process.background", "Start a background job / 后台运行", "background long task 后台 长任务", `exec(command="...",background=true)`},
		{"job.list", "List jobs / 查询任务", "job list task running history 任务 查询 历史", `jobs(state="active")`},
		{"job.input", "Send input / 任务输入", "stdin input pty 输入 终端", `io(id="JOB_ID",stdin="...")`},
		{"job.signal", "Signal a job / 发送进程信号", "signal interrupt terminate cancel 中断 取消", `io(id="JOB_ID",signal="SIGINT")`},
		{"job.eof", "Close input / 结束输入", "stdin eof close input 结束 输入", `io(id="JOB_ID",eof=true)`},
		{"node.list", "List execution nodes / 查询设备", "node device fleet endpoint 设备 节点", `nodes()`},
		{"mcp.invoke", "Invoke shared tool / 调用共享工具", "mcp invoke call tool 调用 执行", `exec(node="NODE",capability="SERVER_ID",operation="TOOL",arguments={...})`},
	}...)
}

var helpIndex = sync.OnceValue(func() map[string]int {
	out := make(map[string]int, len(catalogHelp))
	for i, h := range catalogHelp {
		if _, exists := out[h.key]; exists {
			panic("duplicate operation: " + h.key)
		}
		out[h.key] = i
	}
	return out
})

func helpVisible(s *engine.Store, p, fresh engine.Principal, key string) bool {
	switch {
	case strings.HasPrefix(key, "collab."):
		return p.AllowsNode("local") && fresh.AllowsNode("local") &&
			(fresh.Admin || (fresh.AllowsCollab() && capabilityShell(s, fresh)))
	case strings.HasPrefix(key, "human."), strings.HasPrefix(key, "glass."):
		return p.AllowsNode("local") && fresh.AllowsNode("local") && capabilityShell(s, fresh)
	default:
		return true
	}
}

var helpProjection = sync.OnceValue(func() []catalogItem {
	out := make([]catalogItem, len(catalogHelp))
	for i, h := range catalogHelp {
		call, _, _ := strings.Cut(h.example, " — ")
		out[i] = capability.PrepareCatalogItem(catalogItem{Kind: "help", ID: h.key, Title: h.title, Call: call, Terms: h.terms})
	}
	return out
})

func helpItem(i int) catalogItem { return helpProjection()[i] }

func staticHelp(s *engine.Store, p engine.Principal, r catalogRequest) (ToolReply, bool, error) {
	if r.Node != "" || (r.Kind != "" && r.Kind != "help") {
		return ToolReply{}, false, nil
	}
	key := strings.ToLower(strings.TrimSpace(r.Query))
	if r.Action == "inspect" {
		key = r.ID
	}
	i, exact := helpIndex()[key]
	if r.Action == "inspect" && !exact || r.Action == "search" && !exact && r.Kind != "help" {
		return ToolReply{}, false, nil
	}
	if p.Delegated {
		return ToolReply{}, true, engine.ErrDenied
	}
	fresh, err := s.CurrentPrincipal(p)
	if err != nil {
		return ToolReply{}, true, err
	}
	if r.Action == "inspect" {
		if !helpVisible(s, p, fresh, key) {
			return ToolReply{}, true, engine.ErrNotFound
		}
		h := catalogHelp[i]
		if op, ok := registeredContractByHelp(h.key); ok {
			return ToolReply{Text: h.example, Structured: map[string]any{"id": h.key, "canonical_id": op.Key, "input_schema": op.Schema, "read_only": op.ReadOnly}}, true, nil
		}
		return ToolReply{Text: h.example}, true, nil
	}
	var items []catalogItem
	scope := "help"
	if exact {
		scope = "exact"
		if helpVisible(s, p, fresh, key) {
			items = append(items, helpItem(i))
		}
	} else {
		collab := helpVisible(s, p, fresh, "collab.self")
		human := helpVisible(s, p, fresh, "human.ask")
		for i, h := range catalogHelp {
			if strings.HasPrefix(h.key, "collab.") && !collab || (strings.HasPrefix(h.key, "human.") || strings.HasPrefix(h.key, "glass.")) && !human {
				continue
			}
			items = append(items, helpItem(i))
		}
	}
	page, err := catalogPaginate(r, catalogRank(items, r.Query), map[string]int{"help": len(items)}, "complete", 0)
	if err != nil {
		return ToolReply{}, true, err
	}
	page.Scope = scope
	b, _ := json.Marshal(page)
	return ToolReply{Text: string(b) + "\nCall directly using call; inspect for details."}, true, nil
}

var registeredContractList = sync.OnceValue(func() []operationContract {
	ops := append(append(collabContracts(), ownerContracts()...), catalogContracts()...)
	ops = append(ops, nodeContracts()...)
	for _, op := range memoOperations {
		ops = append(ops, operationContract{Key: op.help.key, ReadOnly: op.readOnly, Schema: op.schema, Route: "memo_ingress"})
	}

	ops = append(ops, sessionContracts()...)
	ops = append(ops, feedbackContract())
	return ops
})

func registeredContracts() []operationContract {
	return append([]operationContract(nil), registeredContractList()...)
}

var registeredContractIndex = sync.OnceValue(func() map[string]operationContract {
	out := map[string]operationContract{}
	for _, op := range registeredContractList() {
		if _, ok := out[op.Key]; ok {
			panic("duplicate canonical operation " + op.Key)
		}
		out[op.Key] = op
	}
	for _, op := range registeredContractList() {
		for _, alias := range op.Aliases {
			// Only fully-qualified discovery keys participate here. Wire aliases
			// and empty defaults remain with their owning domain.
			if !strings.Contains(alias, ".") {
				continue
			}
			if _, ok := out[alias]; ok {
				panic("duplicate operation alias " + alias)
			}
			out[alias] = op
		}
	}
	return out
})

func registeredContractByHelp(key string) (operationContract, bool) {
	op, ok := registeredContractIndex()[key]
	return op, ok
}
