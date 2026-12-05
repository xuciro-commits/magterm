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
	Text        string              `json:"text"`
	Effect      engine.Effect       `json:"effect,omitempty"`
	IsError     bool                `json:"is_error,omitempty"`
	ProcessExit *int                `json:"process_exit,omitempty"` // authoritative process exit, not inferred from stdout
	Contents    []ReplyContent      `json:"contents,omitempty"`
	Structured  map[string]any      `json:"structured,omitempty"`
	Native      *mcp.CallToolResult `json:"native,omitempty"`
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
		if handled, rep, err := memoDispatch(ctx, s, p, name, raw); handled {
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
		statusOnly := false
		if name == "io" {
			var v IOArgs
			if err := json.Unmarshal(raw, &v); err != nil {
				return ToolReply{}, engine.WithEffect(err, engine.EffectNone)
			}
			if err := validateStatusIO(v); err != nil {
				return ToolReply{}, err
			}
			statusOnly = v.Stream == "status"
		}
		if name == "jobs" {
			var v JobsArgs
			if len(raw) > 0 {
				if err := json.Unmarshal(raw, &v); err != nil {
					return ToolReply{}, engine.WithEffect(err, engine.EffectNone)
				}
			}
			if _, _, err := engine.NormalizeTaskQueryState(v.State); err != nil {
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
			recordCollabExecutionProgress(s, p, collabWorker, name, raw, reply)
			completeCollabDoneIfRequested(s, p, &collabWorker, name, traceRaw, &reply)
			applyPiggybackReply(callerCtx, s, p, collabWorker, collabAllowPiggyback, collabIncludeRadar, collabReplyBanner, &reply, name == "exec" || name == "session" || name == "io")
		}()
		if err := CheckToolHumanGate(ctx, s, p, node, name, raw, dispatchStart); err != nil {
			return ToolReply{}, err
		}
		var collabPrepErr error
		collabWorker, collabAllowPiggyback, collabIncludeRadar, collabReplyBanner, collabPrepErr = prepareDispatchCollab(ctx, s, p, node, name, raw)
		if collabPrepErr != nil {
			return ToolReply{}, collabPrepErr
		}
		if collabAllowPiggyback {
			finishCollabInvocation = s.BeginCollabInvocation(collabWorker.ID)
		}
		var finishInFlight func()
		ctx, finishInFlight = RegisterInFlightDispatch(ctx, s)
		defer finishInFlight()
		if isCatalog {
			return catalogDispatch(ctx, s, p, catalogReq)
		}

		if name == "nodes" {
			var v NodesArgs
			if len(raw) > 0 {
				if err := json.Unmarshal(raw, &v); err != nil {
					return ToolReply{}, err
				}
			}
			if v.Action == "protocol" {
				return protocolReply(s, p), nil
			}
			if strings.HasPrefix(v.Action, "mcp/") {
				return mcpLibraryDispatch(ctx, s, p, v)
			}
			if strings.HasPrefix(v.Action, "skills/") {
				return skillDispatch(ctx, s, p, v)
			}
			if v.Action != "" {
				return discoverCapabilities(ctx, s, p, v)
			}

			views, err := s.FleetViews(ctx, p, baseURL)
			if err != nil {
				return ToolReply{}, err
			}
			routed, _ := (Server{Store: s}).routedGatewayViews(ctx, p, views)
			views = append(views, routed...)
			var lines []string
			for _, v := range views {
				st := "offline"
				if v.Online {
					st = "online"
				} else if v.Stale {
					st = "unknown"
				}
				conn := v.ConnState
				if conn == "" {
					conn = st
				}
				rtInfo := "-"
				if v.Runtime != nil {
					rtInfo = fmt.Sprintf("%s/%s cpus=%d shell=%s", v.Runtime.OS, v.Runtime.Arch, v.Runtime.CPUs, v.Runtime.Shell)
				}
				var wsNames []string
				for _, w := range v.Workspaces {
					wsNames = append(wsNames, w.Name)
				}
				lbl := ""
				if strings.TrimSpace(v.Label) != "" && v.Label != v.Name {
					lbl = fmt.Sprintf(" label=%q", v.Label)
				}
				lines = append(lines, fmt.Sprintf("node=%s%s state=%s conn=%s latency=%dms mode=%s %s workspaces=[%s]",
					v.Name, lbl, st, conn, v.LatencyMs, v.Mode, rtInfo, strings.Join(wsNames, ",")))
				if v.ObservedAt > 0 {
					lines[len(lines)-1] += fmt.Sprintf(" observed_age_ms=%d", max(int64(0), time.Now().UnixMilli()-v.ObservedAt))
				}
				if v.Stale {
					lines[len(lines)-1] += " stale=true"
				}
				if v.Path.Transport != "" {
					lines[len(lines)-1] += fmt.Sprintf(" transport=%s connect_ms=%d fallback=%q", v.Path.Transport, v.Path.ConnectMs, v.Path.Fallback)
				}
			}
			if len(lines) == 0 {
				return ToolReply{Text: "no authorized nodes"}, nil
			}
			lines = append(lines, catalogSummary(s, p))
			return ToolReply{Text: strings.Join(lines, "\n") + "\n" + protocolReply(s, p).Text}, nil
		}

		if strings.Contains(node, "/") {
			rep, err := dispatchDeviceRoute(ctx, s, p, node, name, cleanedRaw, traceID)
			if statusOnly && err == nil {
				return checkRemoteStatusReply(rep)
			}
			return rep, err
		}

		if !p.AllowsNode(targetNode) {
			return ToolReply{}, engine.WithEffect(engine.ErrDenied, engine.EffectNone)
		}
		if name == "io" {
			var ioCheck IOArgs
			if json.Unmarshal(raw, &ioCheck) == nil && engine.IsRPCTask(strings.TrimSpace(ioCheck.ID)) {
				if traceID != 0 {
					s.Routes.Route(traceID)
				}
				if ioCheck.Stream == "status" {
					return jobStatus(ctx, s, p, strings.TrimSpace(targetNode), ioCheck, collabWorker, dispatchStart, traceID)
				}
				return mcpJobIO(ctx, s, p, strings.TrimSpace(targetNode), ioCheck, dispatchStart)
			}
		}
		if name == "exec" {
			var v ExecArgs
			if e := json.Unmarshal(raw, &v); e != nil {
				return ToolReply{}, e
			}
			if v.Capability != "" || v.Operation != "" || v.Arguments != nil {
				if traceID != 0 {
					s.Routes.Route(traceID)
				}
				if strings.HasPrefix(v.Capability, "mcp-") {
					return invokeLibraryMCP(ctx, s, p, node, v)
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
				if statusOnly {
					return checkRemoteStatusReply(rep)
				}
				return rep, nil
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
			var v ExecArgs
			if err := json.Unmarshal(raw, &v); err != nil {
				return ToolReply{}, err
			}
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
			if typedEncoding(v.Encoding) && (v.PTY || v.KeepStdin) {
				return ToolReply{}, errors.New("typed output requires non-PTY exec")
			}
			mode := "exec"
			if v.PTY {
				mode = "pty"
			} else if v.KeepStdin {
				mode = "stream"
			}
			spec := engine.Spec{
				Node:        execNode,
				Workspace:   v.Workspace,
				RequestID:   v.RequestID,
				Mode:        mode,
				Cwd:         v.Cwd,
				Command:     v.Command,
				Argv:        v.Argv,
				Env:         v.Env,
				Stdin:       v.Stdin,
				StdinBase64: v.StdinBase64,
				StdinEOF:    !v.KeepStdin && !v.PTY && (v.Stdin != "" || v.StdinBase64 != ""),
				Cols:        v.Cols,
				Rows:        v.Rows,
			}
			timeoutS, err := ptycore.ResolveExecTimeout(v.TimeoutS, v.NoTimeout, v.Background, v.KeepStdin)
			if err != nil {
				return ToolReply{}, err
			}
			spec.TimeoutS = timeoutS
			spec.NoTimeout = timeoutS == 0

			t0 := time.Now()
			j, reused, err := s.StartWithIdempotency(p, spec)
			if err != nil {
				return ToolReply{}, err
			}
			s.Routes.Bind(traceID, j.ID)
			s.BindTaskWorker(j.ID, collabWorker.ID, j.Active(), j.Cwd)
			effect = engine.EffectUnknown
			waitMs := 0
			if !v.Background {
				waitMs = resolveYieldMs(v.YieldMs, v.WaitMs, DefaultYieldMs, dispatchStart)
			}
			if waitMs > 0 && j.Active() {
				waitStarted := time.Now()
				waitCtx, stopWake, wokeByMail := collabWakeContext(ctx, s, p, collabWorker, 120*time.Millisecond)
				waited, e := s.WaitTask(waitCtx, p, j.ID, j.Node, waitMs)
				stopWake()
				s.Routes.Waited(traceID, time.Since(waitStarted).Milliseconds())
				if e == nil {
					j = *waited.Process
				} else if ctx.Err() == nil && *wokeByMail {
					if cur, jErr := s.Job(p, j.ID); jErr == nil {
						j = cur
					}
				} else {
					return ToolReply{Text: fmt.Sprintf("state=%s job=%s wait interrupted: %v", j.State, j.ID, e), Structured: map[string]any{"job": j.ID, "state": j.State}, IsError: true, Effect: engine.EffectUnknown}, nil
				}
			}
			jobID := j.ID
			j, sl, err := s.ReadJobStream(p, jobID, 0, 256<<10, "all")
			if err != nil {
				return ToolReply{Text: fmt.Sprintf("job=%s output unavailable: %v", jobID, err), Structured: map[string]any{"job": jobID}, IsError: true, Effect: engine.EffectUnknown}, nil
			}
			s.BindTaskWorker(j.ID, collabWorker.ID, j.Active(), j.Cwd)
			elapsed := time.Since(t0).Milliseconds()
			if !j.Active() && j.Updated >= j.Created {
				elapsed = j.Updated - j.Created
			}
			reusedPart := ""
			if reused {
				reusedPart = " reused=true"
			}
			var hdr string
			if j.Active() {
				hdr = fmt.Sprintf("state=%s mode=%s pid=%d elapsed=%s cursor=%d next_cursor=%d cwd=%s job=%s%s",
					j.State, j.Mode, j.PID, formatElapsed(elapsed), sl.Cursor, sl.NextCursor, j.Cwd, j.ID, reusedPart)
			} else {
				exitVal := -1
				if j.ExitCode != nil {
					exitVal = *j.ExitCode
				}
				sigPart := ""
				if j.Signal != "" {
					sigPart = " signal=" + j.Signal
				}
				statePart := ""
				if j.State != "succeeded" && j.State != "failed" {
					statePart = " state=" + j.State
				}
				hdr = fmt.Sprintf("exit=%d%s%s elapsed=%s cwd=%s job=%s%s",
					exitVal, sigPart, statePart, formatElapsed(elapsed), j.Cwd, j.ID, reusedPart)
				if j.Error != "" && exitVal == -1 {
					hdr += " error=" + strconvQuote(j.Error)
				}
			}
			// A completed process may still have unread output. Preserve the raw
			// stream cursor independently of the short text preview.
			previewOmitted := streamPreviewOmitted(sl, j, v.Encoding)
			if j.Active() {
				hdr += fmt.Sprintf(" more=%t", sl.More)
			} else if sl.More || previewOmitted {
				hdr += fmt.Sprintf(" cursor=%d next_cursor=%d more=%t", sl.Cursor, sl.NextCursor, sl.More)
			}
			if previewOmitted {
				hdr += " preview=truncated"
			}
			if j.Truncated {
				hdr += " log_truncated=true"
			}
			if typedEncoding(v.Encoding) {
				return typedReply(s, p, j, attachNodeHeader(hdr, j.Node), v.Encoding)
			}
			body := formatStreamBody(sl, j, v.Encoding)
			txt := hdr
			if body != "" {
				txt += "\n" + body
			}
			txt = attachNodeHeader(txt, j.Node)
			failed := !j.Active() && j.State != "succeeded"
			return ToolReply{Text: txt, IsError: failed, Effect: j.Effect, ProcessExit: j.ExitCode}, nil

		case "session":
			var v SessionArgs
			if len(raw) > 0 {
				if err := json.Unmarshal(raw, &v); err != nil {
					return ToolReply{}, err
				}
			}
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
			switch act {
			case "open":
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
				s.BindTaskWorker(j.ID, collabWorker.ID, false, j.Cwd)
				effect = engine.EffectUnknown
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

			case "exec":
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

			case "resize":
				if v.ID == "" || v.Cols == 0 || v.Rows == 0 {
					return ToolReply{}, errors.New("session resize 需要提供 id、cols 与 rows")
				}
				j, err := s.ResizeSession(ctx, p, v.ID, v.Cols, v.Rows)
				if err != nil {
					return ToolReply{}, err
				}
				txt := fmt.Sprintf("session=%s state=%s cols=%d rows=%d cwd=%s", j.ID, j.State, j.Cols, j.Rows, j.Cwd)
				return ToolReply{Text: attachNodeHeader(txt, j.Node)}, nil

			case "close":
				if v.ID == "" {
					return ToolReply{}, errors.New("session close 需要提供 id")
				}
				j, err := s.Cancel(p, v.ID)
				if err != nil {
					return ToolReply{}, err
				}
				txt := fmt.Sprintf("session=%s state=%s", j.ID, j.State)
				return ToolReply{Text: attachNodeHeader(txt, j.Node)}, nil

			case "list":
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

			default:
				return ToolReply{}, errors.New("未知 session 操作，支持 open、exec、resize、list、close")
			}

		case "io":
			var v IOArgs
			if err := json.Unmarshal(raw, &v); err != nil {
				return ToolReply{}, err
			}
			if v.ID == "" {
				return ToolReply{}, errors.New("请提供目标任务或会话 id")
			}
			if j, e := s.Job(p, v.ID); e == nil && j.Node == execNode {
				s.Routes.Bind(traceID, v.ID)
			}
			if v.Stream == "status" {
				return jobStatus(ctx, s, p, execNode, v, collabWorker, dispatchStart, traceID)
			}
			if typedEncoding(v.Encoding) && (v.Stdin != "" || v.StdinBase64 != "" || v.Signal != "" || v.EOF) {
				return ToolReply{}, errors.New("typed io is read-only")
			}
			var preCursor *int64
			wroteOrSignaled := false
			if v.Stdin != "" || v.StdinBase64 != "" || v.EOF {
				if v.Cursor == nil {
					_, curSl, _ := s.ReadJobStream(p, v.ID, 0, 1, "all")
					c := curSl.TotalSize
					preCursor = &c
				}
				var data []byte
				if v.StdinBase64 != "" {
					var dErr error
					data, dErr = base64.StdEncoding.DecodeString(v.StdinBase64)
					if dErr != nil {
						return ToolReply{}, errors.New("stdin_base64 解码失败")
					}
				} else if v.Stdin != "" {
					data = []byte(v.Stdin)
				}
				if err := s.WriteInput(ctx, p, v.ID, data, v.EOF); err != nil {
					return ToolReply{}, err
				}
				wroteOrSignaled = true
				effect = engine.EffectUnknown
			}
			if v.Signal != "" {
				if v.Cursor == nil && preCursor == nil {
					_, curSl, _ := s.ReadJobStream(p, v.ID, 0, 1, "all")
					c := curSl.TotalSize
					preCursor = &c
				}
				if _, err := s.SendSignal(ctx, p, v.ID, v.Signal); err != nil {
					return ToolReply{}, err
				}
				wroteOrSignaled = true
				effect = engine.EffectUnknown
			}

			cursor := int64(-1)
			if v.Cursor != nil {
				cursor = *v.Cursor
			} else if preCursor != nil {
				cursor = *preCursor
			}
			hasExplicitWait := v.YieldMs != nil || v.WaitMs != nil
			waitMs := 0
			if hasExplicitWait {
				waitMs = resolveYieldMs(v.YieldMs, v.WaitMs, 0, dispatchStart)
			} else if wroteOrSignaled {
				waitMs = resolveYieldMs(nil, nil, 250, dispatchStart)
			} else if v.Cursor != nil {
				waitMs = resolveYieldMs(nil, nil, DefaultYieldMs, dispatchStart)
			}
			var (
				j   engine.Job
				sl  engine.StreamSlice
				err error
			)
			waitStarted := time.Now()
			grace := time.Duration(0)
			if wroteOrSignaled {
				grace = 40 * time.Millisecond
			}
			waitCtx, stopWake, wokeByMail := collabWakeContext(ctx, s, p, collabWorker, grace)
			if !hasExplicitWait && !wroteOrSignaled && v.Cursor != nil {
				if curJob, jErr := s.Job(p, v.ID); jErr == nil && curJob.Active() && curJob.Mode == "exec" && !curJob.Persistent {
					j, sl, err = s.WaitExecChunk(waitCtx, p, v.ID, cursor, waitMs, 128<<10, v.Stream)
				} else {
					j, sl, err = s.WaitOutput(waitCtx, p, v.ID, cursor, waitMs, 128<<10, v.Stream)
				}
			} else {
				j, sl, err = s.WaitOutput(waitCtx, p, v.ID, cursor, waitMs, 128<<10, v.Stream)
			}
			stopWake()
			if err != nil && ctx.Err() == nil && *wokeByMail {
				j, sl, err = s.ReadJobStream(p, v.ID, cursor, 128<<10, v.Stream)
			}
			if waitMs > 0 {
				s.Routes.Waited(traceID, time.Since(waitStarted).Milliseconds())
			}
			if err != nil {
				return ToolReply{}, err
			}
			s.BindTaskWorker(j.ID, collabWorker.ID, j.Active() && !j.Persistent, j.Cwd)
			parts := []string{fmt.Sprintf("state=%s", j.State)}
			if j.Active() {
				if j.PID > 0 {
					parts = append(parts, fmt.Sprintf("pid=%d", j.PID))
				}
				if j.Created > 0 {
					elapsed := time.Since(time.UnixMilli(j.Created)).Round(10 * time.Millisecond)
					parts = append(parts, "elapsed="+elapsed.String())
				}
				if sl.NextCursor == sl.Cursor && isLocalNode(j.Node) && j.PID > 0 {
					if chName := sampleActiveChildComm(j.PID); chName != "" {
						parts = append(parts, "child="+chName)
					}
				}
			} else if j.ExitCode != nil {
				parts = append(parts, fmt.Sprintf("exit=%d", *j.ExitCode))
			}
			if j.Signal != "" {
				parts = append(parts, "signal="+j.Signal)
			}
			parts = append(parts,
				fmt.Sprintf("cursor=%d", sl.Cursor),
				fmt.Sprintf("next_cursor=%d", sl.NextCursor),
				fmt.Sprintf("more=%t", sl.More),
				"cwd="+j.Cwd,
				"id="+j.ID,
			)
			if streamPreviewOmitted(sl, j, v.Encoding) {
				parts = append(parts, "preview=truncated")
			}
			if j.Truncated {
				parts = append(parts, "log_truncated=true")
			}
			hdr := strings.Join(parts, " ")
			if typedEncoding(v.Encoding) {
				return typedReply(s, p, j, attachNodeHeader(hdr, j.Node), v.Encoding)
			}
			body := formatStreamBody(sl, j, v.Encoding)
			if body != "" {
				hdr += "\n" + body
			}
			return ToolReply{Text: attachNodeHeader(hdr, j.Node), Effect: j.Effect}, nil

		case "jobs":
			var v JobsArgs
			if len(raw) > 0 {
				_ = json.Unmarshal(raw, &v)
			}
			nodeFilter := targetNode
			if execNode != "local" {
				nodeFilter = execNode
			}
			limit := v.Limit
			if limit <= 0 || limit > 100 {
				limit = 30
			}
			list, err := s.Tasks(p, engine.TaskQuery{Node: nodeFilter, State: v.State, Limit: limit})
			if err != nil {
				return ToolReply{}, err
			}
			lines := formatTaskLines(list, time.Now().UnixMilli())
			if len(lines) == 0 {
				return ToolReply{Text: "no matching jobs"}, nil
			}
			return ToolReply{Text: strings.Join(lines, "\n")}, nil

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
