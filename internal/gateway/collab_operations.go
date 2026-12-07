package gateway

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	"magterm/internal/engine"
	"magterm/internal/mcp"
)

// The registered entry defines help, exact arguments, decoder and handler.
type collabOperation struct {
	help     operationSpec
	readOnly bool
	schema   map[string]any
	aliases  []operationSpec
	run      func(*collabCall) (ToolReply, error)
}

func defineCollabOperation[A any](help operationSpec, run func(*collabCall, A) (ToolReply, error), aliases ...operationSpec) collabOperation {
	return collabOperation{help: help, schema: mcp.InputSchemaFor[A](), aliases: aliases, run: func(c *collabCall) (ToolReply, error) {
		raw, err := json.Marshal(c.v.Arguments)
		if err != nil {
			return ToolReply{}, engine.WithEffect(err, engine.EffectNone)
		}
		var args A
		if err = decodeBytes(raw, &args); err != nil {
			return ToolReply{}, engine.WithEffect(fmt.Errorf("invalid %s arguments: %w", help.key, err), engine.EffectNone)
		}
		return run(c, args)
	}}
}

type CollabScopeArgs struct {
	Handle string `json:"handle,omitempty"`
	Worker string `json:"worker,omitempty"`
	Cwd    string `json:"cwd,omitempty"`
	Task   string `json:"task,omitempty"`
	Role   string `json:"role,omitempty"`
}
type collabCheckinArgs struct {
	CollabScopeArgs
	Name        string   `json:"name,omitempty"`
	Gender      string   `json:"gender,omitempty"`
	Summary     string   `json:"summary,omitempty"`
	Claims      []string `json:"claims,omitempty"`
	HostKind    string   `json:"host_kind,omitempty"`
	HostLocator string   `json:"host_locator,omitempty"`
	Listen      *bool    `json:"listen,omitempty"`
}
type collabDoneArgs struct {
	CollabScopeArgs
	Summary string `json:"summary,omitempty"`
	Done    string `json:"done,omitempty"`
	Issue   string `json:"issue,omitempty"`
}
type collabWithdrawArgs struct {
	CollabScopeArgs
	MessageID string `json:"message_id,omitempty"`
	ID        string `json:"id,omitempty"`
}
type collabBoardArgs struct {
	CollabScopeArgs
	IncludeIdle *bool `json:"include_idle,omitempty"`
	Limit       int   `json:"limit,omitempty"`
}
type CollabMessageArgs struct {
	CollabScopeArgs
	To       string `json:"to,omitempty"`
	ReplyTo  string `json:"reply_to,omitempty"`
	Kind     string `json:"kind,omitempty"`
	Body     string `json:"body,omitempty"`
	Message  string `json:"message,omitempty"`
	ThreadID string `json:"thread_id,omitempty"`
	TTLS     int    `json:"ttl_s,omitempty"`
}
type collabSendArgs struct {
	CollabMessageArgs
	ToWorkers []string `json:"to_workers,omitempty"`
}
type collabWakeArgs struct {
	CollabScopeArgs
	MessageID string `json:"message_id,omitempty"`
}
type collabAckArgs struct {
	CollabScopeArgs
	MessageIDs []string `json:"message_ids,omitempty"`
}
type collabInboxArgs struct {
	CollabScopeArgs
	MessageID string `json:"message_id,omitempty"`
}
type collabWaitArgs struct {
	CollabScopeArgs
	TimeoutS int `json:"timeout_s,omitempty"`
}
type CollabSelfArgs struct {
	Handle string `json:"handle,omitempty"`
	Worker string `json:"worker,omitempty"`
}
type collabSelfQueryArgs struct {
	CollabSelfArgs
	IncludeTaskDetails bool `json:"include_task_details,omitempty"`
}
type collabContinuityArgs struct {
	CollabSelfArgs
	Predecessor string `json:"predecessor,omitempty"`
}

func defineCollabReadOnly[A any](help operationSpec, run func(*collabCall, A) (ToolReply, error)) collabOperation {
	op := defineCollabOperation(help, run)
	op.readOnly = true
	return op
}

var collabOperations = []collabOperation{
	defineCollabOperation(operationSpec{"collab.checkin", "Describe current task / 登记任务", "checkin onboarding 入职 工牌 登记", `exec(capability="collab",operation="checkin",arguments={"role":"...","name":"可选工程师姓名","gender":"female|male"})`}, runCollabCheckin),
	defineCollabOperation(operationSpec{"collab.done", "Finish a task / 交班", "done finish handoff 完工 交班", `exec(capability="collab",operation="done",arguments={"summary":"...","issue":"#9"})`}, runCollabDone),
	defineCollabOperation(operationSpec{"collab.board", "See coworkers / 查看工牌", "board coworkers agents 工牌 同伴 在岗", `exec(capability="collab",operation="board",arguments={})`}, runCollabBoard),
	defineCollabOperation(operationSpec{"collab.send", "Send a message / 发消息", "send message question task review note 发信 发消息 提问", `exec(capability="collab",operation="send",arguments={"to":"WORKER_ID","kind":"note","body":"..."}) — note: FYI; question/task/review: reply expected; ACK is receipt only.`}, runCollabSend, operationSpec{"collab.multito", "Send to selected coworkers / 多人 @ 指定会话", "多人@ 多人 at 多艾特 指定多人 多选 multiple recipients mention multi recipient to_workers", `exec(capability="collab",operation="send",request_id="unique-id",arguments={"to_workers":["chatgpt#1","gemini#1"],"kind":"note","body":"..."}) — exact worker IDs from board, max 16 distinct recipients, one atomic send, independent message IDs and receipts. Do not combine to or reply_to. Reuse request_id only for the same intended send.`}, operationSpec{"collab.broadcast", "Broadcast to eligible coworkers / 在岗广播", "broadcast all group multicast 多人 群发 广播 全员", `exec(capability="collab",operation="send",arguments={"to":"*","kind":"note","body":"..."}) — all eligible current coworkers, independent delivery and ACK. Use to="cwd:/absolute/path" for a directory-scoped broadcast. For selected workers, inspect collab.multito; for one recipient, use its worker ID. Sending does not prove receipt.`}),
	defineCollabOperation(operationSpec{"collab.reply", "Reply to a message / 回复消息", "mail reply message 消息 回复 回信", `exec(capability="collab",operation="reply",arguments={"reply_to":"MESSAGE_ID","body":"..."})`}, runCollabReply),
	defineCollabOperation(operationSpec{"collab.ack", "Acknowledge delivery / 确认收到", "ack receipt 确认 收到", `exec(capability="collab",operation="ack",arguments={"message_ids":["MESSAGE_ID"]}) — receipt only, not task acceptance.`}, runCollabAck),
	defineCollabOperation(operationSpec{"collab.inbox", "Read pending messages / 领取消息", "mail inbox unread 信箱 未读 收信", `exec(capability="collab",operation="inbox",arguments={}) — optional message_id for exact authorized recovery without consuming other messages.`}, runCollabInbox),
	defineCollabOperation(operationSpec{"collab.withdraw", "Withdraw a queued message / 撤回消息", "withdraw recall 撤回 消息", `exec(capability="collab",operation="withdraw",arguments={"message_id":"MESSAGE_ID"})`}, runCollabWithdraw),
	defineCollabOperation(operationSpec{"collab.wait", "Wait for a message / 等待消息", "wait listen standby 监听 等待 回信", `exec(capability="collab",operation="wait",arguments={},yield_ms=12000) — bounded; renew only if the host can receive independent tool results and you still want to listen.`}, runCollabWait),
	defineCollabOperation(operationSpec{"collab.wake", "Request wake / 请求唤醒", "wake activate 唤醒 激活", `exec(capability="collab",operation="wake",arguments={"worker":"WORKER_ID","message_id":"MESSAGE_ID"}) — request only; not proof that the host resumed.`}, runCollabWake),
	defineCollabReadOnly(operationSpec{"collab.self", "Recover own context / 查询自身状态", "self context identity recover recovery continuity branch compaction completed receipts 自身 恢复 状态 连续性 分支 压缩 已完成", `exec(capability="collab",operation="self") — read-only, no mail consumption. Shows active work and up to five recent terminal execution receipts. arguments={"include_task_details":true} adds bounded own process metadata and short log previews; large/binary logs omitted. Verify external state before repeating actions.`}, runCollabSelf),
	defineCollabReadOnly(operationSpec{"collab.continuity", "Recover predecessor work / 接续前任工作", "continuity predecessor successor branch recover handoff 连续性 接续 前任 分支 回退", `exec(capability="collab",operation="continuity") — owner-bound read-only evidence; no identity, mailbox or permission transfer.`}, runCollabContinuity),
}

func collabOperationByName(name string) (collabOperation, bool) {
	for _, op := range collabOperations {
		if op.help.key == "collab."+name {
			return op, true
		}
	}
	return collabOperation{}, false
}
func collabHelpEntries() []operationSpec {
	out := make([]operationSpec, 0, 14)
	for _, op := range collabOperations {
		out = append(out, op.help)
		out = append(out, op.aliases...)
	}
	return out
}
func collabContractByHelp(key string) (operationContract, bool) {
	for _, op := range collabOperations {
		match := op.help.key == key
		var aliases []string
		for _, alias := range op.aliases {
			aliases = append(aliases, alias.key)
			if alias.key == key {
				match = true
			}
		}
		if match {
			route := "exec"
			if op.readOnly {
				route = "read_only_ingress"
			}
			return operationContract{Key: op.help.key, ReadOnly: op.readOnly, Schema: op.schema, Aliases: aliases, Route: route}, true
		}
	}
	return operationContract{}, false
}
func describeCollabOperation(name string, out map[string]any) error {
	var names []string
	for _, op := range collabOperations {
		short := strings.TrimPrefix(op.help.key, "collab.")
		names = append(names, short)
	}
	slices.Sort(names)
	out["operations"] = names
	if name != "" {
		op, ok := collabOperationByName(name)
		if !ok {
			return engine.WithEffect(fmt.Errorf("unknown collab operation %q", name), engine.EffectNone)
		}
		out["input_schema"] = op.schema
		out["broker_schema"] = op.schema
		out["read_only"] = op.readOnly
	}
	return nil
}

func collabContracts() []operationContract {
	out := make([]operationContract, 0, len(collabOperations))
	for _, op := range collabOperations {
		c, _ := collabContractByHelp(op.help.key)
		out = append(out, c)
	}
	return out
}
func collabOperationGuide() string {
	var lines []string
	for _, op := range collabOperations {
		lines = append(lines, op.help.example)
	}
	return strings.Join(lines, "\n")
}
