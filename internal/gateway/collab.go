package gateway

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"magterm/internal/engine"
	"magterm/internal/mcp"
)

const (
	workerSessionHeader = "X-Magterm-Worker-Session"
	mcpCallMetaHeader   = "X-Magterm-MCP-Meta"
)

const collabSessionInstructions = `会话身份与多智能体协作（极简规则）：
1. 身份锚定：返回首行出现 handle=ch_... 时，本对话后续 exec/session/io 必传 handle="ch_..."；新对话首条不传。
2. 顺风入职与交班：有原生会话身份或已绑定 handle 时，首条 exec 可顺手带 task="一句话说明你在干什么"，收工带 done="交班小结"（需关联事项时用 collab/done arguments={summary:"...",issue:"#N"}）；临时本地 MCP 连接不是会话；无状态 HTTP 或临时本地连接无有效身份时，先显式调 capability="collab", operation="checkin" 登记，再执行工作命令并沿用返回的 handle；只读发现及遗留任务续读/取消不自动建牌。
3. 收发消息：收到 [magterm.mail id=cm_...] 时，可调 exec(capability="collab", operation="reply", arguments={"reply_to":"cm_...","body":"..."})（或顺风带 reply_to+reply_body）；发错未读消息可调 operation="withdraw" 撤回。
4. 研发事项（Issues）：发现问题直接 exec(capability="issue",operation="create",...)；开工 issue/claim(id="#N")；提完代码 issue/ready(id="#N",fix_commit="<40位SHA>",evidence="测试证据")，发版门禁自动关单。
5. 长任务与终端模式：编译/测试等只关心终态的长任务优先用 io(id="...",stream="status",yield_ms=15000)，后台完工会在下次调用的 [ax.hud] completed=... 顺风提示；多行脚本或写文件请用非 PTY 的 exec，session 仅留给交互式终端。`

const localIdentityHint = `[magterm.control] identity=unbound; registration required before work: exec(capability="collab",operation="checkin"); reuse returned handle`

const collabGuide = `Conversation-scoped collaboration (no extra MCP tools). Native conversation identity auto-enrolls; a named local process alone is not a conversation. Check in before executing work if identity is unbound, reuse returned handle, and never pass from. Inline task/done can register or finish work. Inspect a specific operation for exact arguments. Message storage, transport, receipt and business acceptance are distinct.`

func extractRequestCallMeta(req *mcp.CallToolRequest) map[string]any {
	if req == nil {
		return nil
	}
	var merged map[string]any
	if req.Session != nil {
		if initM := req.Session.InitMeta(); len(initM) > 0 {
			merged = make(map[string]any, len(initM))
			for k, v := range initM {
				merged[k] = v
			}
		}
	}
	if req.Params != nil && len(req.Params.Meta) > 0 {
		if merged == nil {
			merged = make(map[string]any, len(req.Params.Meta))
		}
		for k, v := range req.Params.Meta {
			merged[k] = v
		}
	}
	return merged
}

func encodeMCPCallMetaHeader(meta map[string]any) string {
	if len(meta) == 0 {
		return ""
	}
	b, err := json.Marshal(meta)
	if err != nil || len(b) == 0 || len(b) > 4096 {
		return ""
	}
	return base64.RawURLEncoding.EncodeToString(b)
}

func decodeMCPCallMetaFromHTTP(r *http.Request) map[string]any {
	if r == nil {
		return nil
	}
	var out map[string]any
	if raw := strings.TrimSpace(r.Header.Get(mcpCallMetaHeader)); raw != "" && len(raw) <= 6144 {
		if b, err := base64.RawURLEncoding.DecodeString(raw); err == nil {
			_ = json.Unmarshal(b, &out)
		}
	}
	for _, hdr := range [][2]string{
		{"X-Openai-Session", "openai/session"},
		{"Openai-Conversation-Id", "openai/session"},
		{"X-Conversation-Id", "conversation_id"},
	} {
		if v := strings.TrimSpace(r.Header.Get(hdr[0])); v != "" {
			if out == nil {
				out = map[string]any{}
			}
			if _, exists := out[hdr[1]]; !exists {
				out[hdr[1]] = v
			}
		}
	}
	return out
}

// Called only at the HTTP ingress, after merging actual request metadata.
// Preserve legacy behavior for older clients. New stateless requests use
// explicit enrollment, a trusted native locator or a validated task/handle.
func applyHTTPConversationTransport(ctx context.Context, revision string) context.Context {
	v, _ := engine.CollabCallMetaFromContext(ctx)["io.modelcontextprotocol/protocolVersion"].(string)
	if v == "" {
		v = strings.TrimSpace(revision)
	}
	if v == "2026-07-28" {
		return engine.WithCollabStatelessHTTP(ctx)
	}
	return ctx
}

func statusHeaderLine(text string) string {
	rem := text
	inMail := false
	for rem != "" {
		line, rest, hasNL := strings.Cut(rem, "\n")
		trimmed := strings.TrimSpace(line)
		if inMail {
			if trimmed == "[/magterm.mail]" {
				inMail = false
			}
			if !hasNL {
				return ""
			}
			rem = rest
			continue
		}
		if strings.HasPrefix(trimmed, "[magterm.mail ") {
			inMail = true
			if !hasNL {
				return ""
			}
			rem = rest
			continue
		}
		if strings.HasPrefix(trimmed, "[magterm.mail.more]") ||
			strings.HasPrefix(trimmed, "[magterm.radar]") ||
			strings.HasPrefix(trimmed, "[magterm.control]") ||
			strings.HasPrefix(trimmed, "[magterm.lifecycle]") ||
			strings.HasPrefix(trimmed, "[ax.hud]") ||
			strings.HasPrefix(trimmed, "[magterm.reply ") {
			if !hasNL {
				return ""
			}
			rem = rest
			continue
		}
		return line
	}
	return ""
}

func attachWorkerIdentityHeader(text string, w engine.CollabWorker) string {
	if text == "" || w.ID == "" {
		return text
	}
	first, rest, hasNL := strings.Cut(text, "\n")
	if !strings.Contains(first, " worker=") {
		first += " worker=" + w.ID
	}
	if w.IdentityKind != "native" && w.SelfHandle() != "" && !strings.Contains(first, " handle=") {
		first += " handle=" + w.SelfHandle()
	}
	if hasNL {
		return first + "\n" + rest
	}
	return first
}

// Preserve the ability to stop old work without inventing a conversation.
func isRecoverySignal(v string) bool {
	switch strings.ToUpper(strings.TrimSpace(v)) {
	case "", "CANCEL", "TERM", "KILL", "SIGTERM", "SIGKILL", "INT", "SIGINT":
		return true
	default:
		return false
	}
}

func prepareDispatchCollab(ctx context.Context, s *engine.Store, p engine.Principal, node, tool string, raw json.RawMessage) (worker engine.CollabWorker, allowPiggyback bool, includeRadar bool, replyBanner string, replyErr error) {
	if s == nil || p.Admin || p.Delegated {
		return engine.CollabWorker{}, false, false, "", nil
	}
	sessKey := engine.CollabSessionFromContext(ctx)
	callMeta := engine.CollabCallMetaFromContext(ctx)

	callStartSeq := s.NextCollabCausalSeq()

	var meta struct {
		Handle     string         `json:"handle"`
		Task       string         `json:"task"`
		Done       string         `json:"done"`
		ReplyTo    string         `json:"reply_to"`
		ReplyBody  string         `json:"reply_body"`
		RequestID  string         `json:"request_id"`
		AckIDs     []string       `json:"ack_ids"`
		Capability string         `json:"capability"`
		Operation  string         `json:"operation"`
		Arguments  map[string]any `json:"arguments"`
		Cwd        string         `json:"cwd"`
		ID         string         `json:"id"`
		Action     string         `json:"action"`
		Command    string         `json:"command"`
		Argv       []string       `json:"argv"`
		Encoding   string         `json:"encoding"`
	}
	if len(raw) != 0 {
		if err := json.Unmarshal(raw, &meta); err != nil {
			return engine.CollabWorker{}, false, false, "", engine.WithEffect(err, engine.EffectNone)
		}
	}

	capName := strings.TrimSpace(meta.Capability)
	opName := strings.TrimSpace(meta.Operation)
	enc := strings.ToLower(strings.TrimSpace(meta.Encoding))

	if tool == "exec" && capName == "collab" {
		return engine.CollabWorker{}, false, false, "", nil
	}

	explicitCwd := strings.TrimSpace(meta.Cwd) != ""
	cwd := strings.TrimSpace(meta.Cwd)
	if cwd == "" && meta.ID != "" && !engine.IsRPCTask(meta.ID) {
		if j, err := s.Job(p, meta.ID); err == nil && j.Cwd != "" {
			cwd = j.Cwd
			explicitCwd = true
		}
	}
	fallbackCwd := ""
	if cwd == "" && isLocalNode(node) && p.Workspace != "" {
		if w, err := s.Workspace(p, p.Workspace); err == nil && w.Root != "" {
			fallbackCwd = w.Root
		}
	}

	cmdSummary := strings.TrimSpace(meta.Command)
	if cmdSummary == "" && len(meta.Argv) > 0 {
		cmdSummary = strings.Join(meta.Argv, " ")
	}
	if cmdSummary == "" && capName != "" {
		cmdSummary = capName
		if opName != "" {
			cmdSummary += "/" + opName
		}
	}

	toolLabel := tool
	if tool == "session" && meta.Action != "" {
		toolLabel = "session/" + meta.Action
	} else if tool == "exec" && capName != "" {
		toolLabel = "exec/" + capName
	}

	convHandle := strings.TrimSpace(meta.Handle)
	// Downstream capability arguments belong to that capability, not to identity.
	if capName == "catalog" {
		var err error
		convHandle, err = operationHandle(meta.Handle, meta.Arguments)
		if err != nil {
			return engine.CollabWorker{}, false, false, "", err
		}
	}
	taskSummary := strings.TrimSpace(meta.Task)
	if taskSummary == "" && meta.Arguments != nil {
		taskSummary, _ = meta.Arguments["task"].(string)
	}
	isRealWork := (tool == "exec" && capName == "" && (strings.TrimSpace(meta.Command) != "" || len(meta.Argv) > 0)) ||
		(tool == "session" && (meta.Action == "exec" || (meta.Action == "open" && strings.TrimSpace(meta.Command) != "")))

	transportOnly := requiresExplicitIdentity(ctx)
	taskID := meta.ID
	if transportOnly {
		// Knowing a task ID is not proof of conversation identity. Old
		// tasks remain accessible under their existing principal grants.
		taskID = ""
	}
	w := s.TouchWorker(p, engine.CollabTouchInput{
		StatelessHTTP:   engine.CollabStatelessHTTP(ctx),
		SessionKey:      sessKey,
		CallMeta:        callMeta,
		ConvHandle:      convHandle,
		TaskID:          taskID,
		Node:            node,
		Cwd:             cwd,
		ExplicitCwd:     explicitCwd,
		FallbackCwd:     fallbackCwd,
		Task:            taskSummary,
		ClearDoneOnWork: isRealWork && strings.TrimSpace(meta.Done) == "",
		Tool:            toolLabel,
		Command:         cmdSummary,
	})
	if w.ID == "" && transportOnly {
		if len(meta.AckIDs) > 0 || meta.ReplyTo != "" || meta.ReplyBody != "" || meta.Done != "" || convHandle != "" {
			return w, false, false, "", engine.WithEffect(errors.New("会话身份未绑定；请携带有效 handle，或新会话先 collab/checkin"), engine.EffectNone)
		}
		// Bootstrap queries and recovery of existing tasks are not new work.
		// No inferred conversation identity, no successful-work banner spam.
		// Legacy task access retains its existing authorization, but never
		// implicitly attributes an unbound historical job to a new worker.
		switch tool {
		case "nodes", "jobs":
			return w, false, false, "", nil
		case "io":
			var v IOArgs
			if json.Unmarshal(raw, &v) == nil && v.ID != "" && v.Stdin == "" && v.StdinBase64 == "" && !v.EOF && isRecoverySignal(v.Signal) {
				return w, false, false, "", nil
			}
		case "session":
			if meta.Action == "list" || (meta.ID != "" && (meta.Action == "status" || meta.Action == "close")) {
				return w, false, false, "", nil
			}
		}
		return w, false, false, "", engine.WithEffect(errors.New(localIdentityHint), engine.EffectNone)
	}
	s.AutoAckPriorDelivered(w, callStartSeq)

	if len(meta.AckIDs) > 0 {
		if ids, err := s.AcknowledgeCollabMessages(w, meta.AckIDs); err != nil {
			replyBanner = "[magterm.control] ack=failed; use collab/ack with IDs received by THIS conversation"
		} else {
			replyBanner = fmt.Sprintf("[magterm.control] ack=ok count=%d", len(ids))
		}
	}
	if strings.TrimSpace(meta.ReplyTo) != "" || strings.TrimSpace(meta.ReplyBody) != "" {
		if strings.TrimSpace(meta.ReplyTo) == "" || strings.TrimSpace(meta.ReplyBody) == "" {
			return w, false, false, "", engine.WithEffect(errors.New("顺风回复需同时提供 reply_to（原消息 ID）与 reply_body（回复内容）"), engine.EffectNone)
		}
		sentMsg, dState, sErr := s.SendCollabMessage(p, "", engine.CollabSendSpec{
			FromWorker: w.ID,
			RequestID:  meta.RequestID,
			ReplyTo:    strings.TrimSpace(meta.ReplyTo),
			Kind:       "reply",
			Body:       meta.ReplyBody,
		})
		if sErr != nil {
			return w, false, false, "", sErr
		}
		toStr := sentMsg.ToWorker
		if toStr == "" {
			toStr = sentMsg.ToActor
		}
		if replyBanner != "" {
			replyBanner += "\n"
		}
		replyBanner += fmt.Sprintf("[magterm.reply id=%s reply_to=%s to=%s delivery=%s thread=%s]", sentMsg.ID, sentMsg.ReplyToID, toStr, dState, sentMsg.ThreadID)
	}

	isTextEncoding := (enc == "" || enc == "utf8") && !typedEncoding(enc)
	attachIdentity := isTextEncoding && !(tool == "nodes" && strings.HasPrefix(meta.Action, "skills/"))
	includeRadar = isTextEncoding && (tool == "exec" || tool == "session") && capName == ""
	return w, attachIdentity, includeRadar, replyBanner, nil
}

func finalizeClaimedDelivery(ctx context.Context, s *engine.Store, workerID string, claimed []engine.CollabMessage) {
	if s == nil || len(claimed) == 0 {
		return
	}
	s.FinalizeCollabClaims(claimed, workerID, ctx != nil && ctx.Err() != nil)
}

func applyPiggybackReply(ctx context.Context, s *engine.Store, p engine.Principal, worker engine.CollabWorker, allowPiggyback, includeRadar bool, replyBanner string, rep *ToolReply, executionReply ...bool) {
	if s == nil || !allowPiggyback || worker.ID == "" || rep == nil || rep.IsError {
		return
	}
	if len(rep.Contents) > 0 || rep.Native != nil {
		hud := s.ComputeWorkerHUD(p, worker, nil, "")
		hasUnread := hud.Unread > 0 || s.HasPendingCollabMail(p, worker)
		if hasUnread || !hud.Empty() {
			unreadHint := `未读消息待领取: exec(capability="collab",operation="inbox",arguments={})`
			if rep.Native != nil {
				cp := *rep.Native
				meta := mcp.Meta{}
				for k, v := range cp.Meta {
					meta[k] = v
				}
				if hasUnread {
					meta["magterm/collab_unread"] = unreadHint
				}
				if !hud.Empty() {
					meta["magterm/ax_hud"] = hud
				}
				cp.Meta = meta
				rep.Native = &cp
			} else if rep.Structured != nil {
				if hasUnread {
					rep.Structured["collab_unread"] = unreadHint
				}
				if !hud.Empty() {
					rep.Structured["ax_hud"] = hud
				}
			}
		}
		return
	}
	rep.Text = attachWorkerIdentityHeader(rep.Text, worker)
	if rep.Structured != nil {
		rep.Structured["worker"] = worker.ID
		if worker.IdentityKind != "native" && worker.SelfHandle() != "" {
			rep.Structured["handle"] = worker.SelfHandle()
		}
	}
	claimed, banner, mailErr := s.ClaimPiggybackEnvelope(p, worker, includeRadar)
	if mailErr != nil {
		banner = "[magterm.control] mail_delivery=unavailable; retry collab/inbox"
	}
	finalizeClaimedDelivery(ctx, s, worker.ID, claimed)

	claimedIDs := make([]string, 0, len(claimed))
	for _, m := range claimed {
		claimedIDs = append(claimedIDs, m.ID)
	}
	var execEdgeHints []string
	var currentJobID string
	if len(executionReply) > 0 && executionReply[0] {
		execEdgeHints, currentJobID = computeAXExecutionEdgeHints(s, worker, *rep)
	}
	if rep.Structured != nil && len(claimed) > 0 {
		rep.Structured["mail"] = claimed
	}
	hud := s.ComputeWorkerHUD(p, worker, claimedIDs, currentJobID)
	hudStr := s.FilterWorkerHUDText(worker.ID, hud)

	var prefixes []string
	if replyBanner != "" {
		if strings.HasPrefix(replyBanner, "[magterm.control]") && !strings.Contains(replyBanner, "\n") && banner == "" && rep.Text != "" {
			rep.Text = appendHeaderControlTail(rep.Text, replyBanner)
		} else {
			prefixes = append(prefixes, replyBanner)
		}
	}
	if banner != "" {
		prefixes = append(prefixes, banner)
	}
	if mailCtrl := formatMailEdgeControl(claimed); mailCtrl != "" {
		prefixes = append(prefixes, mailCtrl)
	}
	var controlTail []string
	controlTail = append(controlTail, execEdgeHints...)
	if p.AllowsCollab() && (worker.LastTool == "exec" || strings.HasPrefix(worker.LastTool, "session")) {
		if _, onboardMsg := s.NextOnboardingPrompt(worker.ID); onboardMsg != "" {
			controlTail = append(controlTail, onboardMsg)
		}
	}
	if hint := s.CollabControlHint(worker, p.AllowsCollab()); hint != "" {
		controlTail = append(controlTail, strings.TrimPrefix(hint, "[magterm.control] "))
	}
	if hud.Unread > 0 && len(claimed) == 0 {
		controlTail = append(controlTail, `inbox=exec(capability="collab",operation="inbox",arguments={})`)
	}
	var tailBlocks []string
	if len(controlTail) > 0 {
		mergedHint := "[magterm.control] " + strings.Join(controlTail, "; ")
		tailBlocks = append(tailBlocks, mergedHint)
		if rep.Structured != nil {
			rep.Structured["collab_control"] = mergedHint
		}
	}
	if hudStr != "" {
		tailBlocks = append(tailBlocks, hudStr)
		if rep.Structured != nil {
			rep.Structured["ax_hud"] = hud
		}
	}
	if len(tailBlocks) > 0 {
		if len(prefixes) == 0 && rep.Text != "" {
			rep.Text = appendHeaderControlTail(rep.Text, strings.Join(tailBlocks, " "))
			return
		}
		prefixes = append(prefixes, tailBlocks...)
	}
	if len(prefixes) == 0 {
		return
	}
	combined := strings.Join(prefixes, "\n")
	if rep.Text != "" {
		rep.Text = combined + "\n" + rep.Text
	} else {
		rep.Text = combined
	}
}

func collabWakeContext(ctx context.Context, s *engine.Store, p engine.Principal, worker engine.CollabWorker, graceIfQueued time.Duration) (context.Context, func(), *bool) {
	woke := false
	if s == nil || worker.ID == "" || p.Admin || p.Delegated {
		return ctx, func() {}, &woke
	}
	mailCh, unreg, _ := s.RegisterCollabWaiter(worker.Actor, worker.ID, worker.Cwd, false)
	waitCtx, cancel := context.WithCancel(ctx)
	doneCh := make(chan struct{})
	finished := make(chan struct{})
	alreadyQueued := s.HasPendingCollabMail(p, worker)

	go func() {
		defer close(finished)
		if alreadyQueued {
			if graceIfQueued <= 0 {
				woke = true
				cancel()
				return
			}
			timer := time.NewTimer(graceIfQueued)
			defer timer.Stop()
			select {
			case <-timer.C:
				woke = true
				cancel()
			case <-mailCh:
				woke = true
				cancel()
			case <-doneCh:
			case <-ctx.Done():
			}
			return
		}
		select {
		case <-mailCh:
			woke = true
			cancel()
		case <-doneCh:
		case <-ctx.Done():
		}
	}()

	cleaned := false
	cleanup := func() {
		if cleaned {
			return
		}
		cleaned = true
		close(doneCh)
		unreg()
		cancel()
		<-finished
	}
	return waitCtx, cleanup, &woke
}

func stringSliceArg(v any) []string {
	switch raw := v.(type) {
	case []string:
		return raw
	case []any:
		out := make([]string, 0, len(raw))
		for _, item := range raw {
			if s, ok := item.(string); ok && strings.TrimSpace(s) != "" {
				out = append(out, strings.TrimSpace(s))
			}
		}
		return out
	}
	return nil
}

func invokeCollabCapability(ctx context.Context, s *engine.Store, p engine.Principal, node string, v ExecArgs, dispatchStart time.Time) (rep ToolReply, retErr error) {
	defer func() {
		if retErr != nil {
			rawArgs, _ := json.Marshal(v)
			retErr = AnnotateAXDispatchError("exec", rawArgs, retErr)
		}
	}()
	if v.Command != "" || len(v.Argv) > 0 || v.PTY || v.KeepStdin || v.Encoding != "" || len(v.Env) > 0 || v.Stdin != "" || v.StdinBase64 != "" {
		return ToolReply{}, engine.WithEffect(errors.New("collab capability cannot be combined with shell or stdin options"), engine.EffectNone)
	}
	if IsHumanGateStopped(s) {
		return ToolReply{}, engine.WithEffect(errors.New("智能体已被主人紧急熔断停止"), engine.EffectNone)
	}
	op := strings.ToLower(strings.TrimSpace(v.Operation))
	if op == "" {
		op = "board"
	}
	registered, ok := collabOperationByName(op)
	if !ok || registered.run == nil || registered.readOnly {
		return ToolReply{}, engine.WithEffect(fmt.Errorf("未知 collab 操作 %q，inspect collab.* in catalog", op), engine.EffectNone)
	}
	if op == "send" || op == "reply" {
		for _, key := range []string{"from", "from_worker"} {
			if raw, ok := v.Arguments[key]; ok {
				if !p.Admin && raw != nil && strings.TrimSpace(fmt.Sprint(raw)) != "" {
					return ToolReply{}, engine.WithEffect(fmt.Errorf("From 由网关根据当前会话自动识别，禁止手动指定 %s", key), engine.EffectNone)
				}
				delete(v.Arguments, key)
			}
		}
	}
	args := v.Arguments
	sessKey := engine.CollabSessionFromContext(ctx)
	callMeta := engine.CollabCallMetaFromContext(ctx)
	convHandle := strings.TrimSpace(v.Handle)
	if convHandle == "" && args != nil {
		convHandle, _ = args["handle"].(string)
	}
	callStartSeq := s.NextCollabCausalSeq()
	explicitWorker, _ := args["worker"].(string)
	argCwd := strings.TrimSpace(v.Cwd)
	if argCwd == "" && args != nil {
		argCwd, _ = args["cwd"].(string)
	}
	explicitCwd := strings.TrimSpace(argCwd) != ""
	fallbackCwd := ""
	if argCwd == "" && !p.Admin && isLocalNode(node) && p.Workspace != "" {
		if ws, err := s.Workspace(p, p.Workspace); err == nil && ws.Root != "" {
			fallbackCwd = ws.Root
		}
	}
	argTask := strings.TrimSpace(v.Task)
	if argTask == "" && args != nil {
		argTask, _ = args["task"].(string)
		if argTask == "" {
			argTask, _ = args["role"].(string)
		}
	}

	transportOnly := (engine.CollabStatelessHTTP(ctx) || engine.NamedLocalTransport(sessKey)) && !p.Admin && !p.Delegated
	if transportOnly && op != "checkin" && op != "board" && !engine.HasNativeConversation(p.Name, callMeta) {
		res, e := s.ResolveCollabIdentityReadOnly(p, engine.CollabReadOnlyIdentityInput{SessionKey: sessKey, CallMeta: callMeta, ConvHandle: convHandle, ExplicitWorker: explicitWorker})
		if e != nil || !res.Confirmed {
			return ToolReply{}, engine.WithEffect(errors.New("会话身份未绑定；请先 collab/checkin，后续沿用 handle"), engine.EffectNone)
		}
	}
	c := collabCall{ctx: ctx, s: s, p: p, node: node, v: v, op: op, dispatchStart: dispatchStart, sessKey: sessKey, callMeta: callMeta, convHandle: convHandle, callStartSeq: callStartSeq, explicitWorker: explicitWorker, argCwd: argCwd, explicitCwd: explicitCwd, fallbackCwd: fallbackCwd, argTask: argTask, transportOnly: transportOnly}
	return registered.run(&c)
}

type collabCall struct {
	ctx                                          context.Context
	s                                            *engine.Store
	p                                            engine.Principal
	node                                         string
	v                                            ExecArgs
	op                                           string
	dispatchStart                                time.Time
	sessKey                                      string
	callMeta                                     map[string]any
	convHandle                                   string
	callStartSeq                                 uint64
	explicitWorker, argCwd, fallbackCwd, argTask string
	explicitCwd, transportOnly                   bool
}

func (c *collabCall) touch() engine.CollabWorker {
	return c.s.TouchWorker(c.p, engine.CollabTouchInput{StatelessHTTP: engine.CollabStatelessHTTP(c.ctx), SessionKey: c.sessKey, CallMeta: c.callMeta, ConvHandle: c.convHandle, ExplicitWorker: c.explicitWorker, Node: c.node, Cwd: c.argCwd, ExplicitCwd: c.explicitCwd, FallbackCwd: c.fallbackCwd, Task: c.argTask, Tool: "collab/" + c.op})
}
func (c *collabCall) ackReceipt(w engine.CollabWorker) error {
	if w.ID == "" && len(c.v.AckIDs) > 0 {
		return engine.WithEffect(errors.New("请先绑定会话身份"), engine.EffectNone)
	}
	c.s.AutoAckPriorDelivered(w, c.callStartSeq)
	if len(c.v.AckIDs) == 0 {
		return nil
	}
	_, err := c.s.AcknowledgeCollabMessages(w, c.v.AckIDs)
	return err
}
func cleanCollabStrings(values []string) []string {
	out := make([]string, 0, len(values))
	for _, v := range values {
		if v = strings.TrimSpace(v); v != "" {
			out = append(out, v)
		}
	}
	return out
}

func runCollabCheckin(c *collabCall, a collabCheckinArgs) (ToolReply, error) {
	ctx := c.ctx
	s := c.s
	p := c.p
	node := c.node
	sessKey := c.sessKey
	callMeta := c.callMeta
	convHandle := c.convHandle
	explicitWorker := c.explicitWorker
	argCwd := c.argCwd
	explicitCwd := c.explicitCwd
	fallbackCwd := c.fallbackCwd
	argTask := c.argTask
	role := a.Role
	summary := a.Summary
	if role == "" && argTask != "" {
		role = argTask
	}
	if !p.AllowsCollab() && (a.HostKind != "" || a.HostLocator != "" || a.Listen != nil || len(a.Claims) != 0) {
		return ToolReply{}, engine.WithEffect(engine.ErrDenied, engine.EffectNone)
	}
	claims := cleanCollabStrings(a.Claims)
	w, err := s.CheckinWorker(p, sessKey, callMeta, engine.CollabCheckinSpec{
		StatelessHTTP: engine.CollabStatelessHTTP(ctx),
		Worker:        explicitWorker,
		Handle:        convHandle,
		Role:          role,
		Summary:       summary,
		Claims:        claims,
		Cwd:           argCwd,
		ExplicitCwd:   explicitCwd,
		FallbackCwd:   fallbackCwd,
		Node:          node,
	})
	if err == nil {
		if e := c.ackReceipt(w); e != nil {
			return ToolReply{}, e
		}
	}
	if err != nil {
		return ToolReply{}, err
	}
	if kind := a.HostKind; kind != "" {
		locator := a.HostLocator
		l, e := s.SetCollabLocator(p, w.ID, kind, locator, false)
		if e != nil {
			return ToolReply{}, e
		}
		w.HostKind, w.HostLocator, w.LocatorVerified = l.Kind, l.Locator, l.Verified
	}
	if a.Listen != nil {
		s.SetCollabListenIntent(w.ID, *a.Listen)
	}
	board, _ := s.CollabBoard(p, false, 0)
	var peers []engine.CollabWorker
	var lines []string
	lines = append(lines, fmt.Sprintf("state=ok op=checkin worker=%s identity=%s title=%q cwd=%s peers=%d", w.ID, w.IdentityKind, w.DisplayTitle, w.Cwd, max(0, len(board.Workers)-1)))
	for _, pw := range board.Workers {
		if pw.ID == w.ID {
			continue
		}
		peers = append(peers, pw)
		lines = append(lines, fmt.Sprintf("peer=%s title=%q state=%s node=%s cwd=%s cmd=%q claims=%v",
			pw.ID, pw.DisplayTitle, pw.State, pw.Node, pw.Cwd, pw.LastCommand, pw.Claims))
	}
	if peers == nil {
		peers = []engine.CollabWorker{}
	}
	rep := ToolReply{
		Text: strings.Join(lines, "\n"),
		Structured: map[string]any{
			"worker": w,
			"peers":  peers,
		},
	}
	applyPiggybackReply(ctx, s, p, w, true, false, "", &rep)
	return rep, nil

}

func runCollabDone(c *collabCall, a collabDoneArgs) (ToolReply, error) {
	ctx := c.ctx
	s := c.s
	p := c.p
	v := c.v
	if p.Admin || p.Delegated {
		return ToolReply{}, engine.WithEffect(errors.New("管理员无需调用 collab/done"), engine.EffectNone)
	}
	self := c.touch()
	if e := c.ackReceipt(self); e != nil {
		return ToolReply{}, e
	}
	sum := a.Summary
	if sum == "" {
		sum = a.Done
	}
	if sum == "" {
		sum = v.Done
	}
	wDone, err := completeWorkerTask(s, p, self.ID, sum)
	if err != nil {
		return ToolReply{}, err
	}
	rep := ToolReply{
		Text:       fmt.Sprintf("state=ok op=done lifecycle=done worker=%s summary=%q", wDone.ID, wDone.DoneSummary),
		Structured: map[string]any{"worker": wDone},
	}
	if issueRef := strings.TrimSpace(a.Issue); issueRef != "" {
		m, iErr := s.UpdateIssue(ctx, p, issueRef, engine.IssuePatch{Action: "comment", Comment: "交班小结：" + strings.TrimSpace(sum)}, engine.CollabReadOnlyIdentityInput{SessionKey: engine.CollabSessionFromContext(ctx), CallMeta: engine.CollabCallMetaFromContext(ctx), ConvHandle: wDone.SelfHandle()})
		if iErr == nil {
			rep.Text += fmt.Sprintf(" issue_commented=#%d", m.Seq)
		} else {
			rep.Text += fmt.Sprintf(" issue_note_err=%q", iErr.Error())
		}
	}
	applyPiggybackReply(ctx, s, p, wDone, true, false, "", &rep)
	return rep, nil

}

func runCollabWithdraw(c *collabCall, a collabWithdrawArgs) (ToolReply, error) {
	ctx := c.ctx
	s := c.s
	p := c.p
	var self engine.CollabWorker
	if !p.Admin && !p.Delegated {
		self = c.touch()
		if e := c.ackReceipt(self); e != nil {
			return ToolReply{}, e
		}
	}
	msgID := a.MessageID
	if msgID == "" {
		msgID = a.ID
	}
	m, err := s.WithdrawCollabMessage(p, self.ID, msgID)
	if err != nil {
		return ToolReply{}, err
	}
	rep := ToolReply{
		Text:       fmt.Sprintf("state=withdrawn id=%s to=%s", m.ID, firstNonEmpty(m.ToWorker, m.ToActor)),
		Structured: map[string]any{"message": m},
	}
	applyPiggybackReply(ctx, s, p, self, self.ID != "", false, "", &rep)
	return rep, nil

}

func runCollabBoard(c *collabCall, a collabBoardArgs) (ToolReply, error) {
	ctx := c.ctx
	s := c.s
	p := c.p
	transportOnly := c.transportOnly
	var self engine.CollabWorker
	if !p.Admin && !p.Delegated {
		self = c.touch()
		if e := c.ackReceipt(self); e != nil {
			return ToolReply{}, e
		}
	}
	includeIdle := true
	if a.IncludeIdle != nil {
		includeIdle = *a.IncludeIdle
	}
	limit := a.Limit
	if limit <= 0 {
		limit = 10
	}
	board, err := s.CollabBoard(p, includeIdle, limit, self.ID)
	if err != nil {
		return ToolReply{}, err
	}
	var lines []string
	hdr := fmt.Sprintf("state=ok op=board workers=%d", len(board.Workers))
	if self.ID != "" {
		hdr += " self=" + self.ID
	}
	lines = append(lines, hdr)
	for _, w := range board.Workers {
		lines = append(lines, fmt.Sprintf("worker=%s title=%q state=%s node=%s cwd=%s queued=%d cmd=%q claims=%v",
			w.ID, w.DisplayTitle, w.State, w.Node, w.Cwd, w.QueuedCount, w.LastCommand, w.Claims))
	}
	rep := ToolReply{
		Text: strings.Join(lines, "\n"),
		Structured: map[string]any{
			"self":     self.ID,
			"workers":  board.Workers,
			"messages": board.Messages,
			"has_more": board.HasMore,
		},
	}
	if transportOnly && self.ID == "" {
		rep.Text = appendHeaderControlTail(rep.Text, localIdentityHint)
	}
	applyPiggybackReply(ctx, s, p, self, self.ID != "", false, "", &rep)
	return rep, nil

}

func runCollabReply(c *collabCall, a CollabMessageArgs) (ToolReply, error) {
	return runCollabSend(c, collabSendArgs{CollabMessageArgs: a})
}
func runCollabSend(c *collabCall, a collabSendArgs) (ToolReply, error) {
	ctx := c.ctx
	s := c.s
	p := c.p
	v := c.v
	op := c.op
	targets, err := collabExplicitTargets(v.Arguments, a.ToWorkers, op, v.ReplyTo)
	if err != nil {
		return ToolReply{}, err
	}
	var self engine.CollabWorker
	if !p.Admin && !p.Delegated {
		self = c.touch()
		if e := c.ackReceipt(self); e != nil {
			return ToolReply{}, e
		}
	}
	to := a.To
	replyTo := a.ReplyTo
	if replyTo == "" {
		replyTo = strings.TrimSpace(v.ReplyTo)
	}
	onboardHint := ""
	if !p.Admin && !p.Delegated && op == "send" && strings.TrimSpace(replyTo) == "" && strings.TrimSpace(to) != "owner" && strings.TrimSpace(to) != "主人" && strings.TrimSpace(self.Role) == "" && strings.TrimSpace(self.OwnerAlias) == "" {
		if _, mHint := s.NextOnboardingPrompt(self.ID); mHint != "" {
			onboardHint = "[magterm.control] " + mHint
		}
	}
	if op == "reply" && strings.TrimSpace(replyTo) == "" {
		return ToolReply{}, engine.WithEffect(errors.New("collab/reply 需要提供 reply_to（所回复的原消息 ID，如 cm_...）"), engine.EffectNone)
	}
	kind := a.Kind
	if op == "reply" && kind == "" {
		kind = "reply"
	}
	body := a.Body
	if body == "" {
		body = a.Message
	}
	if body == "" {
		body = v.ReplyBody
	}
	threadID := a.ThreadID
	ttlS := a.TTLS
	if targets != nil {
		res, err := s.SendCollabMessages(p, "", engine.CollabSendSpec{
			FromWorker: self.ID, RequestID: v.RequestID, ToWorkers: targets,
			Kind: kind, Body: body, ThreadID: threadID, TTLS: ttlS,
		})
		if err != nil {
			return ToolReply{}, err
		}
		rep := collabMultiReply(res)
		applyPiggybackReply(ctx, s, p, self, self.ID != "", false, onboardHint, &rep)
		return rep, nil
	}
	msg, dState, err := s.SendCollabMessage(p, "", engine.CollabSendSpec{
		FromWorker: self.ID,
		RequestID:  v.RequestID,
		To:         to,
		ReplyTo:    replyTo,
		Kind:       kind,
		Body:       body,
		ThreadID:   threadID,
		TTLS:       ttlS,
	})
	if err != nil {
		return ToolReply{}, err
	}
	note := ""
	switch dState {
	case "reused":
		note = "同一 request_id 已发送，返回原消息。"
	case "delivered_owner":
		note = "已存入主人收件箱，等待主人查看。"
	case "woke_waiter":
		note = "已通知对方等待中的调用；尚未确认收到。"
	case "inflight_opportunity":
		note = "对方有在途文本工具调用，存在捎带机会；尚未确认送达。"
	case "dormant_queued":
		note = "当前没有已知即时接收通道，消息已持久保存；必要时可调用 wake 请求激活。"
	default:
		note = "对方当前未在执行命令或挂起监听，口信已存入该会话专属信箱，将在其下次调用时送达。"
	}
	if len(msg.Body) > engine.CollabPiggybackBytes {
		note += " 正文已完整保存，回执不重复回显；双方可用 collab/inbox(message_id) 原文读取。"
	}
	resolvedTo := msg.ToWorker
	if resolvedTo == "" {
		resolvedTo = msg.ToActor
	}
	hdr := fmt.Sprintf("state=sent id=%s from=%s to=%s delivery=%s thread=%s hop=%d",
		msg.ID, firstNonEmpty(msg.FromWorker, msg.FromActor), resolvedTo, dState, msg.ThreadID, msg.Hop)
	if msg.ReplyToID != "" {
		hdr += " reply_to=" + msg.ReplyToID
	}
	rep := ToolReply{
		Text: hdr + "\n" + note,
		Structured: map[string]any{
			"message":        collabSendReceiptMessage(msg),
			"delivery_state": dState,
			"idle_hop":       msg.Hop,
		},
	}
	applyPiggybackReply(ctx, s, p, self, self.ID != "", false, onboardHint, &rep)
	return rep, nil

}

// Both the peer MCP and owner HTTP paths must respect the same emergency
// stop. Register before checking the persisted gate so a concurrent stop
// either rejects the wake or cancels its in-flight context.
func wakeCollabWithHumanGate(ctx context.Context, s *engine.Store, p engine.Principal, self, worker, message string) (engine.CollabWakeRequest, error) {
	ctx, finish := RegisterInFlightDispatch(ctx, s)
	defer finish()
	if IsHumanGateStopped(s) || ctx.Err() != nil {
		return engine.CollabWakeRequest{}, engine.WithEffect(errors.New("智能体已被主人紧急熔断停止"), engine.EffectNone)
	}
	return s.WakeCollabConversation(ctx, p, self, worker, message)
}

func runCollabWake(c *collabCall, a collabWakeArgs) (ToolReply, error) {
	ctx := c.ctx
	s := c.s
	p := c.p
	var self engine.CollabWorker
	if !p.Admin && !p.Delegated {
		self = c.touch()
		if e := c.ackReceipt(self); e != nil {
			return ToolReply{}, e
		}
	}
	target := a.Worker
	message := a.MessageID
	result, e := wakeCollabWithHumanGate(ctx, s, p, self.ID, strings.TrimSpace(target), strings.TrimSpace(message))
	if e != nil {
		return ToolReply{}, e
	}
	if result.New && result.State != "wake_dispatched" && result.State != "confirmed" {
		RecordMobileNotice(s.Dir, "collab_wake", "会话待激活", result.Worker+" 有待领取消息 "+result.MessageID, "")
	}
	rep := ToolReply{Text: fmt.Sprintf("state=%s worker=%s message_id=%s new_request=%t", result.State, result.Worker, result.MessageID, result.New), Structured: map[string]any{"wake": result}}
	if result.State == "manual_notified" {
		if result.Reason != "" {
			rep.Structured["reason"] = result.Reason
			rep.Text += "\n唤醒请求已记录到管理面板；尚未激活宿主（原因：" + result.Reason + "）。请主人打开已绑定的原会话并续接。"
		} else {
			rep.Text += "\n唤醒请求已记录到管理面板；尚未激活宿主。请主人打开已绑定的原会话并续接。"
		}
	}
	applyPiggybackReply(ctx, s, p, self, self.ID != "", false, "", &rep)
	return rep, nil

}

func runCollabAck(c *collabCall, a collabAckArgs) (ToolReply, error) {
	s := c.s
	p := c.p
	v := c.v
	callStartSeq := c.callStartSeq
	if p.Admin || p.Delegated {
		return ToolReply{}, engine.WithEffect(errors.New("ack requires recipient conversation"), engine.EffectNone)
	}
	self := c.touch()
	s.AutoAckPriorDelivered(self, callStartSeq)
	ids, err := s.AcknowledgeCollabMessages(self, append(cleanCollabStrings(a.MessageIDs), v.AckIDs...))
	if err != nil {
		return ToolReply{}, err
	}
	return ToolReply{Text: attachWorkerIdentityHeader(fmt.Sprintf("state=ok op=ack count=%d", len(ids)), self), Structured: map[string]any{"acknowledged_ids": ids, "worker": self.ID}}, nil

}

func runCollabInbox(c *collabCall, a collabInboxArgs) (ToolReply, error) {
	ctx := c.ctx
	s := c.s
	p := c.p
	v := c.v
	reqMsgID := strings.TrimSpace(a.MessageID)
	if _, present := v.Arguments["message_id"]; present && reqMsgID == "" {
		return ToolReply{}, engine.WithEffect(errors.New("message_id 必须为非空字符串"), engine.EffectNone)
	}

	if p.Admin && !p.Delegated {
		if reqMsgID != "" {
			msg, found, err := s.GetCollabMessageByIDAdmin(p, reqMsgID)
			if err != nil {
				return ToolReply{}, err
			}
			if !found {
				return ToolReply{
					Text:       fmt.Sprintf("state=not_found op=inbox message_id=%s", reqMsgID),
					Structured: map[string]any{"found": false, "message_id": reqMsgID, "messages": []engine.CollabMessage{}},
				}, nil
			}
			return ToolReply{
				Text:       fmt.Sprintf("state=ok op=inbox messages=1 message_id=%s\n%s", msg.ID, engine.FormatCollabMailBlock(msg, msg.ToWorker)),
				Structured: map[string]any{"found": true, "message_id": msg.ID, "messages": []engine.CollabMessage{msg}},
			}, nil
		}
		board, err := s.CollabBoard(p, true, 20)
		if err != nil {
			return ToolReply{}, err
		}
		return ToolReply{
			Text:       fmt.Sprintf("state=ok messages=%d", len(board.Messages)),
			Structured: map[string]any{"messages": board.Messages},
		}, nil
	}
	self := c.touch()
	if e := c.ackReceipt(self); e != nil {
		return ToolReply{}, e
	}
	if reqMsgID != "" {
		msg, found, recovered, banner, err := s.ClaimOrInspectCollabMessageByID(p, self, reqMsgID)
		if err != nil {
			return ToolReply{}, err
		}
		if !found {
			hud := s.ComputeWorkerHUD(p, self, nil, "")
			hdr := attachWorkerIdentityHeader(fmt.Sprintf("state=not_found op=inbox message_id=%s", reqMsgID), self)
			if hudStr := s.FilterWorkerHUDText(self.ID, hud); hudStr != "" {
				hdr = appendHeaderControlTail(hdr, hudStr)
			}
			st := map[string]any{"worker": self.ID, "found": false, "message_id": reqMsgID, "messages": []engine.CollabMessage{}}
			if self.IdentityKind != "native" && self.SelfHandle() != "" {
				st["handle"] = self.SelfHandle()
			}
			return ToolReply{Text: hdr, Structured: st}, nil
		}
		claimed := []engine.CollabMessage{msg}
		if !recovered {
			finalizeClaimedDelivery(ctx, s, self.ID, claimed)
		}
		hud := s.ComputeWorkerHUD(p, self, []string{msg.ID}, "")
		hdrText := fmt.Sprintf("state=ok op=inbox messages=1 message_id=%s", msg.ID)
		sent := msg.FromActor == self.Actor && msg.FromWorker == self.ID
		if recovered {
			hdrText += " recovered=true"
		}
		if sent {
			hdrText += " direction=outbox"
		}
		hdr := attachWorkerIdentityHeader(hdrText, self)
		if hudStr := s.FilterWorkerHUDText(self.ID, hud); hudStr != "" {
			hdr = appendHeaderControlTail(hdr, hudStr)
		}
		if banner != "" {
			hdr += "\n" + banner
			if !sent && (!recovered || (msg.State == "delivered" && (msg.AckRequired || msg.FromKind == "owner"))) {
				if mailCtrl := formatMailEdgeControl(claimed); mailCtrl != "" {
					hdr += "\n" + mailCtrl
				}
			}
		}
		st := map[string]any{"worker": self.ID, "found": true, "recovered": recovered, "message_id": msg.ID, "messages": claimed}
		if self.IdentityKind != "native" && self.SelfHandle() != "" {
			st["handle"] = self.SelfHandle()
		}
		return ToolReply{Text: hdr, Structured: st}, nil
	}
	claimed, banner, err := s.ClaimInboxEnvelope(p, self)
	if err != nil {
		return ToolReply{}, err
	}
	finalizeClaimedDelivery(ctx, s, self.ID, claimed)
	if claimed == nil {
		claimed = []engine.CollabMessage{}
	}
	claimedIDs := make([]string, 0, len(claimed))
	for _, m := range claimed {
		claimedIDs = append(claimedIDs, m.ID)
	}
	hud := s.ComputeWorkerHUD(p, self, claimedIDs, "")
	hdr := attachWorkerIdentityHeader(fmt.Sprintf("state=ok messages=%d", len(claimed)), self)
	if hudStr := s.FilterWorkerHUDText(self.ID, hud); hudStr != "" {
		hdr = appendHeaderControlTail(hdr, hudStr)
	}
	if banner != "" {
		hdr += "\n" + banner
		if mailCtrl := formatMailEdgeControl(claimed); mailCtrl != "" {
			hdr += "\n" + mailCtrl
		}
	}
	st := map[string]any{
		"worker":   self.ID,
		"messages": claimed,
	}
	if self.IdentityKind != "native" && self.SelfHandle() != "" {
		st["handle"] = self.SelfHandle()
	}
	return ToolReply{Text: hdr, Structured: st}, nil

}

func runCollabWait(c *collabCall, a collabWaitArgs) (ToolReply, error) {
	ctx := c.ctx
	s := c.s
	p := c.p
	v := c.v
	dispatchStart := c.dispatchStart
	if p.Admin && !p.Delegated {
		return ToolReply{}, engine.WithEffect(errors.New("管理员无需调用 collab.wait"), engine.EffectNone)
	}
	self := c.touch()
	if e := c.ackReceipt(self); e != nil {
		return ToolReply{}, e
	}
	mkWaitReply := func(stateName string, claimed []engine.CollabMessage, banner, tail string) ToolReply {
		finalizeClaimedDelivery(ctx, s, self.ID, claimed)
		if claimed == nil {
			claimed = []engine.CollabMessage{}
		}
		claimedIDs := make([]string, 0, len(claimed))
		for _, m := range claimed {
			claimedIDs = append(claimedIDs, m.ID)
		}
		hud := s.ComputeWorkerHUD(p, self, claimedIDs, "")
		hdr := attachWorkerIdentityHeader(fmt.Sprintf("state=%s count=%d", stateName, len(claimed)), self)
		if hudStr := s.FilterWorkerHUDText(self.ID, hud); hudStr != "" {
			hdr = appendHeaderControlTail(hdr, hudStr)
		}
		if banner != "" {
			hdr += "\n" + banner
			if mailCtrl := formatMailEdgeControl(claimed); mailCtrl != "" {
				hdr += "\n" + mailCtrl
			}
		} else if tail != "" {
			hdr += "\n" + tail
		}
		st := map[string]any{
			"state":    stateName,
			"worker":   self.ID,
			"messages": claimed,
		}
		if self.IdentityKind != "native" && self.SelfHandle() != "" {
			st["handle"] = self.SelfHandle()
		}
		return ToolReply{Text: hdr, Structured: st}
	}

	mailCh, unreg, stopped := s.RegisterCollabWaiter(self.Actor, self.ID, self.Cwd, true)
	defer func() { unreg() }()
	claimed, banner, err := s.ClaimWaitEnvelope(p, self)
	if err != nil {
		return ToolReply{}, err
	}
	if len(claimed) > 0 {
		return mkWaitReply("received", claimed, banner, ""), nil
	}

	defaultWait := min(12000, MaxMCPYieldMs)
	if ts := a.TimeoutS; ts > 0 {
		defaultWait = min(ts*1000, MaxMCPYieldMs)
	}
	waitMs := resolveYieldMs(v.YieldMs, v.WaitMs, defaultWait, dispatchStart)
	if waitMs <= 0 {
		unreg()
		return mkWaitReply("idle", nil, "", "暂无新口信（当前未处于挂起监听）。"), nil
	}

	timer := time.NewTimer(time.Duration(waitMs) * time.Millisecond)
	defer timer.Stop()
	for {
		select {
		case <-stopped:
			return mkWaitReply("stopped", nil, "", "监听已结束，信箱保留。"), nil
		case <-mailCh:
			select {
			case <-stopped:
				return mkWaitReply("stopped", nil, "", "监听已结束，信箱保留。"), nil
			default:
			}
			claimed, banner, err = s.ClaimWaitEnvelope(p, self)
			if err != nil {
				return ToolReply{}, err
			}
			if len(claimed) > 0 {
				return mkWaitReply("received", claimed, banner, ""), nil
			}
			select {
			case <-stopped:
				return mkWaitReply("stopped", nil, "", "监听已结束，信箱保留。"), nil
			default:
			}
			unreg()
			mailCh, unreg, stopped = s.RegisterCollabWaiter(self.Actor, self.ID, self.Cwd, true)
			claimed, banner, err = s.ClaimWaitEnvelope(p, self)
			if err != nil {
				return ToolReply{}, err
			}
			if len(claimed) > 0 {
				return mkWaitReply("received", claimed, banner, ""), nil
			}
		case <-timer.C:
			unreg()
			return mkWaitReply("timeout", nil, "", "本次监听结束；仍在工作或等待回复时，请再次调用 wait。"), nil
		case <-ctx.Done():
			return ToolReply{}, engine.WithEffect(ctx.Err(), engine.EffectNone)
		}
	}

}

func firstNonEmpty(a, b string) string {
	if strings.TrimSpace(a) != "" {
		return a
	}
	return b
}

func (s Server) registerCollabAdminRoutes(mux *http.ServeMux) {
	mux.HandleFunc("POST /api/v1/collab/conn/{action}", s.auth(func(w http.ResponseWriter, r *http.Request, p engine.Principal) {
		if p.Admin {
			fail(w, engine.ErrDenied)
			return
		}
		var req struct {
			ConnID string `json:"conn_id"`
		}
		if err := decode(w, r, &req); err != nil {
			fail(w, err)
			return
		}
		cid := strings.TrimSpace(req.ConnID)
		if cid == "" {
			cid = r.Header.Get(workerSessionHeader)
		}
		switch r.PathValue("action") {
		case "heartbeat":
			s.Store.CollabConnHeartbeat(p.Name, cid)
		case "close":
			s.Store.CollabConnDisconnect(p.Name, cid)
		default:
			fail(w, engine.ErrNotFound)
			return
		}
		write(w, 200, map[string]bool{"ok": true})
	}))

	admin := func(fn func(http.ResponseWriter, *http.Request, engine.Principal)) http.HandlerFunc {
		return s.auth(func(w http.ResponseWriter, r *http.Request, p engine.Principal) {
			if !p.Admin || p.Delegated {
				fail(w, engine.ErrDenied)
				return
			}
			fn(w, r, p)
		})
	}

	ownerInbox := admin(func(w http.ResponseWriter, r *http.Request, p engine.Principal) { ownerInboxHTTP(s.Store, w, r, p) })
	mux.HandleFunc("GET /api/v1/collab/owner-inbox", ownerInbox)
	mux.HandleFunc("POST /api/v1/collab/owner-inbox/{action}", ownerInbox)
	mux.HandleFunc("GET /api/v1/collab/messages", admin(func(w http.ResponseWriter, r *http.Request, p engine.Principal) {
		limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
		beforeTS, _ := strconv.ParseInt(r.URL.Query().Get("before_ts"), 10, 64)
		beforeID := strings.TrimSpace(r.URL.Query().Get("before_id"))
		msgs, hasMore, err := s.Store.ListCollabMessages(p, limit, beforeTS, beforeID)
		if err != nil {
			fail(w, err)
			return
		}
		respond(w, map[string]any{"messages": msgs, "has_more": hasMore}, nil)
	}))
	mux.HandleFunc("GET /api/v1/collab/board", admin(func(w http.ResponseWriter, r *http.Request, p engine.Principal) {
		includeIdle := r.URL.Query().Get("include_idle") != "0"
		limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
		if limit <= 0 {
			limit = 20
		}
		snap, err := s.Store.CollabBoard(p, includeIdle, limit)
		if err != nil {
			fail(w, err)
			return
		}
		links, err := s.Store.ListCollabContinuityLinks()
		if err != nil {
			fail(w, err)
			return
		}
		counts, err := s.Store.OwnerInboxCountsContext(r.Context(), p)
		respond(w, struct {
			engine.CollabBoardSnapshot
			ContinuityLinks  []engine.CollabContinuityLink `json:"continuity_links,omitempty"`
			OwnerInboxCounts engine.OwnerInboxCounts       `json:"owner_inbox_counts"`
		}{snap, links, counts}, err)
	}))

	mux.HandleFunc("GET /api/v1/collab/continuity", admin(func(w http.ResponseWriter, r *http.Request, p engine.Principal) {
		w.Header().Set("Cache-Control", "no-store")
		links, e := s.Store.ListCollabContinuityLinks()
		respond(w, links, e)
	}))
	mux.HandleFunc("GET /api/v1/collab/continuity/{id}", admin(func(w http.ResponseWriter, r *http.Request, p engine.Principal) {
		w.Header().Set("Cache-Control", "no-store")
		v, e := s.Store.InspectCollabContinuityContext(r.Context(), p, engine.CollabContinuityQuery{Successor: r.PathValue("id")})
		respond(w, v, e)
	}))
	mux.HandleFunc("PUT /api/v1/collab/continuity/{id}", admin(func(w http.ResponseWriter, r *http.Request, p engine.Principal) {
		var req struct {
			Predecessor string `json:"predecessor"`
			Note        string `json:"note,omitempty"`
		}
		if e := decode(w, r, &req); e != nil {
			fail(w, e)
			return
		}
		v, e := s.Store.BindCollabContinuity(p, engine.CollabContinuityBindSpec{Successor: r.PathValue("id"), Predecessor: req.Predecessor, Note: req.Note})
		respond(w, v, e)
	}))
	mux.HandleFunc("DELETE /api/v1/collab/continuity/{id}", admin(func(w http.ResponseWriter, r *http.Request, p engine.Principal) {
		ok, e := s.Store.UnbindCollabContinuity(p, r.PathValue("id"))
		respond(w, map[string]bool{"ok": ok}, e)
	}))

	mux.HandleFunc("POST /api/v1/collab/send", admin(func(w http.ResponseWriter, r *http.Request, p engine.Principal) {
		var req struct {
			To        string          `json:"to"`
			ToWorkers json.RawMessage `json:"to_workers"`
			RequestID string          `json:"request_id"`
			ReplyTo   string          `json:"reply_to"`
			Kind      string          `json:"kind"`
			Body      string          `json:"body"`
			ThreadID  string          `json:"thread_id"`
			TTLS      int             `json:"ttl_s"`
		}
		if err := decode(w, r, &req); err != nil {
			fail(w, err)
			return
		}
		if req.ToWorkers != nil {
			var targets []string
			if json.Unmarshal(req.ToWorkers, &targets) != nil || len(targets) == 0 || len(targets) > 64 {
				fail(w, engine.WithEffect(errors.New("to_workers 必须是非空具体工牌 ID 数组"), engine.EffectNone))
				return
			}
			res, err := s.Store.SendCollabMessages(p, "owner", engine.CollabSendSpec{To: req.To, ToWorkers: targets, RequestID: req.RequestID, ReplyTo: req.ReplyTo, Kind: req.Kind, Body: req.Body, ThreadID: req.ThreadID, TTLS: req.TTLS})
			if err != nil {
				fail(w, err)
				return
			}
			write(w, 200, collabMultiHTTP(res))
			return
		}
		msg, state, err := s.Store.SendCollabMessage(p, "owner", engine.CollabSendSpec{
			RequestID: req.RequestID,
			To:        req.To,
			ReplyTo:   req.ReplyTo,
			Kind:      req.Kind,
			Body:      req.Body,
			ThreadID:  req.ThreadID,
			TTLS:      req.TTLS,
		})
		if err != nil {
			fail(w, err)
			return
		}
		write(w, 200, map[string]any{
			"ok":             true,
			"message":        msg,
			"delivery_state": state,
		})
	}))

	mux.HandleFunc("PATCH /api/v1/collab/workers/{id}", admin(func(w http.ResponseWriter, r *http.Request, p engine.Principal) {
		var req struct {
			OwnerAlias string `json:"owner_alias"`
		}
		if err := decode(w, r, &req); err != nil {
			fail(w, err)
			return
		}
		worker, err := s.Store.SetWorkerOwnerAlias(r.PathValue("id"), req.OwnerAlias)
		respond(w, map[string]any{"worker": worker}, err)
	}))

	mux.HandleFunc("PUT /api/v1/collab/workers/{id}/locator", admin(func(w http.ResponseWriter, r *http.Request, p engine.Principal) {
		var req struct {
			Kind    string `json:"host_kind"`
			Locator string `json:"host_locator"`
		}
		if err := decode(w, r, &req); err != nil {
			fail(w, err)
			return
		}
		l, err := s.Store.SetCollabLocator(p, r.PathValue("id"), req.Kind, req.Locator, true)
		respond(w, map[string]any{"locator": l}, err)
	}))
	mux.HandleFunc("PUT /api/v1/collab/budget", admin(func(w http.ResponseWriter, r *http.Request, p engine.Principal) {
		var req struct {
			A      string `json:"a"`
			B      string `json:"b"`
			Rounds int    `json:"rounds"`
			TTLS   int    `json:"ttl_s"`
		}
		if e := decode(w, r, &req); e != nil {
			fail(w, e)
			return
		}
		b, e := s.Store.SetCollabBudget(p, req.A, req.B, req.Rounds, req.TTLS)
		respond(w, map[string]any{"budget": b}, e)
	}))
	mux.HandleFunc("POST /api/v1/collab/budget/renew", admin(func(w http.ResponseWriter, r *http.Request, p engine.Principal) {
		var req struct {
			A          string `json:"a"`
			B          string `json:"b"`
			Generation int64  `json:"generation"`
		}
		if e := decode(w, r, &req); e != nil {
			fail(w, e)
			return
		}
		b, e := s.Store.RenewCollabBudget(p, req.A, req.B, req.Generation)
		respond(w, map[string]any{"budget": b}, e)
	}))

	mux.HandleFunc("POST /api/v1/collab/withdraw", admin(func(w http.ResponseWriter, r *http.Request, p engine.Principal) {
		var req struct {
			MessageID string `json:"message_id"`
		}
		if err := decode(w, r, &req); err != nil {
			fail(w, err)
			return
		}
		msg, err := s.Store.WithdrawCollabMessage(p, "", req.MessageID)
		respond(w, map[string]any{"ok": err == nil, "message": msg}, err)
	}))

	mux.HandleFunc("POST /api/v1/collab/wake", admin(func(w http.ResponseWriter, r *http.Request, p engine.Principal) {
		var req struct {
			Worker  string `json:"worker"`
			Message string `json:"message_id"`
		}
		if err := decode(w, r, &req); err != nil {
			fail(w, err)
			return
		}
		result, err := wakeCollabWithHumanGate(r.Context(), s.Store, p, "", req.Worker, req.Message)
		if err == nil && result.New && result.State != "wake_dispatched" && result.State != "confirmed" {
			RecordMobileNotice(s.Store.Dir, "collab_wake", "会话待激活", result.Worker+" 有待领取消息 "+result.MessageID, "")
		}
		respond(w, map[string]any{"wake": result}, err)
	}))

	mux.HandleFunc("GET /api/v1/collab/wake-capabilities", admin(func(w http.ResponseWriter, r *http.Request, p engine.Principal) {
		breaker, err := s.Store.CollabWakeBreakerStatus(p)
		respond(w, map[string]any{
			"capabilities": s.Store.CollabHostCapabilities(),
			"breaker":      breaker,
		}, err)
	}))

	mux.HandleFunc("PUT /api/v1/collab/wake-breaker", admin(func(w http.ResponseWriter, r *http.Request, p engine.Principal) {
		var req struct {
			MaxAutoTurns int `json:"max_auto_turns"`
		}
		if err := decode(w, r, &req); err != nil {
			fail(w, err)
			return
		}
		breaker, err := s.Store.SetCollabWakeBreaker(p, req.MaxAutoTurns)
		respond(w, map[string]any{"breaker": breaker}, err)
	}))

	mux.HandleFunc("POST /api/v1/collab/wake-breaker/reset", admin(func(w http.ResponseWriter, r *http.Request, p engine.Principal) {
		breaker, err := s.Store.ResetCollabWakeBreaker(p)
		respond(w, map[string]any{"breaker": breaker}, err)
	}))

	mux.HandleFunc("DELETE /api/v1/collab/workers/{id}", admin(func(w http.ResponseWriter, r *http.Request, p engine.Principal) {
		err := s.Store.DismissWorker(r.PathValue("id"))
		respond(w, map[string]bool{"ok": err == nil}, err)
	}))

	mux.HandleFunc("POST /api/v1/collab/workers/prune", admin(func(w http.ResponseWriter, r *http.Request, p engine.Principal) {
		var req struct {
			IncludeIdle bool `json:"include_idle"`
		}
		if r.ContentLength > 0 {
			if err := decode(w, r, &req); err != nil {
				fail(w, err)
				return
			}
		}
		removed, err := s.Store.PruneCollabWorkers(req.IncludeIdle)
		respond(w, map[string]any{"ok": err == nil, "removed": removed}, err)
	}))

	mux.HandleFunc("POST /api/v1/collab/reset", admin(func(w http.ResponseWriter, r *http.Request, p engine.Principal) {
		err := s.Store.ResetCollabState()
		respond(w, map[string]bool{"ok": err == nil}, err)
	}))
}

func recordCollabExecutionProgress(s *engine.Store, p engine.Principal, w engine.CollabWorker, tool string, raw json.RawMessage, rep ToolReply) {
	if w.ID == "" || rep.IsError || (tool != "exec" && tool != "session" && tool != "io") {
		return
	}
	var a struct {
		Capability string `json:"capability"`
		Action     string `json:"action"`
		Command    string `json:"command"`
	}
	if json.Unmarshal(raw, &a) != nil || a.Capability != "" {
		return
	}
	if tool == "session" && (a.Action == "list" || a.Action == "resize" || a.Action == "close" || a.Command == "") {
		return
	}
	id := traceReplyHandle(tool, raw, rep)
	if id == "" {
		return
	}
	state, _ := traceReplyOutcome(tool, rep)
	cursor := int64(0)
	for _, f := range strings.Fields(statusHeaderLine(rep.Text)) {
		k, v, ok := strings.Cut(f, "=")
		if ok && k == "next_cursor" {
			cursor, _ = strconv.ParseInt(v, 10, 64)
		}
	}
	s.RecordCollabProgress(p, w.ID, id, cursor, state == "succeeded")
}

func appendHeaderControlTail(text, note string) string {
	if note == "" {
		return text
	}
	if text == "" {
		return note
	}
	head, rest, hasNL := strings.Cut(text, "\n")
	out := head + " " + note
	if hasNL {
		out += "\n" + rest
	}
	return out
}

func completeCollabDoneIfRequested(s *engine.Store, p engine.Principal, w *engine.CollabWorker, tool string, raw json.RawMessage, rep *ToolReply) {
	if s == nil || w == nil || w.ID == "" || rep == nil || (tool != "exec" && tool != "session") {
		return
	}
	var a struct {
		Capability string   `json:"capability"`
		Command    string   `json:"command"`
		Argv       []string `json:"argv"`
		Done       string   `json:"done"`
	}
	if json.Unmarshal(raw, &a) != nil || a.Capability != "" || strings.TrimSpace(a.Done) == "" {
		return
	}
	if tool == "exec" && strings.TrimSpace(a.Command) == "" && len(a.Argv) == 0 {
		return
	}
	if rep.IsError || len(rep.Contents) > 0 || rep.Native != nil {
		return
	}
	outcome, exitCode := traceReplyOutcome(tool, *rep)
	if outcome != "succeeded" || (exitCode != nil && *exitCode != 0) {
		reason := outcome
		if reason == "" {
			reason = "unverified_outcome"
		}
		rep.Text = appendHeaderControlTail(rep.Text, fmt.Sprintf("[magterm.control] done=deferred reason=%s action=verify_task_finished_then_call_collab_done", reason))
		return
	}
	if wDone, err := completeWorkerTask(s, p, w.ID, a.Done); err == nil {
		*w = wDone
		rep.Text = appendHeaderControlTail(rep.Text, "[magterm.lifecycle] state=done claims_released=true")
	} else {
		rep.Text = appendHeaderControlTail(rep.Text, fmt.Sprintf("[magterm.control] done=deferred reason=%q", err.Error()))
	}
}

func collabExplicitTargets(args map[string]any, ids []string, op, inlineReply string) ([]string, error) {
	_, present := args["to_workers"]
	if !present {
		return nil, nil
	}
	invalid := func(msg string) ([]string, error) { return nil, engine.WithEffect(errors.New(msg), engine.EffectNone) }
	if op != "send" || strings.TrimSpace(inlineReply) != "" {
		return invalid("to_workers 仅支持 send，不可与引用回复混用")
	}
	if _, ok := args["to"]; ok {
		return invalid("to 与 to_workers 互斥")
	}
	if _, ok := args["reply_to"]; ok {
		return invalid("reply_to 与 to_workers 互斥")
	}
	if len(ids) == 0 {
		return invalid("to_workers 必须是非空具体工牌 ID 数组")
	}
	if len(ids) > 64 {
		return invalid("to_workers 输入过多")
	}
	return ids, nil
}
func collabMultiReply(res engine.CollabSendResult) ToolReply {
	lines := []string{fmt.Sprintf("state=%s recipients=%d thread=%s", res.State, len(res.Recipients), res.ThreadID)}
	for _, v := range res.Recipients {
		lines = append(lines, fmt.Sprintf("to=%s id=%s delivery=%s", v.To, v.MessageID, v.DeliveryState))
	}
	lines = append(lines, "已保存各接收会话的独立消息；投递机会不等于已读取或完成。")
	if collabSendReceiptMessage(res.Message).BodyOmitted {
		lines = append(lines, "正文已完整保存，回执不重复回显；双方可用 collab/inbox(message_id) 原文读取。")
	}
	return ToolReply{Text: strings.Join(lines, "\n"), Structured: collabMultiHTTP(res)}
}
func collabSendReceiptMessage(msg engine.CollabMessage) engine.CollabMessage {
	if len(msg.Body) > engine.CollabPiggybackBytes {
		msg.Body = ""
		msg.BodyOmitted = true
	}
	return msg
}
func collabMultiHTTP(res engine.CollabSendResult) map[string]any {
	res.Recipients = slices.Clone(res.Recipients)
	for i := range res.Recipients {
		res.Recipients[i].Message = collabSendReceiptMessage(res.Recipients[i].Message)
	}
	return map[string]any{"ok": true, "state": res.State, "message": collabSendReceiptMessage(res.Message), "thread_id": res.ThreadID, "delivery_state": res.Delivery, "recipients": res.Recipients}
}
