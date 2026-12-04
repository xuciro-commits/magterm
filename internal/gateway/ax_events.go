package gateway

import (
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"magterm/internal/engine"
)

// Minimal AX Hook Contract for serial integration with Workstream A (tools.go / capabilities.go):
//  1. Normal dispatches ALREADY flow through applyPiggybackReply / invokeCollabCapability,
//     delivering Level HUD ([ax.hud]) and Edge templates ([magterm.control]) automatically.
//  2. Dispatch error paths in tools.go can wrap returned errors with AnnotateAXDispatchError(name, traceRaw, err).
//  3. Failed ToolReply paths (rep.IsError == true) can call AnnotateAXToolReplyError(name, traceRaw, &rep).
const axCatalogSearchEntry = `exec(capability="catalog",operation="search",arguments={"query":"..."})`
const axCatalogInspectFmt = `exec(capability="catalog",operation="inspect",arguments={"id":%q})`

// formatMailEdgeControl generates one concise, schema-cache-safe action template
// for a batch of newly claimed messages without repeating message bodies or
// treating pure 'note' FYI messages as reply obligations.
func formatMailEdgeControl(claimed []engine.CollabMessage) string {
	if len(claimed) == 0 {
		return ""
	}
	var taskInviteID, replyTargetID string
	var actionableCount int
	for _, m := range claimed {
		if m.Kind == "task" {
			taskInviteID = m.ID
			actionableCount++
		} else if m.Kind != "note" {
			replyTargetID = m.ID
			actionableCount++
		}
	}
	if taskInviteID != "" {
		return fmt.Sprintf(`[magterm.control] receipt=ack_required task_invite=%s action=exec(capability="collab",operation="reply",arguments={"reply_to":%q,"body":"接受/拒绝/阻塞说明..."}); ack_alone_does_not_accept_task`, taskInviteID, taskInviteID)
	}
	if actionableCount > 0 && replyTargetID != "" {
		return fmt.Sprintf(`[magterm.control] receipt=ack_required reply_example=exec(capability="collab",operation="reply",arguments={"reply_to":%q,"body":"..."}); action=collab/ack args.message_ids=received_message_ids`, replyTargetID)
	}
	lastID := claimed[len(claimed)-1].ID
	// Pure 'note' batch: provide optional reply syntax once (so the model never greps source if it chooses to reply) while explicitly stating no reply is required.
	return fmt.Sprintf(`[magterm.control] receipt=ack_required note_only=true no_reply_required=true optional_reply=exec(capability="collab",operation="reply",arguments={"reply_to":%q,"body":"..."}); action=collab/ack args.message_ids=received_message_ids`, lastID)
}

// parseStatusHeaderAX extracts structured fields strictly from the trusted
// gateway status header line, never reading command stdout or stderr.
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

// Route is a canonical header field, not command output. Local calls keep
// the short form; remote continuation always retains the original node.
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
	if hasCursor {
		args += fmt.Sprintf(",cursor=%d", cursor)
	}
	return "io(" + args + ")"
}

// computeAXExecutionEdgeHints emits one-shot, edge-triggered continuation
// templates for newly yielded background jobs or human-confirmation waits.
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
			if hasCursor {
				hints = append(hints, "job_yielded=true resume="+axResumeIO(rep, jobID, nextCursor, true))
			} else {
				hints = append(hints, "job_yielded=true resume="+axResumeIO(rep, jobID, 0, false))
			}
		}
	}
	return hints, jobID
}

// AnnotateAXDispatchError classifies trusted gateway errors and appends one
// minimal, schema-safe recovery hint while preserving errors.Is and Effect.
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

	// 1. Permission / grant denial: state boundary factually, never suggest bypass or blind retry.
	if errors.Is(err, engine.ErrDenied) || strings.Contains(msg, "未授权") || strings.Contains(msg, "关闭跨智能体") || strings.Contains(msg, "超出授权工作区") {
		return wrap("当前客户端权限或授权节点/工作区范围不允许该操作；请勿切换通道绕过权限或自动重试可能有副作用的动作。")
	}

	// 2. Unknown capability or operation -> point directly to catalog search.
	if strings.Contains(msg, "未知能力") || strings.Contains(msg, "未知 collab 操作") ||
		strings.Contains(msg, "unknown capability") || strings.Contains(msg, "unsupported action") || strings.Contains(msg, "未知动作") {
		return wrap("查找受控能力与操作示例: " + axCatalogSearchEntry)
	}

	// 3. Missing required parameter or invalid target/message/job ID -> local corrective template.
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

// AnnotateAXToolReplyError attaches conservative, non-intrusive recovery hints
// to failed ToolReply headers without mutating raw stdout/stderr payloads.
// Not every exit=127 is a missing Magterm capability: subshells, scripts, and
// pipelines are left untouched; a discovery hint is attached ONLY when a simple
// single-line command fails with exit=127 and explicit shell command-not-found stderr.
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
