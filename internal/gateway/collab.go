package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"magterm/internal/engine"
)

const workerSessionHeader = "X-Magterm-Worker-Session"

const collabGuide = `Multi-Agent Collaboration & Out-of-Band Mailbox (no extra MCP tools needed):
- exec(capability="collab", operation="checkin", arguments={"role":"前端开发","summary":"负责扫码页","claims":["internal/gateway/web/mobile.js"]})
- exec(capability="collab", operation="board") -> inspect active peer workers (<actor>#<slot>, role, cwd, running command, claims)
- exec(capability="collab", operation="send", arguments={"to":"chatgpt#1","kind":"review"|"task"|"question"|"contract"|"reply"|"note","body":"..."})
- exec(capability="collab", operation="inbox") -> claim pending messages explicitly
- exec(capability="collab", operation="wait", yield_ms=15000) -> stand by and wake within 100ms when owner/peer mail arrives`

// statusHeaderLine skips leading [magterm.mail]...[/magterm.mail],
// [magterm.mail.more], and [magterm.radar] envelope lines so route tracing
// always parses the canonical gateway status line (exit=... / state=... / session=...).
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
		if strings.HasPrefix(trimmed, "[magterm.mail.more]") || strings.HasPrefix(trimmed, "[magterm.radar]") {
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

func prepareDispatchCollab(ctx context.Context, s *engine.Store, p engine.Principal, node, tool string, raw json.RawMessage) (worker engine.CollabWorker, allowPiggyback bool, includeRadar bool) {
	if s == nil || p.Admin || p.Delegated {
		return engine.CollabWorker{}, false, false
	}
	sessKey := engine.CollabSessionFromContext(ctx)
	var meta struct {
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
		return engine.CollabWorker{}, false, false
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

	w := s.TouchWorker(p, engine.CollabTouchInput{
		SessionKey: sessKey,
		TaskID:     meta.ID,
		Node:       node,
		Cwd:        cwd,
		Tool:       toolLabel,
		Command:    cmdSummary,
	})

	isTextEncoding := (enc == "" || enc == "utf8") && !typedEncoding(enc)
	includeRadar = isTextEncoding && (tool == "exec" || tool == "session") && capName == ""
	return w, isTextEncoding, includeRadar
}

func applyPiggybackReply(s *engine.Store, p engine.Principal, worker engine.CollabWorker, allowPiggyback, includeRadar bool, rep *ToolReply) {
	if s == nil || !allowPiggyback || worker.ID == "" || rep == nil || rep.IsError {
		return
	}
	if len(rep.Contents) > 0 || rep.Native != nil {
		return
	}
	_, banner := s.ClaimPiggybackEnvelope(p, worker, includeRadar)
	if banner == "" {
		return
	}
	if rep.Text != "" {
		rep.Text = banner + "\n" + rep.Text
	} else {
		rep.Text = banner
	}
}

func collabWakeContext(ctx context.Context, s *engine.Store, p engine.Principal, worker engine.CollabWorker, graceIfQueued time.Duration) (context.Context, func(), *bool) {
	woke := false
	if s == nil || worker.ID == "" || p.Admin || p.Delegated {
		return ctx, func() {}, &woke
	}
	mailCh, unreg := s.RegisterCollabWaiter(worker.Actor, worker.ID, worker.Cwd, false)
	waitCtx, cancel := context.WithCancel(ctx)
	doneCh := make(chan struct{})
	alreadyQueued := s.HasPendingCollabMail(p, worker)

	go func() {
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
		w, err := s.CheckinWorker(p, sessKey, engine.CollabCheckinSpec{
			Worker:  explicitWorker,
			Role:    role,
			Summary: summary,
			Claims:  claims,
			Cwd:     argCwd,
			Node:    node,
		})
		if err != nil {
			return ToolReply{}, err
		}
		board, _ := s.CollabBoard(p, false, 0)
		var peers []engine.CollabWorker
		var lines []string
		lines = append(lines, fmt.Sprintf("state=ok op=checkin worker=%s title=%q cwd=%s peers=%d", w.ID, w.DisplayTitle, w.Cwd, max(0, len(board.Workers)-1)))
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
		applyPiggybackReply(s, p, w, true, false, &rep)
		return rep, nil

	case "board":
		var self engine.CollabWorker
		if !p.Admin && !p.Delegated {
			self = s.TouchWorker(p, engine.CollabTouchInput{
				SessionKey:     sessKey,
				ExplicitWorker: explicitWorker,
				Node:           node,
				Cwd:            argCwd,
				Tool:           "collab/board",
			})
		}
		includeIdle, _ := args["include_idle"].(bool)
		limit := toInt(args["limit"])
		if limit <= 0 {
			limit = 10
		}
		board, err := s.CollabBoard(p, includeIdle, limit)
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
		applyPiggybackReply(s, p, self, self.ID != "", false, &rep)
		return rep, nil

	case "send":
		var self engine.CollabWorker
		if !p.Admin && !p.Delegated {
			self = s.TouchWorker(p, engine.CollabTouchInput{
				SessionKey:     sessKey,
				ExplicitWorker: explicitWorker,
				Node:           node,
				Cwd:            argCwd,
				Tool:           "collab/send",
			})
		}
		to, _ := args["to"].(string)
		kind, _ := args["kind"].(string)
		body, _ := args["body"].(string)
		if body == "" {
			body, _ = args["message"].(string)
		}
		threadID, _ := args["thread_id"].(string)
		ttlS := toInt(args["ttl_s"])
		msg, dState, err := s.SendCollabMessage(p, "", engine.CollabSendSpec{
			FromWorker: self.ID,
			To:         to,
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
		case "woke_waiter":
			note = "已实时唤醒对方等待通道，口信正在送达。"
		case "queued_active":
			note = "对方近期在线活跃，口信将在其下一条工具返回首行捎带送达。"
		default:
			note = "对方当前未在执行命令或挂起监听，口信已存入信箱，将在其下次调用时送达。"
		}
		rep := ToolReply{
			Text: fmt.Sprintf("state=sent id=%s to=%s delivery=%s thread=%s hop=%d\n%s", msg.ID, to, dState, msg.ThreadID, msg.Hop, note),
			Structured: map[string]any{
				"message":        msg,
				"delivery_state": dState,
			},
		}
		applyPiggybackReply(s, p, self, self.ID != "", false, &rep)
		return rep, nil

	case "inbox":
		if p.Admin && !p.Delegated {
			board, err := s.CollabBoard(p, false, 20)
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
			ExplicitWorker: explicitWorker,
			Node:           node,
			Cwd:            argCwd,
			Tool:           "collab/inbox",
		})
		claimed, banner := s.ClaimPiggybackEnvelope(p, self, false)
		if claimed == nil {
			claimed = []engine.CollabMessage{}
		}
		txt := fmt.Sprintf("state=ok worker=%s messages=%d", self.ID, len(claimed))
		if banner != "" {
			txt += "\n" + banner
		}
		return ToolReply{
			Text: txt,
			Structured: map[string]any{
				"worker":   self.ID,
				"messages": claimed,
			},
		}, nil

	case "wait":
		if p.Admin && !p.Delegated {
			return ToolReply{}, engine.WithEffect(errors.New("管理员无需调用 collab.wait"), engine.EffectNone)
		}
		self := s.TouchWorker(p, engine.CollabTouchInput{
			SessionKey:     sessKey,
			ExplicitWorker: explicitWorker,
			Node:           node,
			Cwd:            argCwd,
			Tool:           "collab/wait",
		})
		claimed, banner := s.ClaimPiggybackEnvelope(p, self, false)
		if len(claimed) > 0 {
			return ToolReply{
				Text: fmt.Sprintf("state=received worker=%s count=%d\n%s", self.ID, len(claimed), banner),
				Structured: map[string]any{
					"state":    "received",
					"worker":   self.ID,
					"messages": claimed,
				},
			}, nil
		}

		mailCh, unreg := s.RegisterCollabWaiter(self.Actor, self.ID, self.Cwd, true)
		defer unreg()

		// Double-check right after registering waiter so no message can slip between check and subscribe.
		claimed, banner = s.ClaimPiggybackEnvelope(p, self, false)
		if len(claimed) > 0 {
			return ToolReply{
				Text: fmt.Sprintf("state=received worker=%s count=%d\n%s", self.ID, len(claimed), banner),
				Structured: map[string]any{
					"state":    "received",
					"worker":   self.ID,
					"messages": claimed,
				},
			}, nil
		}

		defaultWait := DefaultYieldMs
		if ts := toInt(args["timeout_s"]); ts > 0 {
			defaultWait = min(ts*1000, MaxMCPYieldMs)
		}
		waitMs := resolveYieldMs(v.YieldMs, v.WaitMs, defaultWait, dispatchStart)
		if waitMs <= 0 {
			return ToolReply{
				Text: fmt.Sprintf("state=listening worker=%s count=0\n暂无新口信。", self.ID),
				Structured: map[string]any{
					"state":    "listening",
					"worker":   self.ID,
					"messages": []engine.CollabMessage{},
				},
			}, nil
		}

		timer := time.NewTimer(time.Duration(waitMs) * time.Millisecond)
		defer timer.Stop()
		select {
		case <-mailCh:
			claimed, banner = s.ClaimPiggybackEnvelope(p, self, false)
			if claimed == nil {
				claimed = []engine.CollabMessage{}
			}
			txt := fmt.Sprintf("state=received worker=%s count=%d", self.ID, len(claimed))
			if banner != "" {
				txt += "\n" + banner
			}
			return ToolReply{
				Text: txt,
				Structured: map[string]any{
					"state":    "received",
					"worker":   self.ID,
					"messages": claimed,
				},
			}, nil
		case <-timer.C:
			return ToolReply{
				Text: fmt.Sprintf("state=listening worker=%s count=0\n暂无新口信；如需继续待命可再次调用 exec(capability=\"collab\", operation=\"wait\")。", self.ID),
				Structured: map[string]any{
					"state":    "listening",
					"worker":   self.ID,
					"messages": []engine.CollabMessage{},
				},
			}, nil
		case <-ctx.Done():
			return ToolReply{}, engine.WithEffect(ctx.Err(), engine.EffectNone)
		}

	default:
		return ToolReply{}, engine.WithEffect(fmt.Errorf("未知 collab 操作 %q，支持 checkin、board、send、inbox、wait", op), engine.EffectNone)
	}
}

func (s Server) registerCollabAdminRoutes(mux *http.ServeMux) {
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
		includeIdle := r.URL.Query().Get("include_idle") == "1"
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
}
