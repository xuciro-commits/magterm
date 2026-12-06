package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"magterm/internal/engine"
	"magterm/internal/mcp"
)

type executionCall struct {
	ctx                 context.Context
	s                   *engine.Store
	p                   engine.Principal
	execNode            string
	targetNode, baseURL string
	traceID             uint64
	collabWorker        engine.CollabWorker
	dispatchStart       time.Time
	effect              *engine.Effect
}
type sessionOperation struct {
	action   string
	help     operationSpec
	readOnly bool
	run      func(executionCall, SessionArgs) (ToolReply, error)
}

var sessionOperations []sessionOperation

func buildSessionOperations() []sessionOperation {
	return []sessionOperation{
		{action: "open", help: operationSpec{"session.open", "Open a terminal / 打开终端", "pty terminal open interactive 交互 终端", `session(action="open",cwd="...")`}, readOnly: false, run: runSessionOpen},
		{action: "exec", help: operationSpec{"session.exec", "Execute in terminal / 终端执行", "pty session command 执行 交互", `session(action="exec",id="SESSION_ID",command="...")`}, readOnly: false, run: runSessionExec},
		{action: "resize", help: operationSpec{"session.resize", "Resize terminal / 调整终端大小", "pty resize cols rows 终端 尺寸", `session(action="resize",id="SESSION_ID",cols=120,rows=36)`}, readOnly: false, run: runSessionResize},
		{action: "list", help: operationSpec{"session.list", "List terminals / 查看终端", "pty session list 终端 列表", `session(action="list")`}, readOnly: true, run: runSessionList},
		{action: "visible", help: operationSpec{"session.visible", "Open visible desktop terminal / 打开现场可见终端", "现场终端 可见 交互 同屏 Windows macOS Linux visible terminal", `session(node="DESKTOP_NODE",action="visible") — Windows/macOS/Linux with a logged-in desktop; headless or plain SSH cannot silently downgrade.`}, run: runVisibleLocal},
		{action: "wait-input", help: operationSpec{"session.wait-input", "Wait for local terminal input / 现场终端持续交互", "终端 等用户输入 续挂 回复 stdin local input continuous interaction", `session(node="DESKTOP_NODE",action="wait-input",id="SESSION_ID",command="你的问题或回复") — automatically starts the first IO. Thereafter reply, then io(stream="interaction",cursor=next_cursor,yield_ms=30000). IO yield sets this single input round (default 30s, max 60s); session wait_ms sets AI per-round cap (user cap default 60s), session yield_ms sets initial automatic IO. j + Enter or F2 extends by 5s within both caps, without ending the read. System shows countdown. Transport may return early; continue same cursor, never reset an ongoing round. No total call limit. Timed_out ends only the input round; Ctrl+C or session(close) hangs up. No pending IO = background reception. Reply promptly and continue IO; no automatic host wake.`}, run: runVisibleWaitLocal},
		{action: "close", help: operationSpec{"session.close", "Close terminal / 关闭终端", "pty session close 终端 关闭", `session(action="close",id="SESSION_ID")`}, readOnly: false, run: runSessionClose},
	}
}
func sessionOperationByAction(action string) (sessionOperation, bool) {
	for _, op := range sessionOperations {
		if op.action == action {
			return op, true
		}
	}
	return sessionOperation{}, false
}
func sessionActionNames() string {
	var names []string
	for _, op := range sessionOperations {
		names = append(names, op.action)
	}
	return strings.Join(names, "、")
}
func sessionHelpEntries() []operationSpec {
	out := make([]operationSpec, 0, len(sessionOperations))
	for _, op := range sessionOperations {
		out = append(out, op.help)
	}

	return out
}
func sessionContracts() []operationContract {
	schema := mcp.InputSchemaFor[SessionArgs]()
	out := make([]operationContract, 0, len(sessionOperations))
	for _, op := range sessionOperations {
		out = append(out, operationContract{Key: op.help.key, ReadOnly: op.readOnly, Schema: schema, Route: "session:" + op.action})
	}
	return out
}

func runSessionOpen(c executionCall, v SessionArgs) (ToolReply, error) {
	ctx := c.ctx
	s := c.s
	p := c.p
	execNode := c.execNode
	traceID := c.traceID
	collabWorker := c.collabWorker
	dispatchStart := c.dispatchStart
	usePTY := true
	if v.PTY != nil {
		usePTY = *v.PTY
	}
	mode := "pty"
	if !usePTY {
		mode = "stream"
	}
	spec := engine.Spec{
		Node:           execNode,
		Workspace:      v.Workspace,
		RequestID:      v.RequestID,
		Mode:           mode,
		Persistent:     true,
		InitialCommand: v.Command,
		Cwd:            v.Cwd,
		Env:            v.Env,
		Cols:           v.Cols,
		Rows:           v.Rows,
	}
	j, sl, reused, err := s.SessionOpenWithIdempotency(ctx, p, spec)
	if err != nil {
		return ToolReply{}, err
	}
	s.Routes.Bind(traceID, j.ID)
	if reused {
		s.RefreshTaskWorker(j.ID, collabWorker.ID, false, j.Cwd)
	} else {
		s.BindTaskWorker(j.ID, collabWorker.ID, false, j.Cwd)
	}
	*c.effect = engine.EffectUnknown
	if v.Command != "" && !reused && j.Active() {
		waitMs := resolveYieldMs(v.YieldMs, v.WaitMs, DefaultYieldMs, dispatchStart)
		if waitMs == 0 {
			waitMs = 1
		}
		t0 := time.Now()
		j, sl, err = s.SessionExec(ctx, p, j.ID, v.Command, waitMs)
		s.Routes.Waited(traceID, time.Since(t0).Milliseconds())
		if err != nil {
			return ToolReply{}, err
		}
		rep := buildSessionExecReply(j, sl, time.Since(t0).Milliseconds())
		rep.Text = attachNodeHeader(rep.Text, j.Node)
		return rep, nil
	}
	reusedPart := ""
	if reused {
		reusedPart = " reused=true"
	}
	hdr := fmt.Sprintf("session=%s state=%s mode=%s pid=%d cols=%d rows=%d cwd=%s%s",
		j.ID, j.State, j.Mode, j.PID, j.Cols, j.Rows, j.Cwd, reusedPart)
	body := formatStreamBody(sl, j, "utf8")
	if strings.TrimSpace(body) != "" {
		hdr += "\n" + body
	}
	return ToolReply{Text: attachNodeHeader(hdr, j.Node), Effect: j.Effect, IsError: !j.Active() && j.State != "succeeded"}, nil

}

func runSessionExec(c executionCall, v SessionArgs) (ToolReply, error) {
	ctx := c.ctx
	s := c.s
	p := c.p
	execNode := c.execNode
	traceID := c.traceID
	dispatchStart := c.dispatchStart
	if v.ID == "" || v.Command == "" {
		return ToolReply{}, errors.New("session exec 需要提供会话 id 与 command")
	}
	if j, e := s.Job(p, v.ID); e == nil && j.Node == execNode {
		s.Routes.Bind(traceID, v.ID)
	}
	waitMs := resolveYieldMs(v.YieldMs, v.WaitMs, DefaultYieldMs, dispatchStart)
	if waitMs == 0 {
		waitMs = 1
	}
	t0 := time.Now()
	j, sl, err := s.SessionExec(ctx, p, v.ID, v.Command, waitMs)
	s.Routes.Waited(traceID, time.Since(t0).Milliseconds())
	if err != nil {
		return ToolReply{}, err
	}
	rep := buildSessionExecReply(j, sl, time.Since(t0).Milliseconds())
	rep.Text = attachNodeHeader(rep.Text, j.Node)
	return rep, nil

}

func runSessionResize(c executionCall, v SessionArgs) (ToolReply, error) {
	ctx := c.ctx
	s := c.s
	p := c.p
	if v.ID == "" || v.Cols == 0 || v.Rows == 0 {
		return ToolReply{}, errors.New("session resize 需要提供 id、cols 与 rows")
	}
	j, err := s.ResizeSession(ctx, p, v.ID, v.Cols, v.Rows)
	if err != nil {
		return ToolReply{}, err
	}
	txt := fmt.Sprintf("session=%s state=%s cols=%d rows=%d cwd=%s", j.ID, j.State, j.Cols, j.Rows, j.Cwd)
	return ToolReply{Text: attachNodeHeader(txt, j.Node)}, nil

}

func runSessionClose(c executionCall, v SessionArgs) (ToolReply, error) {
	s := c.s
	p := c.p
	if v.ID == "" {
		return ToolReply{}, errors.New("session close 需要提供 id")
	}
	j, err := s.Cancel(p, v.ID)
	if err != nil {
		return ToolReply{}, err
	}
	txt := fmt.Sprintf("session=%s state=%s", j.ID, j.State)
	return ToolReply{Text: attachNodeHeader(txt, j.Node)}, nil

}

func runSessionList(c executionCall, v SessionArgs) (ToolReply, error) {
	s := c.s
	p := c.p
	execNode := c.execNode
	nodeFilter := ""
	if execNode != "local" {
		nodeFilter = execNode
	}
	list, err := s.SessionsByNode(p, nodeFilter)
	if err != nil {
		return ToolReply{}, err
	}
	if len(list) == 0 {
		return ToolReply{Text: "no active sessions"}, nil
	}
	var lines []string
	now := time.Now().UnixMilli()
	for _, j := range list {
		ln := fmt.Sprintf("session=%s mode=%s pid=%d cols=%dx%d uptime=%s cwd=%s",
			j.ID, j.Mode, j.PID, j.Cols, j.Rows, formatElapsed(now-j.Created), j.Cwd)
		lines = append(lines, attachNodeHeader(ln, j.Node))
	}
	return ToolReply{Text: strings.Join(lines, "\n")}, nil

}

func verifyVisibleReceipt(rep ToolReply, action string) (ToolReply, error) {
	if rep.IsError {
		return rep, nil
	}
	key := "visible_session_v1"
	if action == "wait-input" {
		key = "visible_interaction_v1"
	}
	if ok, _ := rep.Structured[key].(bool); !ok {
		return ToolReply{}, engine.WithEffect(errors.New("远端不支持现场终端协议，或未返回明确启动回执；没有将普通会话冒充现场会话"), engine.EffectUnknown)
	}
	if action == "wait-input" {
		rep = withLiveIOHint(rep)
	}
	return rep, nil
}

func verifyInteractionReceipt(rep ToolReply) (ToolReply, error) {
	if rep.IsError {
		return rep, nil
	}
	if ok, _ := rep.Structured["visible_interaction_v1"].(bool); !ok {
		return ToolReply{}, engine.WithEffect(errors.New("远端不支持持续交互输出，请升级受控端"), engine.EffectNone)
	}
	return withLiveIOHint(rep), nil
}

// Not a one-time AX edge: live assistance must remind on every reply/empty read.
func withLiveIOHint(rep ToolReply) ToolReply {
	if rep.Structured == nil {
		return rep
	}
	if armed, ok := rep.Structured["wait_armed"].(bool); ok && !armed {
		return rep
	}
	rep.Structured["io_required"] = true
	// Rebuild the continuation for the caller's original route; do not expose
	// an inner gateway's local resume command or duplicate the reminder.
	lines := strings.Split(rep.Text, "\n")
	kept := lines[:0]
	for _, line := range lines {
		if !strings.HasPrefix(line, "[magterm.interaction] io_required=true") {
			kept = append(kept, line)
		}
	}
	rep.Text = strings.Join(kept, "\n")
	delete(rep.Structured, "resume_io")
	_, id, cursor, hasCursor, _ := parseStatusHeaderAX(rep)
	if id == "" {
		id, _ = rep.Structured["session"].(string)
	}
	if id != "" && hasCursor {
		resume := strings.TrimSuffix(axResumeIO(rep, id, cursor, true), ")") + ",yield_ms=30000)"
		rep.Structured["resume_io"] = resume
		rep.Text += "\n[magterm.interaction] io_required=true resume=" + resume + "; live assistance: continue io using next_cursor; empty/extended-only reads continue the same round; timed_out ends only this round. AI chooses its own wait budget; coordinate with user. No IO = background reception. Explicitly notify before ending the host turn. No automatic host wake."
	} else {
		rep.Text += "\n[magterm.interaction] io_required=true; continue io using next_cursor from the last read (do not reset cursor). AI chooses its own wait budget; coordinate with user. No IO = background reception. Explicitly notify before ending the host turn. No automatic host wake."
	}
	return rep
}

// An AI doing other work in the same conversation must not silently leave
// a live assistance session without IO. Cursor remains caller-owned.
func observeLiveAssistance(s *engine.Store, p engine.Principal, worker, node, tool string, raw json.RawMessage, rep *ToolReply) {
	if worker == "" || rep == nil {
		return
	}
	var request struct {
		ID     string `json:"id"`
		Action string `json:"action"`
	}
	_ = json.Unmarshal(raw, &request)
	if tool == "session" && request.Action == "close" {
		s.ObserveLiveIO(p.Name, worker, node, request.ID, false)
		return
	}
	if enabled, _ := rep.Structured["visible_interaction_v1"].(bool); enabled {
		_, id, _, _, _ := parseStatusHeaderAX(*rep)
		if id == "" {
			id, _ = rep.Structured["session"].(string)
		}
		if active, ok := rep.Structured["wait_armed"].(bool); ok {
			s.ObserveLiveIO(p.Name, worker, node, id, active)
		}
		return // interaction receipts already carry an explicit continuation
	}
	refs := s.PendingLiveIO(p.Name, worker)
	if len(refs) == 0 {
		return
	}
	if rep.Structured == nil {
		rep.Structured = map[string]any{}
		rep.SyntheticStructured = true
	}
	rep.Structured["live_io_pending"] = refs
	if rep.Native != nil || len(rep.Contents) > 0 {
		return
	}
	for _, ref := range refs {
		rep.Text += fmt.Sprintf("\n[magterm.interaction] io_required=true: live assistance has no pending IO; after this task resume io(node=%q,id=%q,stream=\"interaction\",cursor=last_received_next_cursor,yield_ms=30000), or explicitly hang up.", ref.Node, ref.ID)
	}
}
