package gateway

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"magterm/internal/engine"
	"magterm/internal/mcp"
	"magterm/internal/ptycore"
)

type ToolReply struct {
	Text                string              `json:"text"`
	Effect              engine.Effect       `json:"effect,omitempty"`
	IsError             bool                `json:"is_error,omitempty"`
	ProcessExit         *int                `json:"process_exit,omitempty"` // authoritative process exit, not inferred from stdout
	Contents            []ReplyContent      `json:"contents,omitempty"`
	Structured          map[string]any      `json:"structured,omitempty"`
	SyntheticStructured bool                `json:"synthetic_structured,omitempty"` // internal receipt metadata, not a business payload
	Native              *mcp.CallToolResult `json:"native,omitempty"`
}

type Dispatch func(context.Context, string, json.RawMessage) (ToolReply, error)

type ExecArgs struct {
	Friction    string            `json:"friction,omitempty" jsonschema:"Optional one-sentence actual experience friction; omit credentials and private data"`
	AckIDs      []string          `json:"ack_ids,omitempty" jsonschema:"explicitly acknowledge received collab message IDs in this conversation"`
	Handle      string            `json:"handle,omitempty" jsonschema:"conversation handle (ch_...) echoed by prior call in this chat to preserve worker identity; omit on first call of a new conversation"`
	Task        string            `json:"task,omitempty" jsonschema:"一句话登记本会话正在干什么（首条命令顺手带上即可自动完成入职挂牌，例如 '修复登录页样式'）"`
	Done        string            `json:"done,omitempty" jsonschema:"本会话任务完工交班小结（最后一条命令顺手带上，或单独调 exec(done='...') 自动释放文件占用并标记已完工）"`
	ReplyTo     string            `json:"reply_to,omitempty" jsonschema:"optional message id (cm_...) to quote-reply inline alongside this call"`
	ReplyBody   string            `json:"reply_body,omitempty" jsonschema:"inline reply text paired with reply_to"`
	Capability  string            `json:"capability,omitempty" jsonschema:"capability ID; use catalog/search or nodes search to discover; mutually exclusive with command/argv"`
	Operation   string            `json:"operation,omitempty"`
	Arguments   map[string]any    `json:"arguments,omitempty"`
	Node        string            `json:"node,omitempty"`
	Workspace   string            `json:"workspace,omitempty"`
	RequestID   string            `json:"request_id,omitempty"`
	Command     string            `json:"command,omitempty"`
	Argv        []string          `json:"argv,omitempty"`
	Cwd         string            `json:"cwd,omitempty"`
	Env         map[string]string `json:"env,omitempty"`
	Stdin       string            `json:"stdin,omitempty"`
	StdinBase64 string            `json:"stdin_base64,omitempty"`
	KeepStdin   bool              `json:"keep_stdin,omitempty"`
	PTY         bool              `json:"pty,omitempty"`
	Background  bool              `json:"background,omitempty"`
	NoTimeout   bool              `json:"no_timeout,omitempty" jsonschema:"disable the default 600s wall-clock timeout for long-running gates"`
	TimeoutS    *int              `json:"timeout_s,omitempty"`
	YieldMs     *int              `json:"yield_ms,omitempty"`
	WaitMs      *int              `json:"wait_ms,omitempty"`
	Cols        uint16            `json:"cols,omitempty"`
	Rows        uint16            `json:"rows,omitempty"`
	Encoding    string            `json:"encoding,omitempty" jsonschema:"utf8|base64|image|audio|resource|resource_link|json"`
}

type SessionArgs struct {
	Friction  string            `json:"friction,omitempty" jsonschema:"Optional one-sentence actual experience friction; omit credentials and private data"`
	AckIDs    []string          `json:"ack_ids,omitempty" jsonschema:"explicitly acknowledge received collab message IDs in this conversation"`
	Handle    string            `json:"handle,omitempty" jsonschema:"conversation handle (ch_...) echoed by prior call in this chat"`
	Task      string            `json:"task,omitempty" jsonschema:"一句话登记本会话正在干什么（顺手完成入职挂牌）"`
	Done      string            `json:"done,omitempty" jsonschema:"任务完工交班小结（顺手标记已完工）"`
	ReplyTo   string            `json:"reply_to,omitempty" jsonschema:"optional message id (cm_...) to quote-reply inline"`
	ReplyBody string            `json:"reply_body,omitempty" jsonschema:"inline reply text paired with reply_to"`
	Node      string            `json:"node,omitempty"`
	Workspace string            `json:"workspace,omitempty"`
	RequestID string            `json:"request_id,omitempty"`
	Action    string            `json:"action,omitempty"`
	ID        string            `json:"id,omitempty"`
	Command   string            `json:"command,omitempty"`
	PTY       *bool             `json:"pty,omitempty"`
	Cwd       string            `json:"cwd,omitempty"`
	Env       map[string]string `json:"env,omitempty"`
	Cols      uint16            `json:"cols,omitempty"`
	Rows      uint16            `json:"rows,omitempty"`
	YieldMs   *int              `json:"yield_ms,omitempty"`
	WaitMs    *int              `json:"wait_ms,omitempty"`
}

type IOArgs struct {
	Friction    string   `json:"friction,omitempty" jsonschema:"Optional one-sentence actual experience friction; omit credentials and private data"`
	AckIDs      []string `json:"ack_ids,omitempty" jsonschema:"explicitly acknowledge received collab message IDs in this conversation"`
	Handle      string   `json:"handle,omitempty" jsonschema:"conversation handle (ch_...) echoed by prior call in this chat"`
	ReplyTo     string   `json:"reply_to,omitempty" jsonschema:"optional message id (cm_...) to quote-reply inline"`
	ReplyBody   string   `json:"reply_body,omitempty" jsonschema:"inline reply text paired with reply_to"`
	Node        string   `json:"node,omitempty"`
	ID          string   `json:"id"`
	Stdin       string   `json:"stdin,omitempty"`
	StdinBase64 string   `json:"stdin_base64,omitempty"`
	EOF         bool     `json:"eof,omitempty"`
	Signal      string   `json:"signal,omitempty"`
	Cursor      *int64   `json:"cursor,omitempty"`
	Stream      string   `json:"stream,omitempty"`
	Encoding    string   `json:"encoding,omitempty" jsonschema:"utf8|base64|image|audio|resource|resource_link|json"`
	YieldMs     *int     `json:"yield_ms,omitempty"`
	WaitMs      *int     `json:"wait_ms,omitempty"`
}

const (
	DefaultYieldMs = engine.DefaultYieldMs
	MaxMCPYieldMs  = engine.MaxYieldMs
)

func resolveYieldMs(yieldMs, waitMs *int, defaultMs int, startedAt time.Time) int {
	ms := defaultMs
	if yieldMs != nil {
		ms = *yieldMs
	} else if waitMs != nil {
		ms = *waitMs
	}
	if ms <= 0 {
		return 0
	}
	ms = min(ms, MaxMCPYieldMs)
	elapsed := int(time.Since(startedAt).Milliseconds())
	if elapsed >= ms {
		return 1
	}
	return ms - elapsed
}

// yieldClampedMs reports MaxMCPYieldMs when the caller explicitly requested a
// yield_ms/wait_ms exceeding the MCP safety ceiling, and 0 otherwise.
func yieldClampedMs(yieldMs, waitMs *int) int {
	req := 0
	if yieldMs != nil {
		req = *yieldMs
	} else if waitMs != nil {
		req = *waitMs
	}
	if req > MaxMCPYieldMs {
		return MaxMCPYieldMs
	}
	return 0
}

type JobsArgs struct {
	AckIDs []string `json:"ack_ids,omitempty" jsonschema:"explicitly acknowledge received collab message IDs in this conversation"`
	Handle string   `json:"handle,omitempty" jsonschema:"conversation handle from this chat"`
	Node   string   `json:"node,omitempty"`
	State  string   `json:"state,omitempty" jsonschema:"all, active, starting, running, waiting_for_human, succeeded, failed, cancelled, timed_out, lost, interrupted"`
	Limit  int      `json:"limit,omitempty"`
}

type Empty struct{}

func stripNodeField(raw json.RawMessage) (string, json.RawMessage) {
	if len(raw) == 0 {
		return "", raw
	}
	var m map[string]json.RawMessage
	if err := json.Unmarshal(raw, &m); err != nil || m == nil {
		return "", raw
	}
	rawNode, ok := m["node"]
	if !ok {
		return "", raw
	}
	var node string
	_ = json.Unmarshal(rawNode, &node)
	delete(m, "node")
	cleaned, err := json.Marshal(m)
	if err != nil {
		return node, raw
	}
	return strings.TrimSpace(node), cleaned
}

func formatElapsed(ms int64) string {
	if ms < 0 {
		ms = 0
	}
	if ms < 1000 {
		return fmt.Sprintf("%dms", ms)
	}
	if ms < 60000 {
		return fmt.Sprintf("%.2fs", float64(ms)/1000.0)
	}
	return fmt.Sprintf("%dm%.1fs", ms/60000, float64(ms%60000)/1000.0)
}

const (
	streamPreviewHead  = 16384
	streamPreviewTail  = 32768
	streamPreviewLimit = streamPreviewHead + streamPreviewTail
)

func streamRecoveryCall(j engine.Job, cursor int64) string {
	node := ""
	if !isLocalNode(j.Node) {
		node = fmt.Sprintf("node=%q,", j.Node)
	}
	call := fmt.Sprintf("io(%sid=%q,cursor=%d,encoding=\"base64\")", node, j.ID, cursor)
	// A forwarded gateway may know itself as local. The outer response header
	// supplies the caller-visible node; retain that route on recovery.
	if node == "" {
		call += " (reuse header node if present)"
	}
	return call
}

func safeUTF8Window(raw []byte, j engine.Job, cursor int64) string {
	if len(raw) == 0 {
		return ""
	}
	toText := func(b []byte) string {
		if utf8.Valid(b) {
			return string(b)
		}
		return strings.ToValidUTF8(string(b), "\ufffd")
	}
	if len(raw) <= streamPreviewLimit {
		return toText(raw)
	}
	omitted := len(raw) - streamPreviewLimit
	return fmt.Sprintf("%s\n... [omitted %d preview bytes; read retained bytes with %s] ...\n%s",
		toText(raw[:streamPreviewHead]), omitted, streamRecoveryCall(j, cursor), toText(raw[len(raw)-streamPreviewTail:]))
}

func streamPreviewOmitted(sl engine.StreamSlice, j engine.Job, encoding string) bool {
	if strings.EqualFold(encoding, "base64") || typedEncoding(encoding) {
		return false
	}
	if j.Mode == "pty" {
		return len(sl.Merged) > streamPreviewLimit
	}
	return len(sl.Stdout) > streamPreviewLimit || len(sl.Stderr) > streamPreviewLimit
}

func formatStreamBody(sl engine.StreamSlice, j engine.Job, encoding string) string {
	if strings.EqualFold(encoding, "base64") {
		var lines []string
		lines = append(lines, fmt.Sprintf("stdout_bytes=%d stderr_bytes=%d cursor=%d next_cursor=%d more=%t",
			len(sl.Stdout), len(sl.Stderr), sl.Cursor, sl.NextCursor, sl.More))
		if len(sl.Stdout) > 0 {
			lines = append(lines, "stdout_base64="+base64.StdEncoding.EncodeToString(sl.Stdout))
		}
		if len(sl.Stderr) > 0 {
			lines = append(lines, "stderr_base64="+base64.StdEncoding.EncodeToString(sl.Stderr))
		}
		return strings.Join(lines, "\n")
	}
	if j.Mode == "pty" {
		return safeUTF8Window(sl.Merged, j, sl.Cursor)
	}
	outText := safeUTF8Window(sl.Stdout, j, sl.Cursor)
	errText := safeUTF8Window(sl.Stderr, j, sl.Cursor)
	if outText != "" && errText != "" {
		sep := "\n"
		if strings.HasSuffix(outText, "\n") {
			sep = ""
		}
		return outText + sep + "[stderr]\n" + errText
	}
	if errText != "" {
		return "[stderr]\n" + errText
	}
	return outText
}

func attachNodeHeader(text, node string) string {
	if isLocalNode(node) || text == "" {
		return text
	}
	first, rest, hasNewline := strings.Cut(text, "\n")
	if !strings.Contains(first, " node=") {
		first += " node=" + node
	}
	if hasNewline {
		return first + "\n" + rest
	}
	return first
}

func Local(s *engine.Store, p engine.Principal) Dispatch {
	return LocalWithBase(s, p, "")
}

func LocalWithBase(s *engine.Store, p engine.Principal, baseURL string) Dispatch {
	return func(ctx context.Context, name string, raw json.RawMessage) (reply ToolReply, retErr error) {
		p := p
		dispatchStart := time.Now()
		traceRaw := raw
		envelope := readRouteEnvelope(raw)
		node := strings.TrimSpace(envelope.Node)
		if node == "" {
			node = "local"
		}
		var traceID uint64
		var isCatalog, catalogControl bool
		traceAuthorized := false
		callerCtxForTrace := ctx
		switch name {
		case "exec", "session", "io", "jobs", "nodes":
			traceID = s.Routes.Begin(p.Name, node, name)
		}
		if traceID != 0 {
			defer func() {
				if failure := recover(); failure != nil {
					s.Routes.Finish(traceID, engine.RouteCompletion{Failed: true, ArgumentBytes: len(traceRaw), Kind: routeKind(name, envelope), ErrClass: "internal", MeasurementIncomplete: true})
					panic(failure)
				}
				if traceAuthorized {
					identity := bindAXTrace(callerCtxForTrace, s, p, traceID, envelope)
					if isCatalog && !catalogControl {
						if retErr == nil && !reply.IsError && identity.Confirmed && s.OwnerMailboxPending(ctx, identity.Worker) {
							hint := "\n[magterm.control] owner_mail_pending=true action=exec(capability=\"collab\",operation=\"inbox\")"
							if len(reply.Text)+len(hint) <= catalogPageBudget {
								reply.Text += hint
							} else {
								if reply.Structured == nil {
									reply.Structured = map[string]any{}
								}
								reply.Structured["owner_mail_pending"] = true
							}
						}

					}
				}
				c := measureRouteCompletion(reply, retErr, len(traceRaw), isCatalog)
				c.Kind = routeKind(name, envelope)
				c.Discovery = c.Kind == "discover" || c.Kind == "inspect"
				c.ErrClass = axErrorClass(retErr, reply, name)
				if row, detail, ok := s.Routes.Detail(traceID); ok && row.Routed {
					if detail.Request == nil {
						s.Routes.Request(traceID, traceRaw)
					}
					if row.Handle == "" && retErr == nil {
						c.Handle = traceReplyHandle(name, traceRaw, reply)
					}
					response := reply.Text
					if retErr != nil {
						response = retErr.Error()
					}
					if envelope.Encoding == "base64" || typedEncoding(envelope.Encoding) || len(reply.Contents) > 0 || reply.Native != nil {
						response, _, _ = strings.Cut(response, "\n")
						response += "\n[非文本内容未记录]"
					}
					c.Response = response
					c.CaptureResponse = true
					if retErr == nil {
						c.ReturnState, c.ExitCode = traceReplyOutcome(name, reply)
					}
				}
				s.Routes.Finish(traceID, c)
			}()
		}
		traceNode := node
		setTraceNode := func(resolved string) {
			resolved = strings.TrimSpace(resolved)
			if resolved == "" {
				resolved = "local"
			}
			if traceID != 0 && traceNode != resolved {
				s.Routes.SetNode(traceID, resolved)
				traceNode = resolved
			}
		}
		if !p.Admin {
			fresh, e := s.CurrentPrincipal(p)
			if e != nil {
				return ToolReply{}, e
			}
			p = fresh
		}
		traceAuthorized = true
		if handled, rep, err := recordDispatch(ctx, s, p, name, raw); handled {
			setTraceNode("local")
			return rep, err
		}
		if handled, rep, err := axSelfDispatch(ctx, s, p, name, raw); handled {
			setTraceNode("local")
			return rep, err
		}
		if handled, rep, err := axFeedbackDispatch(ctx, s, p, name, raw); handled {
			setTraceNode("local")
			return rep, err
		}
		parsedArgs := parsePrimitiveArgsOnce(name, raw)
		statusOnly, interactionOnly := false, false
		if name == "io" {
			if parsedArgs.Err != nil {
				return ToolReply{}, engine.WithEffect(parsedArgs.Err, engine.EffectNone)
			}
			if err := validateStatusIO(parsedArgs.IO); err != nil {
				return ToolReply{}, err
			}
			statusOnly = parsedArgs.IO.Stream == "status"
			interactionOnly = parsedArgs.IO.Stream == "interaction"
			if interactionOnly && (parsedArgs.IO.Stdin != "" || parsedArgs.IO.StdinBase64 != "" || parsedArgs.IO.Signal != "" || parsedArgs.IO.EOF || parsedArgs.IO.Encoding != "") {
				return ToolReply{}, engine.WithEffect(errors.New("interaction output is read-only"), engine.EffectNone)
			}
		}
		if name == "jobs" {
			if parsedArgs.HasBody && parsedArgs.Err != nil {
				return ToolReply{}, engine.WithEffect(parsedArgs.Err, engine.EffectNone)
			}
			if _, _, err := engine.NormalizeTaskQueryState(parsedArgs.Jobs.State); err != nil {
				return ToolReply{}, err
			}
		}
		catalogReq, isCatalog, catalogControl, err := catalogCallRequest(name, raw)
		if err != nil {
			return ToolReply{}, engine.WithEffect(err, engine.EffectNone)
		}
		if isCatalog {
			setTraceNode(catalogReq.Node)
		}
		if isCatalog && !catalogControl {
			node := catalogReq.Node
			if node == "" {
				node = "local"
			}

			if err := CheckToolHumanGate(ctx, s, p, node, name, raw, dispatchStart); err != nil {
				return ToolReply{}, err
			}
			ctx, finish := RegisterInFlightDispatch(ctx, s)
			defer finish()
			if err := postRegisterGateCheck(s, p); err != nil {
				return ToolReply{}, err
			}
			return catalogDispatch(ctx, s, p, catalogReq)
		}
		defer func() {
			if retErr != nil || reply.IsError || p.Admin {
				return
			}
			kinds := map[string]bool{}
			for _, x := range reply.Contents {
				kinds[x.Type] = true
			}
			if reply.Structured != nil {
				kinds["json"] = true
			}
			if reply.Native != nil {
				for _, x := range reply.Native.Content {
					switch x.(type) {
					case *mcp.ImageContent:
						kinds["image"] = true
					case *mcp.AudioContent:
						kinds["audio"] = true
					case *mcp.EmbeddedResource:
						kinds["resource"] = true
					case *mcp.ResourceLink:
						kinds["resource_link"] = true
					}
				}
				if reply.Native.StructuredContent != nil {
					kinds["json"] = true
				}
			}
			var list []string
			for k := range kinds {
				list = append(list, k)
			}
			s.MCP.RecordPayload(p.Name, list)
		}()

		targetNode, cleanedRaw := stripNodeField(raw)
		node = targetNode
		if node == "" {
			node = "local"
		}
		if !isCatalog {
			setTraceNode(node)
		}
		friction := readAXFriction(name, raw)
		if friction.Present {
			cleanedRaw = stripAXFriction(cleanedRaw)
		}
		if friction.Present {
			frictionCtx := ctx
			defer func() {
				if retErr != nil && engine.ErrorEffect(retErr) == engine.EffectNone {
					return
				}
				receipt := recordAXFriction(frictionCtx, s, p, friction, node)
				if retErr != nil {
					retErr = fmt.Errorf("%w\n[magterm.control] %s", retErr, receipt)
					return
				}
				attachAXFrictionReceipt(&reply, receipt)
			}()
		}
		var collabWorker engine.CollabWorker
		var liveIOIdentity string
		var collabAllowPiggyback, collabIncludeRadar bool
		var collabReplyBanner string
		finishCollabInvocation := func() {}

		callerCtx := ctx
		defer func() { finishCollabInvocation() }()
		defer func() {
			if retErr != nil {
				retErr = AnnotateAXDispatchError(name, traceRaw, retErr)
				return
			}
			if reply.IsError {
				AnnotateAXToolReplyError(name, traceRaw, &reply)
				return
			}
			observeLiveAssistance(s, p, liveIOIdentity, node, name, raw, &reply)
			recordCollabExecutionProgress(s, p, collabWorker, name, raw, reply)
			completeCollabDoneIfRequested(s, p, &collabWorker, name, traceRaw, &reply)
			applyPiggybackReply(callerCtx, s, p, collabWorker, collabAllowPiggyback, collabIncludeRadar, collabReplyBanner, &reply, name == "exec" || name == "session" || name == "io")
		}()
		if err := CheckToolHumanGate(ctx, s, p, node, name, raw, dispatchStart); err != nil {
			return ToolReply{}, err
		}
		collabPlan, collabPrepErr := prepareDispatchCollabParsed(ctx, s, p, node, parsedArgs)
		if collabPrepErr != nil {
			return ToolReply{}, collabPrepErr
		}
		collabWorker = collabPlan.Worker
		liveIOIdentity = collabWorker.ID
		// Admin HTTP/CLI doesn't enter the AI worker registry. A supplied scoped
		// transport session can still receive reminders without enrolling a worker.
		if liveIOIdentity == "" && p.Admin && !p.Delegated {
			if key := engine.CollabSessionFromContext(ctx); key != "" {
				liveIOIdentity = "transport:" + engine.InvocationFingerprint(key)
			}
		}
		if name == "io" && interactionOnly {
			endRead := s.BeginLiveIO(p.Name, liveIOIdentity, node, parsedArgs.IO.ID)
			defer endRead()
		}
		collabAllowPiggyback = collabPlan.AllowPiggyback
		collabIncludeRadar = collabPlan.IncludeRadar
		collabReplyBanner = collabPlan.ReplyBanner
		if collabAllowPiggyback {
			finishCollabInvocation = s.BeginCollabInvocation(collabWorker.ID)
		}
		ctx = withRPCWorker(ctx, collabWorker)
		var finishInFlight func()
		ctx, finishInFlight = RegisterInFlightDispatch(ctx, s)
		defer finishInFlight()
		if err := postRegisterGateCheck(s, p); err != nil {
			return ToolReply{}, err
		}
		if isCatalog {
			return catalogDispatch(ctx, s, p, catalogReq)
		}

		if name == "nodes" {
			if parsedArgs.HasBody && parsedArgs.Err != nil {
				return ToolReply{}, parsedArgs.Err
			}
			v := parsedArgs.Nodes
			if v.Action != "" {
				return dispatchNodeOperation(ctx, s, p, v)
			}

			return fleetOperation.run(executionCall{ctx: ctx, s: s, p: p, baseURL: baseURL}, v)
		}

		ctx = withInteractionTransport(ctx, cleanedRaw)
		visibleAction := ""
		var visiblePolicy ptycore.InteractionPolicy
		if name == "session" && parsedArgs.Err == nil {
			act := strings.ToLower(strings.TrimSpace(parsedArgs.Session.Action))
			if act == "wait-input-v2" || act == "wait-input-v3" || act == "wait-input-v4" {
				act = "wait-input"
			}
			if act == "visible" || act == "wait-input" {
				visibleAction = act
				var args map[string]any
				if e := json.Unmarshal(cleanedRaw, &args); e != nil {
					return ToolReply{}, e
				}
				if act == "wait-input" {
					policy, e := resolveVisiblePolicy(s, parsedArgs.Session)
					if e != nil {
						return ToolReply{}, engine.WithEffect(e, engine.EffectNone)
					}
					// Nested gateways may narrow a policy, never enlarge the originating cap.
					if inbound, ok := args["interaction_policy"]; ok {
						raw, _ := json.Marshal(inbound)
						var prior ptycore.InteractionPolicy
						if json.Unmarshal(raw, &prior) == nil && prior.InitialS > 0 && prior.MaxS > 0 {
							policy, e = ptycore.ResolveInteractionPolicy(min(policy.InitialS, prior.InitialS), min(policy.MaxS, prior.MaxS), s.TerminalWaitSeconds())
							if e != nil {
								return ToolReply{}, engine.WithEffect(e, engine.EffectNone)
							}
						}
					}
					args["action"] = "wait-input-v4"
					args["interaction_policy"] = policy
					parsedArgs.Session.Action = "wait-input"
					visiblePolicy = policy
				}
				cleanedRaw, _ = json.Marshal(args)
			}
		}
		if strings.Contains(node, "/") {
			rep, err := dispatchDeviceRoute(ctx, s, p, node, name, cleanedRaw, traceID)
			if err == nil && visibleAction != "" {
				if rep.Structured != nil {
					rep.Structured["node"] = node
				}
				return verifyVisibleReceipt(rep, visibleAction)
			}
			if interactionOnly && err == nil {
				if rep.Structured != nil {
					rep.Structured["node"] = node
				}
				return verifyInteractionReceipt(rep)
			}
			if statusOnly && err == nil {
				return checkRemoteStatusReply(rep)
			}
			return rep, err
		}

		if !p.AllowsNode(targetNode) {
			return ToolReply{}, engine.WithEffect(engine.ErrDenied, engine.EffectNone)
		}
		if name == "io" && parsedArgs.Err == nil && engine.IsRPCTask(strings.TrimSpace(parsedArgs.IO.ID)) {
			ioCheck := parsedArgs.IO
			ioCheck.Node = ""
			if traceID != 0 {
				s.Routes.Route(traceID)
			}
			if ioCheck.Stream == "status" {
				return statusOperation.run(executionCall{ctx: ctx, s: s, p: p, execNode: strings.TrimSpace(targetNode), collabWorker: collabWorker, dispatchStart: dispatchStart, traceID: traceID}, ioCheck)
			}
			return ioOperation.run(executionCall{ctx: ctx, s: s, p: p, execNode: strings.TrimSpace(targetNode), dispatchStart: dispatchStart}, ioCheck)
		}
		if name == "exec" {
			if parsedArgs.Err != nil {
				return ToolReply{}, parsedArgs.Err
			}
			v := parsedArgs.Exec
			v.Node = ""
			if v.Capability != "" || v.Operation != "" || v.Arguments != nil {
				if traceID != 0 {
					s.Routes.Route(traceID)
				}
				if strings.HasPrefix(v.Capability, "mcp-") {
					return sharedMCPOperation.run(executionCall{ctx: ctx, s: s, p: p, execNode: node}, v)
				}
				return invokeCapability(ctx, s, p, node, v)
			}
		}
		execNode := "local"
		if !isLocalNode(targetNode) {
			n, err := s.Node(targetNode)
			if err != nil {
				return ToolReply{}, err
			}
			if n.IsRelay() && (name == "exec" || name == "session") {
				var v map[string]json.RawMessage
				if json.Unmarshal(cleanedRaw, &v) == nil && v != nil {
					var ws string
					_ = json.Unmarshal(v["workspace"], &ws)
					if ws == "" {
						v["workspace"] = json.RawMessage(`"remote"`)
						cleanedRaw, _ = json.Marshal(v)
					}
				}
			}
			if !n.IsNativeSSH() {
				remote, e := executionRemote(s, p, n)
				if e != nil {
					return ToolReply{}, engine.WithEffect(e, engine.EffectNone)
				}
				if visibleAction != "" && !n.IsGateway() {
					health, e := remote.Request(ctx, "GET", "/healthz", nil)
					if e != nil {
						return ToolReply{}, engine.WithEffect(e, engine.EffectNone)
					}
					var cap struct {
						Visible     bool `json:"visible_terminal_v1"`
						Interaction bool `json:"visible_interaction_v1"`
						Timing      bool `json:"visible_interaction_round_v1"`
					}
					if json.Unmarshal(health, &cap) != nil || !cap.Visible {
						return ToolReply{}, engine.WithEffect(errors.New("远端未声明现场可见终端能力"), engine.EffectNone)
					}
					if visibleAction == "wait-input" && (!cap.Interaction || !cap.Timing) {
						return ToolReply{}, engine.WithEffect(errors.New("远端尚不支持新版持续交互计时；请升级受控端"), engine.EffectNone)
					}
				}
				ctx = traceRemoteRoute(ctx, s, traceID, "")

				rep, dErr := remote.Dispatch(ctx, name, cleanedRaw)
				if dErr != nil {
					return ToolReply{}, dErr
				}
				s.NoteRemoteNodeResponse(targetNode)
				if name == "jobs" && !rep.IsError {
					var jv JobsArgs
					_ = json.Unmarshal(cleanedRaw, &jv)
					lim := jv.Limit
					if lim <= 0 || lim > 100 {
						lim = 30
					}
					localRPC, lErr := s.Tasks(p, engine.TaskQuery{Node: targetNode, State: jv.State, Limit: lim, RPCOnly: true})
					if lErr != nil {
						return ToolReply{}, lErr
					}
					rep.Text = formatRemoteJobs(rep.Text, formatTaskLines(localRPC, time.Now().UnixMilli()), jv, targetNode)
					return rep, nil
				}
				rep.Text = attachNodeHeader(rep.Text, targetNode)
				if visibleAction != "" {
					if rep.Structured != nil {
						rep.Structured["node"] = targetNode
					}
					return verifyVisibleReceipt(rep, visibleAction)
				}
				if interactionOnly {
					if rep.Structured != nil {
						rep.Structured["node"] = targetNode
					}
					return verifyInteractionReceipt(rep)
				}
				if statusOnly {
					return checkRemoteStatusReply(rep)
				}
				return rep, nil
			}
			if interactionOnly {
				return ToolReply{}, engine.WithEffect(errors.New("现场交互输出需要已登录桌面的原生受控端"), engine.EffectNone)
			}
			if visibleAction != "" {
				return ToolReply{}, engine.WithEffect(errors.New("SSH 节点无法打开现场窗口；需要已登录桌面的原生受控端"), engine.EffectNone)
			}
			execNode = targetNode
		}
		if traceID != 0 {
			s.Routes.Route(traceID)
		}
		if traceID != 0 {
			s.Routes.Request(traceID, traceRaw)
		}
		raw = cleanedRaw
		effect := engine.EffectNone
		defer func() { retErr = engine.WithEffect(retErr, effect) }()

		switch name {
		case "exec":
			if parsedArgs.Err != nil {
				return ToolReply{}, parsedArgs.Err
			}
			v := parsedArgs.Exec
			v.Node = ""
			v.Friction = ""
			if strings.TrimSpace(v.Done) != "" && strings.TrimSpace(v.Command) == "" && len(v.Argv) == 0 {
				wDone, dErr := completeWorkerTask(s, p, collabWorker.ID, v.Done)
				if dErr != nil {
					return ToolReply{}, dErr
				}
				collabWorker = wDone

				return ToolReply{
					Text:       fmt.Sprintf("state=ok lifecycle=done summary=%q", wDone.DoneSummary),
					Structured: map[string]any{"worker": wDone},
				}, nil
			}
			return processOperation.run(executionCall{ctx: ctx, s: s, p: p, execNode: execNode, traceID: traceID, collabWorker: collabWorker, dispatchStart: dispatchStart, effect: &effect}, v)

		case "session":
			if parsedArgs.HasBody && parsedArgs.Err != nil {
				return ToolReply{}, parsedArgs.Err
			}
			v := parsedArgs.Session
			v.Node = ""
			v.Friction = ""
			act := strings.ToLower(strings.TrimSpace(v.Action))
			if act == "" {
				if v.ID != "" && v.Command != "" {
					act = "exec"
				} else if v.ID == "" {
					act = "open"
				} else {
					act = "list"
				}
			}
			op, ok := sessionOperationByAction(act)
			if !ok {
				return ToolReply{}, errors.New("未知 session 操作，支持 " + sessionActionNames())
			}
			c := executionCall{ctx: ctx, s: s, p: p, execNode: execNode, traceID: traceID, collabWorker: collabWorker, dispatchStart: dispatchStart, effect: &effect}
			if act == "wait-input" && visiblePolicy.MaxS > 0 {
				rep, e := runVisibleWaitLocalPolicy(c, v, visiblePolicy)
				if e != nil {
					return rep, e
				}
				return verifyVisibleReceipt(rep, "wait-input")
			}
			return op.run(c, v)

		case "io":
			if parsedArgs.Err != nil {
				return ToolReply{}, parsedArgs.Err
			}
			v := parsedArgs.IO
			v.Node = ""
			v.Friction = ""
			c := executionCall{ctx: ctx, s: s, p: p, execNode: execNode, traceID: traceID, collabWorker: collabWorker, dispatchStart: dispatchStart, effect: &effect}
			if interactionOnly {
				rep, e := runVisibleReadLocal(c, v)
				if e != nil {
					return rep, e
				}
				return verifyInteractionReceipt(rep)
			}
			if v.Stream == "status" {
				return statusOperation.run(c, v)
			}
			return ioOperation.run(c, v)

		case "jobs":
			v := parsedArgs.Jobs
			v.Node = ""
			return jobsOperation.run(executionCall{ctx: ctx, s: s, p: p, execNode: execNode, targetNode: targetNode}, v)

		default:
			return ToolReply{}, errors.New("未知传输原语：" + name)
		}
	}
}

func strconvQuote(s string) string {
	b, _ := json.Marshal(s)
	return string(b)
}

func buildSessionExecReply(j engine.Job, sl engine.StreamSlice, elapsedMs int64) ToolReply {
	var hdr string
	isErr := false
	if j.Active() && j.LastExit != nil {
		hdr = fmt.Sprintf("exit=%d elapsed=%s cwd=%s session=%s", *j.LastExit, formatElapsed(elapsedMs), j.Cwd, j.ID)
		isErr = *j.LastExit != 0
	} else if j.Active() {
		hdr = fmt.Sprintf("state=running mode=%s pid=%d elapsed=%s next_cursor=%d cwd=%s session=%s",
			j.Mode, j.PID, formatElapsed(elapsedMs), sl.NextCursor, j.Cwd, j.ID)
	} else {
		code := -1
		if j.ExitCode != nil {
			code = *j.ExitCode
		}
		hdr = fmt.Sprintf("state=%s exit=%d elapsed=%s cwd=%s session=%s", j.State, code, formatElapsed(elapsedMs), j.Cwd, j.ID)
		isErr = code != 0
	}
	body := formatStreamBody(sl, j, "utf8")
	if body != "" {
		hdr += "\n" + body
	}
	ef := j.Effect
	if isErr && ef == "" {
		ef = engine.EffectUnknown
	}
	processExit := j.ExitCode
	if j.Active() {
		processExit = j.LastExit
	}
	return ToolReply{Text: hdr, IsError: isErr, Effect: ef, ProcessExit: processExit}
}

func addPrimitive[In any](server *mcp.Server, d Dispatch, name, desc string, readOnly bool, confirmBeforeExec bool) {
	destructive := !readOnly && confirmBeforeExec
	openWorld := false
	mcp.AddTool(server, &mcp.Tool{
		Name:        name,
		Description: desc,
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: readOnly, DestructiveHint: &destructive, OpenWorldHint: &openWorld},
	}, func(ctx context.Context, req *mcp.CallToolRequest, in In) (*mcp.CallToolResult, any, error) {
		if callMeta := extractRequestCallMeta(req); len(callMeta) > 0 {
			if existing := engine.CollabCallMetaFromContext(ctx); len(existing) > 0 {
				merged := make(map[string]any, len(existing)+len(callMeta))
				for k, v := range existing {
					merged[k] = v
				}
				for k, v := range callMeta {
					merged[k] = v
				}
				callMeta = merged
			}
			ctx = engine.WithCollabCallMeta(ctx, callMeta)
		}
		raw, err := json.Marshal(in)
		if err != nil {
			return nil, nil, err
		}
		rep, err := d(ctx, name, raw)
		if err != nil {
			if ef := engine.ErrorEffect(err); ef != "" {
				return (ToolReply{Text: err.Error(), IsError: true, Effect: ef}).MCPResult(), nil, nil
			}
			return nil, nil, err
		}
		return rep.MCPResult(), nil, nil
	})
}

func NewMCP(d Dispatch) *mcp.Server { return NewMCPWithOptions(d, nil) }

func NewMCPWithOptions(d Dispatch, opts *mcp.ServerOptions) *mcp.Server {
	return NewMCPWithWall(d, opts, "")
}

func NewMCPWithWall(d Dispatch, opts *mcp.ServerOptions, wallSignboard string) *mcp.Server {
	if opts == nil {
		opts = &mcp.ServerOptions{}
	}
	copyOpts := *opts
	copyOpts.Instructions = strings.TrimSpace(copyOpts.Instructions + "\n" + catalogInstructions)
	if copyOpts.Capabilities == nil {
		copyOpts.Capabilities = &mcp.ServerCapabilities{}
	} else {
		c := *copyOpts.Capabilities
		copyOpts.Capabilities = &c
		ext := map[string]any{}
		for k, v := range c.Extensions {
			ext[k] = v
		}
		copyOpts.Capabilities.Extensions = ext
	}
	copyOpts.Capabilities.Resources = &mcp.ResourceCapabilities{}
	copyOpts.Capabilities.Tools = &mcp.ToolCapabilities{ListChanged: true}
	copyOpts.Capabilities.AddExtension(SkillsExtensionID, map[string]any{})
	s := mcp.NewServer(&mcp.Implementation{Name: "magterm", Version: engine.Version}, &copyOpts)
	addPrimitive[ExecArgs](s, d, "exec", "Execute a shell command, program, or capability on a node. After 15s use io to resume a running job. Optional task/done describe work.", false, false)
	addPrimitive[SessionArgs](s, d, "session", "Manage persistent PTY sessions (open/exec/resize/list/close).", false, false)
	addPrimitive[IOArgs](s, d, "io", "Read job/session output at cursor, write stdin/EOF, or signal.", false, false)
	addPrimitive[JobsArgs](s, d, "jobs", "List active or recent jobs and sessions.", true, false)
	addPrimitive[NodesArgs](s, d, "nodes", "List nodes; search or inspect available tools, skills and help. "+catalogEntryHint, true, false)
	addSkillsExtension(s, d)
	return s
}

func ErrorText(err error) string { return fmt.Sprint(err) }

func traceReplyHandle(tool string, raw json.RawMessage, rep ToolReply) string {
	var a struct {
		ID      string `json:"id"`
		Action  string `json:"action"`
		Command string `json:"command"`
	}
	_ = json.Unmarshal(raw, &a)
	if tool == "session" && (a.Action == "list" || a.Action == "" && a.ID != "" && a.Command == "") {
		return ""
	}
	valid := func(v string) bool {
		v = strings.TrimPrefix(v, "mcpjob-")
		if len(v) != 32 {
			return false
		}
		for _, c := range v {
			if !strings.ContainsRune("0123456789abcdef", c) {
				return false
			}
		}
		return true
	}
	if (tool == "io" || tool == "session" && a.Action != "list") && valid(a.ID) {
		return a.ID
	}
	for _, k := range []string{"job", "session", "id"} {
		if v, ok := rep.Structured[k].(string); ok && valid(v) {
			return v
		}
	}
	first := statusHeaderLine(rep.Text)
	fields := strings.Fields(first)
	for i := len(fields) - 1; i >= 0; i-- {
		k, v, ok := strings.Cut(fields[i], "=")
		if ok && (k == "job" || k == "session" || k == "id") && valid(v) {
			return v
		}
	}
	return ""
}

func traceReplyOutcome(tool string, rep ToolReply) (string, *int) {
	var state string
	if v, ok := rep.Structured["state"].(string); ok {
		state = v
	}
	first := statusHeaderLine(rep.Text)
	var exit *int
	for _, f := range strings.Fields(first) {
		k, v, ok := strings.Cut(f, "=")
		if !ok {
			continue
		}
		if k == "state" && state == "" {
			switch v {
			case "starting", "running", "waiting_for_human", "succeeded", "failed", "cancelled", "lost", "timed_out", "interrupted":
				state = v
			}
		}
		if k == "exit" && exit == nil {
			if n, e := strconv.Atoi(v); e == nil {
				exit = &n
			}
		}
	}
	if state == "" && exit != nil {
		if *exit == 0 {
			state = "succeeded"
		} else {
			state = "failed"
		}
	}
	return state, exit
}

func sampleActiveChildComm(parentPID int) string {
	if parentPID <= 0 || runtime.GOOS == "windows" {
		return ""
	}
	pctx, cancel := context.WithTimeout(context.Background(), 120*time.Millisecond)
	defer cancel()
	out, err := exec.CommandContext(pctx, "pgrep", "-P", strconv.Itoa(parentPID)).Output()
	if err != nil {
		return ""
	}
	fields := strings.Fields(string(out))
	if len(fields) == 0 {
		return ""
	}
	lastPID := fields[len(fields)-1]
	commOut, err := exec.CommandContext(pctx, "ps", "-o", "comm=", "-p", lastPID).Output()
	if err != nil {
		return ""
	}
	name := filepath.Base(strings.TrimSpace(string(commOut)))
	if name == "" || strings.ContainsAny(name, " \t\r\n") {
		return ""
	}
	return name
}
