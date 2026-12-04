package gateway

import (
	"encoding/json"
	"strings"
	"sync"

	"magterm/internal/engine"
)

// Operation inventory: static, named, discoverable paths through five public primitives.
type operationSpec struct{ key, title, terms, example string }

var catalogHelp = []operationSpec{
	{"memo.add", "Capture a memo / 记录随身备忘", "memo backlog idea ops followup bug research 需求 收件箱 待办 备忘 灵感 运维 记录", `exec(capability="memo",operation="add",request_id="unique-id",arguments={"title":"..."}) — optional body, kind (idea|ops|followup|bug|research), node, cwd, when_hint. Capture is not task execution. Keep the same request_id for retry.`},
	{"memo.list", "Find saved memos / 查询备忘", "memo backlog list search 收件箱 待办 查询 备忘", `exec(capability="memo",operation="list",arguments={"query":"..."}) — optional status, node, workspace, limit and before_seq; get full body using memo/get.`},
	{"memo.get", "Read a memo / 查看备忘详情", "memo get detail 备忘 详情", `exec(capability="memo",operation="get",arguments={"id":"mm_..."})`},
	{"memo.update", "Update or archive a memo / 修改归档备忘", "memo update archive reopen triage 修改 归档 备忘", `exec(capability="memo",operation="update",arguments={"id":"mm_...","status":"triaged"}) — status triaged|archived|open; optional title/body; send only changed fields.`},
	{"memo.done", "Finish a memo / 备忘结项", "memo done complete 完成 结项 待办 备忘", `exec(capability="memo",operation="done",arguments={"id":"mm_...","resolution":"verified result"}) — mark completed only after actual work; no dispatch.`},

	{"update.diagnostics", "Diagnose update / 升级故障现场", "update upgrade failed rollback diagnostics 更新 升级 失败 回滚 诊断", `exec(node="local",command="magterm update-diagnostics") — authorized local shell; records persist across daemon restarts.`},

	{"feedback.submit", "Report actual friction / 反馈体验摩擦", "feedback friction observation 反馈 摩擦 体验", `exec(capability="feedback",operation="submit",arguments={"body":"实际遇到的问题"}) — optional; omit secrets and private business data; no task creation.`},
	{"collab.self", "Recover own context / 查询自身状态", "self context identity recover recovery continuity branch compaction completed receipts 自身 恢复 状态 连续性 分支 压缩 已完成", `exec(capability="collab",operation="self") — read-only, no mail consumption. Shows active work and up to five recent terminal execution receipts; verify external state before repeating actions.`},

	{"collab.continuity", "Recover predecessor work / 接续前任工作", "continuity predecessor successor branch recover handoff 连续性 接续 前任 分支 回退", `exec(capability="collab",operation="continuity") — owner-bound read-only evidence; no identity, mailbox or permission transfer.`},

	{"collab.done", "Finish a task / 交班", "done finish handoff 完工 交班", `exec(capability="collab",operation="done",arguments={"summary":"..."})`},
	{"collab.withdraw", "Withdraw a queued message / 撤回消息", "withdraw recall 撤回 消息", `exec(capability="collab",operation="withdraw",arguments={"message_id":"MESSAGE_ID"})`},
	{"job.resume", "Resume a running job / 续读任务", "job cursor io background 后台 进度 续读", `io(node="ORIGINAL_NODE",id="JOB_ID",cursor=NEXT_CURSOR)`},
	{"collab.reply", "Reply to a message / 回复消息", "mail reply message 消息 回复 回信", `exec(capability="collab",operation="reply",arguments={"reply_to":"MESSAGE_ID","body":"..."})`},
	{"collab.checkin", "Describe current task / 登记任务", "checkin onboarding 入职 工牌 登记", `exec(capability="collab",operation="checkin",arguments={"role":"..."})`},
	{"collab.wake", "Request wake / 请求唤醒", "wake activate 唤醒 激活", `exec(capability="collab",operation="wake",arguments={"worker":"WORKER_ID","message_id":"MESSAGE_ID"}) — request only; not proof that the host resumed.`},
	{"collab.wait", "Wait for a message / 等待消息", "wait listen standby 监听 等待 回信", `exec(capability="collab",operation="wait",arguments={},yield_ms=12000) — bounded; renew only if the host can receive independent tool results and you still want to listen.`},
	{"collab.ack", "Acknowledge delivery / 确认收到", "ack receipt 确认 收到", `exec(capability="collab",operation="ack",arguments={"message_ids":["MESSAGE_ID"]}) — receipt only, not task acceptance.`},
	{"collab.board", "See coworkers / 查看工牌", "board coworkers agents 工牌 同伴 在岗", `exec(capability="collab",operation="board",arguments={})`},
	{"collab.send", "Send a message / 发消息", "send message question task review note 发信 发消息 提问", `exec(capability="collab",operation="send",arguments={"to":"WORKER_ID","kind":"note","body":"..."}) — note: FYI; question/task/review: reply expected; ACK is receipt only.`},
	{"collab.multito", "Send to selected coworkers / 多人 @ 指定会话", "多人@ 多人 at 多艾特 指定多人 多选 multiple recipients mention multi recipient to_workers", `exec(capability="collab",operation="send",request_id="unique-id",arguments={"to_workers":["chatgpt#1","gemini#1"],"kind":"note","body":"..."}) — exact worker IDs from board, max 16 distinct recipients, one atomic send, independent message IDs and receipts. Do not combine to or reply_to. Reuse request_id only for the same intended send.`},
	{"collab.broadcast", "Broadcast to eligible coworkers / 在岗广播", "broadcast all group multicast 多人 群发 广播 全员", `exec(capability="collab",operation="send",arguments={"to":"*","kind":"note","body":"..."}) — all eligible current coworkers, independent delivery and ACK. Use to="cwd:/absolute/path" for a directory-scoped broadcast. For selected workers, inspect collab.multito; for one recipient, use its worker ID. Sending does not prove receipt.`},
	{"collab.inbox", "Read pending messages / 领取消息", "mail inbox unread 信箱 未读 收信", `exec(capability="collab",operation="inbox",arguments={})`},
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

// Static operation documentation is not authorization to execute it. Only
// show scoped operations for the current authenticated principal.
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

func helpItem(i int) catalogItem {
	h := catalogHelp[i]
	call, _, _ := strings.Cut(h.example, " — ")
	return catalogItem{Kind: "help", ID: h.key, Title: h.title, Call: call, terms: h.terms}
}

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
		return ToolReply{Text: catalogHelp[i].example}, true, nil
	}
	var items []catalogItem
	scope := "help"
	if exact {
		scope = "exact"
		if helpVisible(s, p, fresh, key) {
			items = append(items, helpItem(i))
		}
	} else {
		// Resolve workspace authority only once for the whole help directory.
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
