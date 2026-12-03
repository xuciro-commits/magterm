package gateway

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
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

const collabSessionInstructions = `Session Identity & Multi-Agent Collaboration:
1. Own Identity Continuity: Every conversation has a unique worker badge (<client>#<n>). When a tool status line includes handle=ch_..., pass handle="ch_..." in subsequent exec/session/io calls within THIS chat conversation so your identity and mailbox stay stable across MCP reconnects; omit handle on the first call of a brand-new conversation.
2. Peer & Owner Messaging (no extra MCP tools needed):
   -Piggyback mail arrives above the status line as [magterm.mail id=cm_...]. Reply inline on your next command via reply_to="cm_...", reply_body="..." on exec/session/io, OR call exec(capability="collab", operation="reply", arguments={"reply_to":"cm_...","body":"..."}).
   -Proactive ops: exec(capability="collab", operation="board"|"checkin"|"send"|"reply"|"ack"|"inbox"|"wait"|"wake", arguments={...}). From is strictly derived by the gateway (never specify from); to accepts an exact worker ("chatgpt#1"), unambiguous client ("chatgpt"), "owner", "*", or "cwd:/path".
   -Listening Lifecycle: While working, keep one bounded collab/wait outstanding when your host supports independent parallel results. Renew on receive/timeout; on failure use normal calls as fallback. Acknowledge received message IDs with collab/ack, ack_ids on the next ordinary tool call, or reply_to. Do not start an infinite blocking loop on hosts that wait for a whole tool batch. On finishing, stop renewal and checkin(listen=false) if needed. Messages remain queued when no call is active.`

const collabGuide = `Multi-Agent Collaboration & Out-of-Band Mailbox (no extra MCP tools needed):
- Identity: Pass handle="ch_..." from your first status line to preserve your logical conversation badge across MCP restarts. From is verified by the gateway (never pass from).
- exec(capability="collab", operation="checkin", arguments={"role":"前端开发","summary":"负责扫码页","claims":["internal/gateway/web/mobile.js"]})
- exec(capability="collab", operation="board") -> inspect peer workers (<actor>#<slot>, state, role, cwd, running command, claims)
- exec(capability="collab", operation="send", arguments={"to":"chatgpt#1"|"chatgpt"|"owner"|"*","kind":"review"|"task"|"question"|"contract"|"reply"|"note","body":"..."})
- exec(capability="collab", operation="reply", arguments={"reply_to":"cm_...","body":"..."}) -> quote-reply to original sender & auto-link thread (or pass reply_to + reply_body directly on exec/session/io)
- exec(capability="collab", operation="ack", arguments={"message_ids":["cm_..."]}) -> explicitly acknowledge received IDs; reply_to also acknowledges
- exec(capability="collab", operation="inbox") -> claim pending messages explicitly
- exec(capability="collab", operation="wake", arguments={"worker":"chatgpt#1","message_id":"cm_..."}) -> request delivery of an existing pending message; owner notification if no verified host adapter is installed
- exec(capability="collab", operation="wait", yield_ms=12000) -> stand by in listening state (12s default tail window); returns state=received immediately on mail, or state=timeout (exiting listening) when window ends; messages arriving after your turn ends remain queued`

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

// statusHeaderLine skips leading [magterm.mail]...[/magterm.mail],
// [magterm.mail.more], [magterm.reply ...], and [magterm.radar] envelope lines
// so route tracing always parses the canonical gateway status line.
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

func prepareDispatchCollab(ctx context.Context, s *engine.Store, p engine.Principal, node, tool string, raw json.RawMessage) (worker engine.CollabWorker, allowPiggyback bool, includeRadar bool, replyBanner string, replyErr error) {
	if s == nil || p.Admin || p.Delegated {
		return engine.CollabWorker{}, false, false, "", nil
	}
	sessKey := engine.CollabSessionFromContext(ctx)
	callMeta := engine.CollabCallMetaFromContext(ctx)

	var meta struct {
		Handle     string         `json:"handle"`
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
	_ = json.Unmarshal(raw, &meta)

	capName := strings.TrimSpace(meta.Capability)
	opName := strings.TrimSpace(meta.Operation)
	enc := strings.ToLower(strings.TrimSpace(meta.Encoding))

	// When capability=="collab", invokeCollabCapability touches the worker itself
	// so CallSeq increments strictly once per MCP call.
	if tool == "exec" && capName == "collab" {
		return engine.CollabWorker{}, false, false, "", nil
	}

	cwd := strings.TrimSpace(meta.Cwd)
	if cwd == "" && meta.ID != "" && !engine.IsRPCTask(meta.ID) {
		if j, err := s.Job(p, meta.ID); err == nil && j.Cwd != "" {
			cwd = j.Cwd
		}
	}
	if cwd == "" && isLocalNode(node) && p.Workspace != "" {
		if w, err := s.Workspace(p, p.Workspace); err == nil && w.Root != "" {
			cwd = w.Root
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
	if convHandle == "" && meta.Arguments != nil {
		convHandle, _ = meta.Arguments["handle"].(string)
	}

	w := s.TouchWorker(p, engine.CollabTouchInput{
		SessionKey: sessKey,
		CallMeta:   callMeta,
		ConvHandle: convHandle,
		TaskID:     meta.ID,
		Node:       node,
		Cwd:        cwd,
		Tool:       toolLabel,
		Command:    cmdSummary,
	})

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
	// Skill resources are byte-exact, including legacy text fallback.
	attachIdentity := isTextEncoding && !(tool == "nodes" && strings.HasPrefix(meta.Action, "skills/"))
	if p.AllowsCollab() && (tool == "exec" || (tool == "session" && (meta.Action == "exec" || meta.Action == "open")) || tool == "io") {
		s.SetCollabListenIntent(w.ID, true)
	}
	includeRadar = isTextEncoding && (tool == "exec" || tool == "session") && capName == ""
	return w, attachIdentity, includeRadar, replyBanner, nil
}

func finalizeClaimedDelivery(ctx context.Context, s *engine.Store, workerID string, claimed []engine.CollabMessage) {
	if s == nil || len(claimed) == 0 {
		return
	}
	s.FinalizeCollabClaims(claimed, workerID, ctx != nil && ctx.Err() != nil)
}

func applyPiggybackReply(ctx context.Context, s *engine.Store, p engine.Principal, worker engine.CollabWorker, allowPiggyback, includeRadar bool, replyBanner string, rep *ToolReply) {
	if s == nil || !allowPiggyback || worker.ID == "" || rep == nil || rep.IsError {
		return
	}
	if len(rep.Contents) > 0 || rep.Native != nil {
		// No mail claims or changes to the native result's content/structured data.
		// MCP metadata provides an advisory; clients may not render it to the model.
		if s.HasPendingCollabMail(p, worker) {
			hint := "未读消息待领取；请调用 collab/inbox"
			if rep.Native != nil {
				cp := *rep.Native
				meta := mcp.Meta{}
				for k, v := range cp.Meta {
					meta[k] = v
				}
				meta["magterm/collab_unread"] = hint
				cp.Meta = meta
				rep.Native = &cp
			} else if rep.Structured != nil {
				rep.Structured["collab_unread"] = hint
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
	claimed, banner := s.ClaimPiggybackEnvelope(p, worker, includeRadar)
	finalizeClaimedDelivery(ctx, s, worker.ID, claimed)

	var prefixes []string
	if replyBanner != "" {
		if strings.HasPrefix(replyBanner, "[magterm.control]") && !strings.Contains(replyBanner, "\n") && banner == "" && rep.Text != "" {
			head, rest, hasNL := strings.Cut(rep.Text, "\n")
			rep.Text = head + " " + replyBanner
			if hasNL {
				rep.Text += "\n" + rest
			}
		} else {
			prefixes = append(prefixes, replyBanner)
		}
	}
	if banner != "" {
		prefixes = append(prefixes, banner)
	}
	if len(claimed) > 0 {
		prefixes = append(prefixes, `[magterm.control] receipt=ack_required action=collab/ack args.message_ids=received_message_ids; or ack_ids on next ordinary tool call; reply_to also confirms receipt`)
	}
	if hint := s.CollabControlHint(worker, p.AllowsCollab()); hint != "" {
		// A control-only hint belongs to the extensible status header, never in
		// front of job= / exit=, and never inside raw stdout/stderr.
		if len(prefixes) == 0 && rep.Text != "" {
			head, rest, hasNL := strings.Cut(rep.Text, "\n")
			rep.Text = head + " " + hint
			if hasNL {
				rep.Text += "\n" + rest
			}
			if rep.Structured != nil {
				rep.Structured["collab_control"] = hint
			}
			return
		}
		prefixes = append(prefixes, hint)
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

func invokeCollabCapability(ctx context.Context, s *engine.Store, p engine.Principal, node string, v ExecArgs, dispatchStart time.Time) (ToolReply, error) {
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
	args := v.Arguments
	sessKey := engine.CollabSessionFromContext(ctx)
	callMeta := engine.CollabCallMetaFromContext(ctx)
	convHandle := strings.TrimSpace(v.Handle)
	if convHandle == "" && args != nil {
		convHandle, _ = args["handle"].(string)
	}
	explicitWorker, _ := args["worker"].(string)
	argCwd := strings.TrimSpace(v.Cwd)
	if argCwd == "" {
		argCwd, _ = args["cwd"].(string)
	}
	if argCwd == "" && !p.Admin && isLocalNode(node) && p.Workspace != "" {
		if ws, err := s.Workspace(p, p.Workspace); err == nil && ws.Root != "" {
			argCwd = ws.Root
		}
	}

	switch op {
	case "checkin":
		role, _ := args["role"].(string)
		summary, _ := args["summary"].(string)
		claims := stringSliceArg(args["claims"])
		w, err := s.CheckinWorker(p, sessKey, callMeta, engine.CollabCheckinSpec{
			Worker:  explicitWorker,
			Handle:  convHandle,
			Role:    role,
			Summary: summary,
			Claims:  claims,
			Cwd:     argCwd,
			Node:    node,
		})
		if err != nil {
			return ToolReply{}, err
		}
		if kind, _ := args["host_kind"].(string); kind != "" {
			locator, _ := args["host_locator"].(string)
			l, e := s.SetCollabLocator(p, w.ID, kind, locator, false)
			if e != nil {
				return ToolReply{}, e
			}
			w.HostKind, w.HostLocator, w.LocatorVerified = l.Kind, l.Locator, l.Verified
		}
		if want, ok := args["listen"].(bool); ok {
			s.SetCollabListenIntent(w.ID, want)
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

	case "board":
		var self engine.CollabWorker
		if !p.Admin && !p.Delegated {
			self = s.TouchWorker(p, engine.CollabTouchInput{
				SessionKey:     sessKey,
				CallMeta:       callMeta,
				ConvHandle:     convHandle,
				ExplicitWorker: explicitWorker,
				Node:           node,
				Cwd:            argCwd,
				Tool:           "collab/board",
			})
		}
		includeIdle := true
		if v, ok := args["include_idle"].(bool); ok {
			includeIdle = v
		}
		limit := toInt(args["limit"])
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
			},
		}
		applyPiggybackReply(ctx, s, p, self, self.ID != "", false, "", &rep)
		return rep, nil

	case "send", "reply":
		if !p.Admin {
			if rawFrom, ok := args["from"]; ok && rawFrom != nil && strings.TrimSpace(fmt.Sprint(rawFrom)) != "" {
				return ToolReply{}, engine.WithEffect(errors.New("From 由网关根据当前会话自动识别，禁止手动指定 from"), engine.EffectNone)
			}
			if rawFW, ok := args["from_worker"]; ok && rawFW != nil && strings.TrimSpace(fmt.Sprint(rawFW)) != "" {
				return ToolReply{}, engine.WithEffect(errors.New("From 由网关根据当前会话自动识别，禁止手动指定 from_worker"), engine.EffectNone)
			}
		}
		var self engine.CollabWorker
		if !p.Admin && !p.Delegated {
			self = s.TouchWorker(p, engine.CollabTouchInput{
				SessionKey:     sessKey,
				CallMeta:       callMeta,
				ConvHandle:     convHandle,
				ExplicitWorker: explicitWorker,
				Node:           node,
				Cwd:            argCwd,
				Tool:           "collab/" + op,
			})
		}
		to, _ := args["to"].(string)
		replyTo, _ := args["reply_to"].(string)
		if replyTo == "" {
			replyTo = strings.TrimSpace(v.ReplyTo)
		}
		if op == "reply" && strings.TrimSpace(replyTo) == "" {
			return ToolReply{}, engine.WithEffect(errors.New("collab/reply 需要提供 reply_to（所回复的原消息 ID，如 cm_...）"), engine.EffectNone)
		}
		kind, _ := args["kind"].(string)
		if op == "reply" && kind == "" {
			kind = "reply"
		}
		body, _ := args["body"].(string)
		if body == "" {
			body, _ = args["message"].(string)
		}
		if body == "" {
			body = v.ReplyBody
		}
		threadID, _ := args["thread_id"].(string)
		ttlS := toInt(args["ttl_s"])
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
			note = "回复已实时呈现在主人的管理面板与随身手机端。"
		case "woke_waiter":
			note = "已实时唤醒对方等待通道，口信正在送达。"
		case "inflight_opportunity":
			note = "对方有在途文本工具调用，存在捎带机会；尚未确认送达。"
		case "dormant_queued":
			note = "当前没有已知即时接收通道，消息已持久保存；必要时可调用 wake 请求激活。"
		default:
			note = "对方当前未在执行命令或挂起监听，口信已存入该会话专属信箱，将在其下次调用时送达。"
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
				"message":        msg,
				"delivery_state": dState,
				"idle_hop":       msg.Hop,
			},
		}
		applyPiggybackReply(ctx, s, p, self, self.ID != "", false, "", &rep)
		return rep, nil

	case "wake":
		var self engine.CollabWorker
		if !p.Admin && !p.Delegated {
			self = s.TouchWorker(p, engine.CollabTouchInput{SessionKey: sessKey, CallMeta: callMeta, ConvHandle: convHandle, Node: node, Cwd: argCwd, Tool: "collab/wake"})
		}
		target, _ := args["worker"].(string)
		message, _ := args["message_id"].(string)
		result, e := s.WakeCollabConversation(ctx, p, self.ID, strings.TrimSpace(target), strings.TrimSpace(message))
		if e != nil {
			return ToolReply{}, e
		}
		if result.New && result.State != "wake_dispatched" && result.State != "confirmed" {
			RecordMobileNotice(s.Dir, "collab_wake", "会话待激活", result.Worker+" 有待领取消息 "+result.MessageID, "")
		}
		rep := ToolReply{Text: fmt.Sprintf("state=%s worker=%s message_id=%s new_request=%t", result.State, result.Worker, result.MessageID, result.New), Structured: map[string]any{"wake": result}}
		if result.State == "manual_notified" {
			rep.Text += "\n唤醒请求已记录到管理面板；尚未激活宿主。请主人打开已绑定的原会话并续接。"
		}
		applyPiggybackReply(ctx, s, p, self, self.ID != "", false, "", &rep)
		return rep, nil

	case "ack":
		if p.Admin || p.Delegated {
			return ToolReply{}, engine.WithEffect(errors.New("ack requires recipient conversation"), engine.EffectNone)
		}
		self := s.TouchWorker(p, engine.CollabTouchInput{SessionKey: sessKey, CallMeta: callMeta, ConvHandle: convHandle, Node: node, Cwd: argCwd, Tool: "collab/ack"})
		ids, err := s.AcknowledgeCollabMessages(self, stringSliceArg(args["message_ids"]))
		if err != nil {
			return ToolReply{}, err
		}
		return ToolReply{Text: attachWorkerIdentityHeader(fmt.Sprintf("state=ok op=ack count=%d", len(ids)), self), Structured: map[string]any{"acknowledged_ids": ids, "worker": self.ID}}, nil

	case "inbox":
		if p.Admin && !p.Delegated {
			board, err := s.CollabBoard(p, true, 20)
			if err != nil {
				return ToolReply{}, err
			}
			return ToolReply{
				Text:       fmt.Sprintf("state=ok messages=%d", len(board.Messages)),
				Structured: map[string]any{"messages": board.Messages},
			}, nil
		}
		self := s.TouchWorker(p, engine.CollabTouchInput{
			SessionKey:     sessKey,
			CallMeta:       callMeta,
			ConvHandle:     convHandle,
			ExplicitWorker: explicitWorker,
			Node:           node,
			Cwd:            argCwd,
			Tool:           "collab/inbox",
		})
		claimed, banner := s.ClaimInboxEnvelope(p, self)
		finalizeClaimedDelivery(ctx, s, self.ID, claimed)
		if claimed == nil {
			claimed = []engine.CollabMessage{}
		}
		hdr := attachWorkerIdentityHeader(fmt.Sprintf("state=ok messages=%d", len(claimed)), self)
		if banner != "" {
			hdr += "\n" + banner + "\n[magterm.control] receipt=ack_required action=collab/ack args.message_ids=received_message_ids"
		}
		st := map[string]any{
			"worker":   self.ID,
			"messages": claimed,
		}
		if self.IdentityKind != "native" && self.SelfHandle() != "" {
			st["handle"] = self.SelfHandle()
		}
		return ToolReply{Text: hdr, Structured: st}, nil

	case "wait":
		if p.Admin && !p.Delegated {
			return ToolReply{}, engine.WithEffect(errors.New("管理员无需调用 collab.wait"), engine.EffectNone)
		}
		self := s.TouchWorker(p, engine.CollabTouchInput{
			SessionKey:     sessKey,
			CallMeta:       callMeta,
			ConvHandle:     convHandle,
			ExplicitWorker: explicitWorker,
			Node:           node,
			Cwd:            argCwd,
			Tool:           "collab/wait",
		})
		mkWaitReply := func(stateName string, claimed []engine.CollabMessage, banner, tail string) ToolReply {
			finalizeClaimedDelivery(ctx, s, self.ID, claimed)
			if claimed == nil {
				claimed = []engine.CollabMessage{}
			}
			hdr := attachWorkerIdentityHeader(fmt.Sprintf("state=%s count=%d", stateName, len(claimed)), self)
			if banner != "" {
				hdr += "\n" + banner + "\n[magterm.control] receipt=ack_required action=collab/ack args.message_ids=received_message_ids"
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
		claimed, banner := s.ClaimWaitEnvelope(p, self)
		if len(claimed) > 0 {
			return mkWaitReply("received", claimed, banner, ""), nil
		}

		defaultWait := min(12000, MaxMCPYieldMs)
		if ts := toInt(args["timeout_s"]); ts > 0 {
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
				claimed, banner = s.ClaimWaitEnvelope(p, self)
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
				claimed, banner = s.ClaimWaitEnvelope(p, self)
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

	default:
		return ToolReply{}, engine.WithEffect(fmt.Errorf("未知 collab 操作 %q，支持 checkin、board、send、reply、ack、inbox、wait、wake", op), engine.EffectNone)
	}
}

func firstNonEmpty(a, b string) string {
	if strings.TrimSpace(a) != "" {
		return a
	}
	return b
}

func (s Server) registerCollabAdminRoutes(mux *http.ServeMux) {
	// Transport connection liveness reporting for both local stdio and tunnel bridges.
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

	mux.HandleFunc("GET /api/v1/collab/board", admin(func(w http.ResponseWriter, r *http.Request, p engine.Principal) {
		includeIdle := r.URL.Query().Get("include_idle") != "0"
		limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
		if limit <= 0 {
			limit = 20
		}
		snap, err := s.Store.CollabBoard(p, includeIdle, limit)
		respond(w, snap, err)
	}))

	mux.HandleFunc("POST /api/v1/collab/send", admin(func(w http.ResponseWriter, r *http.Request, p engine.Principal) {
		var req struct {
			To       string `json:"to"`
			ReplyTo  string `json:"reply_to"`
			Kind     string `json:"kind"`
			Body     string `json:"body"`
			ThreadID string `json:"thread_id"`
			TTLS     int    `json:"ttl_s"`
		}
		if err := decode(w, r, &req); err != nil {
			fail(w, err)
			return
		}
		msg, state, err := s.Store.SendCollabMessage(p, "owner", engine.CollabSendSpec{
			To:       req.To,
			ReplyTo:  req.ReplyTo,
			Kind:     req.Kind,
			Body:     req.Body,
			ThreadID: req.ThreadID,
			TTLS:     req.TTLS,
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

	mux.HandleFunc("POST /api/v1/collab/wake", admin(func(w http.ResponseWriter, r *http.Request, p engine.Principal) {
		var req struct {
			Worker  string `json:"worker"`
			Message string `json:"message_id"`
		}
		if err := decode(w, r, &req); err != nil {
			fail(w, err)
			return
		}
		result, err := s.Store.WakeCollabConversation(r.Context(), p, "", req.Worker, req.Message)
		if err == nil && result.New && result.State != "wake_dispatched" && result.State != "confirmed" {
			RecordMobileNotice(s.Store.Dir, "collab_wake", "会话待激活", result.Worker+" 有待领取消息 "+result.MessageID, "")
		}
		respond(w, map[string]any{"wake": result}, err)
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

// Count new execution evidence only after a successful dispatch. The engine
// verifies the actual job binding and deduplicates terminal/cursor evidence.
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
