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
	catalogHelp = append(append(memoHelpEntries(), collabHelpEntries()...), []operationSpec{

		{"update.diagnostics", "Diagnose update / 升级故障现场", "update upgrade failed rollback diagnostics 更新 升级 失败 回滚 诊断", `exec(node="local",command="magterm update-diagnostics") — authorized local shell; records persist across daemon restarts.`},

		{"feedback.submit", "Report actual friction / 反馈体验摩擦", "feedback friction observation 反馈 摩擦 体验", `exec(capability="feedback",operation="submit",arguments={"body":"实际遇到的问题"}) — optional; omit secrets and private business data; no task creation.`},

		{"job.resume", "Resume a running job / 续读任务", "job cursor io background 后台 进度 续读", `io(node="ORIGINAL_NODE",id="JOB_ID",cursor=NEXT_CURSOR)`},
		{"job.status", "Check or await task completion / 任务状态与终态等待", "job status completion wait terminal 状态 等结束 不读日志", `io(node="ORIGINAL_NODE",id="JOB_ID",stream="status",yield_ms=15000) — omit yield_ms for immediate state; bounded wait ignores stdout activity, returns task state only; use ordinary io to read output afterward. No cursor or input with status.`},
		{"process.exec", "Execute a command / 执行命令", "shell command run terminal 命令 执行", `exec(command="...")`},
		{"process.argv", "Execute argv / 执行参数数组", "argv command binary 参数 程序", `exec(argv=["program","arg"])`},
		{"process.background", "Start a background job / 后台运行", "background long task 后台 长任务", `exec(command="...",background=true)`},
		{"session.open", "Open a terminal / 打开终端", "pty terminal open interactive 交互 终端", `session(action="open",cwd="...")`},
		{"session.exec", "Execute in terminal / 终端执行", "pty session command 执行 交互", `session(action="exec",id="SESSION_ID",command="...")`},
		{"session.resize", "Resize terminal / 调整终端大小", "pty resize cols rows 终端 尺寸", `session(action="resize",id="SESSION_ID",cols=120,rows=36)`},
		{"session.list", "List terminals / 查看终端", "pty session list 终端 列表", `session(action="list")`},
		{"session.close", "Close terminal / 关闭终端", "pty session close 终端 关闭", `session(action="close",id="SESSION_ID")`},
		{"job.list", "List jobs / 查询任务", "job list task running history 任务 查询 历史", `jobs(state="active")`},
		{"job.input", "Send input / 任务输入", "stdin input pty 输入 终端", `io(id="JOB_ID",stdin="...")`},
		{"job.signal", "Signal a job / 发送进程信号", "signal interrupt terminate cancel 中断 取消", `io(id="JOB_ID",signal="SIGINT")`},
		{"job.eof", "Close input / 结束输入", "stdin eof close input 结束 输入", `io(id="JOB_ID",eof=true)`},
		{"node.list", "List execution nodes / 查询设备", "node device fleet endpoint 设备 节点", `nodes()`},
		{"node.protocol", "Inspect protocol / 查询协议", "protocol schema hash 版本 协议", `nodes(action="protocol")`},
		{"catalog.search", "Find tools / 搜索能力", "search find tools capability discover 搜索 能力", `nodes(action="search",query="...")`},
		{"catalog.inspect", "Inspect a result / 查看精确能力", "inspect schema detail 工具 参数 详情", `nodes(action="inspect",id="RESULT_ID")`},
		{"skills.list", "List skills / 查询技能", "skill workflow list 技能 工作流", `nodes(action="skills/list")`},
		{"skills.get", "Get skill metadata / 技能详情", "skill metadata get 技能 详情", `nodes(action="skills/get",uri="SKILL_URI")`},
		{"skills.read", "Read a skill / 读取技能", "skill read resource 技能 读取", `nodes(action="skills/read",uri="SKILL_URI")`},
		{"mcp.list", "List shared servers / 查询共享 MCP", "mcp list server 工具 服务", `nodes(action="mcp/list")`},
		{"mcp.tools", "List server tools / 查看服务工具", "mcp tools list tool 工具 列表", `nodes(action="mcp/tools",capability="SERVER_ID")`},
		{"mcp.describe", "Read tool schema / 查看工具参数", "mcp describe schema 参数 工具", `nodes(action="mcp/describe",capability="SERVER_ID",operation="TOOL")`},
		{"mcp.invoke", "Invoke shared tool / 调用共享工具", "mcp invoke call tool 调用 执行", `exec(node="NODE",capability="SERVER_ID",operation="TOOL",arguments={...})`},
		{"human.ask", "Ask owner / 向主人提问", "human ask owner question 人工 提问", `exec(capability="human",operation="ask",arguments={"prompt":"..."})`},
		{"human.confirm", "Request confirmation / 请求确认", "human confirm owner 人工 确认", `exec(capability="human",operation="confirm",arguments={"prompt":"..."})`},
		{"human.handoff", "Hand off to owner / 人工接管", "human handoff owner 人工 接管", `exec(capability="human",operation="handoff",arguments={"prompt":"..."})`},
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
	case strings.HasPrefix(key, "human."):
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
		if op, ok := memoOperationByKey(h.key); ok {
			return ToolReply{Text: h.example, Structured: map[string]any{"id": h.key, "input_schema": op.schema, "read_only": op.readOnly}}, true, nil
		}
		if op, ok := collabContractByHelp(h.key); ok {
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
			if strings.HasPrefix(h.key, "collab.") && !collab || strings.HasPrefix(h.key, "human.") && !human {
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
