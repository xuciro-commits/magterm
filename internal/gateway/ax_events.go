package gateway

import (
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"magterm/internal/engine"
)

const axCatalogSearchEntry = `exec(capability="catalog",operation="search",arguments={"query":"..."})`
const axCatalogInspectFmt = `exec(capability="catalog",operation="inspect",arguments={"id":%q})`

func formatMailEdgeControl(claimed []engine.CollabMessage) string {
	if len(claimed) == 0 {
		return ""
	}
	var taskInviteID, replyTargetID string
	var actionableCount int
	ackIDs := make([]string, 0, len(claimed))
	for _, m := range claimed {
		// Peer ack_required is an internal retry flag, not a request to the model.
		if m.FromKind == "owner" {
			ackIDs = append(ackIDs, m.ID)
		}
		if m.Kind == "task" {
			taskInviteID = m.ID
			actionableCount++
		} else if m.Kind != "note" {
			replyTargetID = m.ID
			actionableCount++
		}
	}
	ack := ""
	receipt := "receipt=transport_only"
	if len(ackIDs) > 0 {
		rawIDs, _ := json.Marshal(ackIDs)
		ack = " next_call_ack_ids=" + string(rawIDs)
		receipt = "receipt=ack_required"
	}
	if taskInviteID != "" {
		return fmt.Sprintf(`[magterm.control] %s business_reply=required task_invite=%s action=exec(capability="collab",operation="reply",arguments={"reply_to":%q,"body":"接受/拒绝/阻塞说明..."}); ack_alone_does_not_accept_task`, receipt, taskInviteID, taskInviteID) + ack
	}
	if actionableCount > 0 && replyTargetID != "" {
		if len(ackIDs) > 0 {
			return fmt.Sprintf(`[magterm.control] %s reply_example=exec(capability="collab",operation="reply",arguments={"reply_to":%q,"body":"..."}); action=collab/ack args.message_ids=received_message_ids`, receipt, replyTargetID) + ack
		}
		return fmt.Sprintf(`[magterm.control] %s reply_example=exec(capability="collab",operation="reply",arguments={"reply_to":%q,"body":"..."})`, receipt, replyTargetID)
	}
	lastID := claimed[len(claimed)-1].ID
	if len(ackIDs) > 0 {
		return fmt.Sprintf(`[magterm.control] %s note_only=true no_reply_required=true optional_reply=exec(capability="collab",operation="reply",arguments={"reply_to":%q,"body":"..."}); action=collab/ack args.message_ids=received_message_ids`, receipt, lastID) + ack
	}
	return fmt.Sprintf(`[magterm.control] %s note_only=true no_reply_required=true`, receipt)
}

func parseStatusHeaderAX(rep ToolReply) (state, jobID string, nextCursor int64, hasCursor bool, exitCode *int) {
	if v, ok := rep.Structured["state"].(string); ok {
		state = v
	}
	for _, k := range []string{"job", "id"} {
		if v, ok := rep.Structured[k].(string); ok && v != "" && jobID == "" {
			jobID = v
		}
	}
	first := statusHeaderLine(rep.Text)
	for _, tok := range strings.Fields(first) {
		k, v, ok := strings.Cut(tok, "=")
		if !ok {
			continue
		}
		switch k {
		case "state":
			if state == "" {
				state = v
			}
		case "job", "id":
			if jobID == "" {
				jobID = v
			}
		case "next_cursor":
			if n, err := strconv.ParseInt(v, 10, 64); err == nil {
				nextCursor = n
				hasCursor = true
			}
		case "exit":
			if exitCode == nil {
				if n, err := strconv.Atoi(v); err == nil {
					exitCode = &n
				}
			}
		}
	}
	return state, jobID, nextCursor, hasCursor, exitCode
}

func axResumeIO(rep ToolReply, jobID string, cursor int64, hasCursor bool) string {
	node, _ := rep.Structured["node"].(string)
	if node == "" {
		for _, field := range strings.Fields(statusHeaderLine(rep.Text)) {
			if n, ok := strings.CutPrefix(field, "node="); ok {
				node = n
				break
			}
		}
	}
	args := ""
	if node != "" && node != "local" {
		args = fmt.Sprintf("node=%q,", node)
	}
	args += fmt.Sprintf("id=%q", jobID)
	if stream, _ := rep.Structured["stream"].(string); stream == "interaction" {
		args += `,stream="interaction"`
	}
	if hasCursor {
		args += fmt.Sprintf(",cursor=%d", cursor)
	}
	return "io(" + args + ")"
}

// axStatusWaitIO renders the status-only terminal wait for a job. It is not
// offered for interaction streams, which have no terminal status receipt.
func axStatusWaitIO(rep ToolReply, jobID string) string {
	if stream, _ := rep.Structured["stream"].(string); stream == "interaction" {
		return ""
	}
	base := axResumeIO(rep, jobID, 0, false)
	// Older remote endpoints reject stream=status; only offer it for local jobs.
	if strings.Contains(base, "node=") {
		return ""
	}
	return strings.TrimSuffix(base, ")") + fmt.Sprintf(`,stream="status",yield_ms=%d)`, MaxMCPYieldMs)
}

func computeAXExecutionEdgeHints(s *engine.Store, worker engine.CollabWorker, rep ToolReply) ([]string, string) {
	if s == nil || worker.ID == "" {
		return nil, ""
	}
	state, jobID, nextCursor, hasCursor, _ := parseStatusHeaderAX(rep)
	if jobID == "" {
		return nil, ""
	}
	var hints []string
	switch state {
	case "waiting_for_human":
		if s.MarkAXJobEdgeOnce(worker.ID, jobID, "waiting_for_human") {
			hints = append(hints, "waiting_for_human=true resume="+axResumeIO(rep, jobID, 0, false))
		}
	case "running":
		if s.MarkAXJobEdgeOnce(worker.ID, jobID, "running") {
			hint := "job_yielded=true resume=" + axResumeIO(rep, jobID, 0, false)
			if hasCursor {
				hint = "job_yielded=true resume=" + axResumeIO(rep, jobID, nextCursor, true)
			}
			// Long silent tasks only need the final state: point at the bounded
			// status wait (still capped at 15s) instead of repeated output polling.
			if done := axStatusWaitIO(rep, jobID); done != "" {
				hint += " until_done=" + done
			}
			hints = append(hints, hint)
		}
	}
	return hints, jobID
}

func AnnotateAXDispatchError(tool string, raw json.RawMessage, err error) error {
	if err == nil {
		return nil
	}
	msg := err.Error()
	if strings.Contains(msg, "[ax.help]") {
		return err
	}
	eff := engine.ErrorEffect(err)
	wrap := func(hint string) error {
		if hint == "" {
			return err
		}
		w := fmt.Errorf("%w\n[ax.help] %s", err, hint)
		if eff != "" {
			return engine.WithEffect(w, eff)
		}
		return w
	}

	if errors.Is(err, engine.ErrDenied) || strings.Contains(msg, "未授权") || strings.Contains(msg, "关闭跨智能体") || strings.Contains(msg, "超出授权工作区") {
		return wrap("当前客户端权限或授权节点/工作区范围不允许该操作；请勿切换通道绕过权限或自动重试可能有副作用的动作。")
	}

	if strings.Contains(msg, "未知能力") || strings.Contains(msg, "未知 collab 操作") ||
		strings.Contains(msg, "unknown capability") || strings.Contains(msg, "unsupported action") || strings.Contains(msg, "未知动作") {
		return wrap("查找受控能力与操作示例: " + axCatalogSearchEntry)
	}

	if field, ok := unknownJSONField(msg); ok {
		return wrap(unknownFieldHint(field, raw))
	}

	if strings.Contains(msg, "reply_to") {
		return wrap(fmt.Sprintf("查看回复参数模板: "+axCatalogInspectFmt, "collab.reply"))
	}
	if strings.Contains(msg, "session exec 需要提供") || (tool == "io" && (errors.Is(err, engine.ErrNotFound) || strings.Contains(msg, "not found"))) {
		return wrap(fmt.Sprintf("请先调用 jobs(node=原执行节点) 核对有效任务/会话 ID；本机可省略 node。远端续读须使用原节点，或查看续读帮助: "+axCatalogInspectFmt, "job.resume"))
	}
	if strings.Contains(msg, "需要提供") || strings.Contains(msg, "不能为空") || strings.Contains(msg, "无效") {
		return wrap("请按错误说明补齐必填参数，或查询帮助: " + axCatalogSearchEntry)
	}
	return err
}

func AnnotateAXToolReplyError(tool string, raw json.RawMessage, rep *ToolReply) {
	if rep == nil || !rep.IsError || len(rep.Contents) > 0 || rep.Native != nil || rep.Text == "" {
		return
	}
	state, jobID, _, _, exitCode := parseStatusHeaderAX(*rep)
	if state == "waiting_for_human" && jobID != "" && !strings.Contains(rep.Text, "waiting_for_human=true resume=") {
		rep.Text = appendHeaderControlTail(rep.Text, "[magterm.control] waiting_for_human=true resume="+axResumeIO(*rep, jobID, 0, false))
		return
	}
	if tool != "exec" || exitCode == nil || *exitCode != 127 {
		return
	}
	var a struct {
		Capability string   `json:"capability"`
		Command    string   `json:"command"`
		Argv       []string `json:"argv"`
	}
	if json.Unmarshal(raw, &a) != nil || a.Capability != "" {
		return
	}
	cmd := strings.TrimSpace(a.Command)
	if cmd != "" {
		for _, sep := range []string{"\n", ";", "&&", "||", "|", "$("} {
			if strings.Contains(cmd, sep) {
				return
			}
		}
	} else if len(a.Argv) == 0 {
		return
	}
	_, stderrPart, hasStderr := strings.Cut(rep.Text, "\n[stderr]\n")
	if !hasStderr && !strings.HasPrefix(rep.Text, "[stderr]\n") {
		return
	}
	lowerErr := strings.ToLower(stderrPart)
	if !strings.Contains(lowerErr, "command not found") && !strings.Contains(lowerErr, ": not found") && !strings.Contains(lowerErr, "executable file not found") {
		return
	}
	rep.Text = appendHeaderControlTail(rep.Text, "[magterm.control] exit=127 optional_discover="+axCatalogSearchEntry)
}

// unknownJSONField extracts the field name from encoding/json's strict-decode error.
func unknownJSONField(msg string) (string, bool) {
	const marker = `json: unknown field "`
	i := strings.Index(msg, marker)
	if i < 0 {
		return "", false
	}
	rest := msg[i+len(marker):]
	j := strings.IndexByte(rest, '"')
	if j <= 0 {
		return "", false
	}
	return rest[:j], true
}

// unknownFieldHint turns a bare strict-decode rejection into a recovery path.
// The top-level field list is only asserted for issue/memo, whose recordEnvelope is known.
func unknownFieldHint(field string, raw json.RawMessage) string {
	var head struct {
		Capability string `json:"capability"`
		Operation  string `json:"operation"`
	}
	_ = json.Unmarshal(raw, &head)
	capName := strings.TrimSpace(head.Capability)
	op := strings.ToLower(strings.TrimSpace(head.Operation))
	parts := []string{fmt.Sprintf("字段 %q 不被该调用接受", field)}
	if capName == "issue" || capName == "memo" {
		v := recordEnvelope{Capability: capName, Operation: op}
		if err := v.normalize(); err == nil {
			if contract, ok := registeredContractByHelp(v.Capability + "." + v.Operation); ok {
				op = contract.Key
				properties, _ := contract.Schema["properties"].(map[string]any)
				if _, supported := properties[field]; supported {
					return fmt.Sprintf("字段 %q 请放在 %s 的 arguments 中", field, op)
				}
				if field == "state" && properties["status"] != nil {
					return fmt.Sprintf("%s 使用 arguments.status", op)
				}
			}
		}
		switch field {
		case "friction":
			parts = append(parts, `上报体验摩擦请改用: exec(capability="issue",operation="report",arguments={"body":"..."})`)
		case "task":
			parts = append(parts, `登记本会话请单独调用: exec(capability="collab",operation="checkin",arguments={"role":"..."})`)
		case "done":
			parts = append(parts, `交班请单独调用: exec(done="一句话小结")`)
		case "ack_ids":
			parts = append(parts, `签收请单独调用 exec(capability="collab",operation="ack",arguments={"message_ids":["cm_..."]})`)
		case "reply_to", "reply_body":
			parts = append(parts, `回复请单独调用 exec(capability="collab",operation="reply",arguments={"reply_to":"cm_...","body":"..."})`)
		default:
			parts = append(parts, fmt.Sprintf("请省略字段 %q，并按操作参数重新调用", field))
		}
		if strings.HasPrefix(op, capName+".") {
			return strings.Join(parts, "；") + fmt.Sprintf("；查询参数 "+axCatalogInspectFmt, op)
		}
	} else if capName == "collab" {
		switch field {
		case "text", "content", "message":
			parts = append(parts, `collab/send 消息正文请使用 arguments={"to":"...","body":"..."}`)
		case "title":
			parts = append(parts, `collab/checkin 会话职责请使用 arguments={"role":"...","summary":"..."}`)
		case "ack_ids", "ids", "id":
			parts = append(parts, `collab/ack 签收列表请放入 arguments={"message_ids":["cm_..."]}（或顶层 ack_ids）`)
		default:
			parts = append(parts, "collab 业务参数请放入 arguments，可用字段请查 catalog/search")
		}
	} else if capName != "" {
		parts = append(parts, "exec 的 command/argv 形态与 capability+operation 形态互斥；capability+operation 的业务参数放进 arguments，该能力可用的顶层字段请用 catalog/inspect 核对；登记会话请单独调用 collab/checkin")
	}
	if query := strings.TrimSpace(capName + " " + op); query != "" {
		parts = append(parts, fmt.Sprintf(`查询参数: exec(capability="catalog",operation="search",arguments={"query":%q})`, query))
	} else {
		parts = append(parts, "查询帮助: "+axCatalogSearchEntry)
	}
	return strings.Join(parts, "；")
}
