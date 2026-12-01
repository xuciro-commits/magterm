package gateway

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"magterm/internal/engine"
	"magterm/internal/mcp"
)

type ToolReply struct {
	Text       string              `json:"text"`
	IsError    bool                `json:"is_error,omitempty"`
	Contents   []ReplyContent      `json:"contents,omitempty"`
	Structured map[string]any      `json:"structured,omitempty"`
	Native     *mcp.CallToolResult `json:"native,omitempty"`
}

type Dispatch func(context.Context, string, json.RawMessage) (ToolReply, error)

type ExecArgs struct {
	Capability  string            `json:"capability,omitempty" jsonschema:"optional approved native MCP binding, e.g. cua-driver; mutually exclusive with command/argv"`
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
	TimeoutS    *int              `json:"timeout_s,omitempty"`
	YieldMs     *int              `json:"yield_ms,omitempty"`
	WaitMs      *int              `json:"wait_ms,omitempty"`
	Cols        uint16            `json:"cols,omitempty"`
	Rows        uint16            `json:"rows,omitempty"`
	Encoding    string            `json:"encoding,omitempty" jsonschema:"stdout format: utf8 (default), base64 (lossless slices), image (PNG/JPEG/GIF), audio, resource, resource_link (HTTPS link JSON), json (object). Typed formats require completed non-PTY exec, max 4 MiB; use io with same encoding after yield."` // "utf8" | "base64" | "image" | "audio" | "resource" | "resource_link" | "json"
}

type SessionArgs struct {
	Node      string            `json:"node,omitempty"`
	Workspace string            `json:"workspace,omitempty"`
	RequestID string            `json:"request_id,omitempty"`
	Action    string            `json:"action,omitempty"` // "open" | "exec" | "resize" | "list" | "close"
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
	Node        string `json:"node,omitempty"`
	ID          string `json:"id"`
	Stdin       string `json:"stdin,omitempty"`
	StdinBase64 string `json:"stdin_base64,omitempty"`
	EOF         bool   `json:"eof,omitempty"`
	Signal      string `json:"signal,omitempty"` // SIGINT, SIGTSTP, SIGCONT, SIGTERM, SIGKILL, SIGHUP, SIGQUIT, EOF
	Cursor      *int64 `json:"cursor,omitempty"`
	Stream      string `json:"stream,omitempty"`                                                                                                                                                                                                                                                                // "all" | "stdout" | "stderr"
	Encoding    string `json:"encoding,omitempty" jsonschema:"stdout format: utf8 (default), base64 (lossless slices), image (PNG/JPEG/GIF), audio, resource, resource_link (HTTPS link JSON), json (object). Typed formats require completed non-PTY exec, max 4 MiB; use io with same encoding after yield."` // "utf8" | "base64" | "image" | "audio" | "resource" | "resource_link" | "json"
	YieldMs     *int   `json:"yield_ms,omitempty"`
	WaitMs      *int   `json:"wait_ms,omitempty"`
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
	Node  string `json:"node,omitempty"`
	State string `json:"state,omitempty"` // "active" | "all"
	Limit int    `json:"limit,omitempty"`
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

func safeUTF8Window(raw []byte, jobID string) string {
	if len(raw) == 0 {
		return ""
	}
	const headKeep = 16384
	const tailKeep = 32768
	const limit = headKeep + tailKeep
	toText := func(b []byte) string {
		if utf8.Valid(b) {
			return string(b)
		}
		return strings.ToValidUTF8(string(b), "\ufffd")
	}
	if len(raw) <= limit {
		return toText(raw)
	}
	omitted := len(raw) - limit
	return fmt.Sprintf("%s\n... [omitted %d bytes; call io(id=%q, cursor=...) for lossless slices] ...\n%s",
		toText(raw[:headKeep]), omitted, jobID, toText(raw[len(raw)-tailKeep:]))
}

func formatStreamBody(sl engine.StreamSlice, mode, encoding, id string) string {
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
	if mode == "pty" {
		return safeUTF8Window(sl.Merged, id)
	}
	outText := safeUTF8Window(sl.Stdout, id)
	errText := safeUTF8Window(sl.Stderr, id)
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
		if !p.Admin {
			fresh, e := s.CurrentCapabilityPrincipal(p)
			if e != nil {
				return ToolReply{}, e
			}
			p = fresh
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

		// Observe real calls at the dispatch boundary, independent of the UI plugin.
		// A route means a selected and authorized target, not proof of process start.
		// A returned MCP call may still have an active background job.
		node, _ := stripNodeField(raw)
		if node == "" {
			node = "local"
		}
		var traceID uint64
		switch name {
		case "exec", "session", "io":
			traceID = s.Routes.Begin(p.Name, node, name)
		}
		if traceID != 0 {
			defer func() { s.Routes.End(traceID, retErr != nil || reply.IsError) }()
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

			tree, err := (Server{Store: s, BaseURL: baseURL}).topology(ctx, p)
			if err != nil {
				return ToolReply{}, err
			}
			views := append(tree.Devices, tree.Routed...)
			var lines []string
			for _, v := range views {
				st := "offline"
				if v.Online {
					st = "online"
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
			}
			if len(lines) == 0 {
				return ToolReply{Text: "no authorized nodes"}, nil
			}
			if caps, e := capabilityViews(s, p); e == nil {
				for _, c := range caps {
					if c.Enabled {
						lines = append(lines, fmt.Sprintf("capability=%s node=%s state=%s native_proxy=%t", c.ID, c.Node, c.State, c.ProxyAllowed))
					}
				}
			}
			lines = append(lines, resourceDiscoverySummary(ctx, s, p)...)
			return ToolReply{Text: strings.Join(lines, "\n") + "\n" + protocolReply(s, p).Text + "\nCapabilities: nodes(action=discover); use nodes(action=describe,capability=ID,node=NODE). Skills: skills/list, skills/get, resources/read or nodes(action=skills/list|skills/get|skills/read). Shared MCP: nodes(action=mcp/list|mcp/tools|mcp/describe)."}, nil
		}

		targetNode, cleanedRaw := stripNodeField(raw)
		if !p.AllowsNode(targetNode) {
			return ToolReply{}, engine.ErrDenied
		}
		if strings.Contains(targetNode, "/") {
			if traceID != 0 {
				s.Routes.Route(traceID)
			}
			return dispatchDeviceRoute(ctx, s, p, targetNode, name, cleanedRaw)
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
			if n.IsCallback() {
				// A device invitation is not a bypass around the local client's
				// existing workspace and PTY restrictions.
				if !p.Admin {
					w, e := s.Workspace(p, p.Workspace)
					if e != nil || !w.Shell {
						return ToolReply{}, engine.ErrDenied
					}
					if name == "exec" {
						var v ExecArgs
						if json.Unmarshal(cleanedRaw, &v) != nil {
							return ToolReply{}, engine.ErrDenied
						}
						if v.PTY && !p.Grants.AllowPTY {
							return ToolReply{}, engine.ErrDenied
						}
					}
					if name == "session" && !p.Grants.AllowPTY {
						return ToolReply{}, engine.ErrDenied
					}
				}
				if name == "exec" || name == "session" {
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
			}
			if !n.IsNativeSSH() {
				base, tok, rErr := s.ResolveNodeEndpoint(targetNode)
				if rErr != nil {
					return ToolReply{}, rErr
				}
				if traceID != 0 {
					s.Routes.Route(traceID)
				}
				remote := NewRemote(base, tok)
				remote.HTTP = s.NodeHTTPClient(n, 35*time.Second)
				var rep ToolReply
				var dErr error
				if !p.Admin || p.Delegated {
					rep, dErr = dispatchDelegated(ctx, s, p, remote, targetNode+":"+n.Identity, "local", "", name, cleanedRaw)
				} else {
					rep, dErr = remote.Dispatch(ctx, name, cleanedRaw)
				}
				if dErr != nil {
					return ToolReply{}, dErr
				}
				rep.Text = attachNodeHeader(rep.Text, targetNode)
				return rep, nil
			}
			execNode = targetNode
		}
		if traceID != 0 {
			s.Routes.Route(traceID)
		}
		raw = cleanedRaw

		switch name {
		case "exec":
			var v ExecArgs
			if err := json.Unmarshal(raw, &v); err != nil {
				return ToolReply{}, err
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
			if v.TimeoutS != nil {
				if *v.TimeoutS == 0 {
					spec.NoTimeout = true
				} else {
					spec.TimeoutS = *v.TimeoutS
				}
			} else if v.Background || v.KeepStdin {
				spec.NoTimeout = true
			}
			t0 := time.Now()
			j, reused, err := s.StartWithIdempotency(p, spec)
			if err != nil {
				return ToolReply{}, err
			}
			waitMs := 0
			if !v.Background {
				waitMs = resolveYieldMs(v.YieldMs, v.WaitMs, DefaultYieldMs, dispatchStart)
			}
			if waitMs > 0 && j.Active() {
				j, _ = s.Wait(ctx, p, j.ID, waitMs)
			}
			j, sl, err := s.ReadJobStream(p, j.ID, 0, 256<<10, "all")
			if err != nil {
				return ToolReply{}, err
			}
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
			if typedEncoding(v.Encoding) {
				return typedReply(s, p, j, attachNodeHeader(hdr, j.Node), v.Encoding)
			}
			body := formatStreamBody(sl, j.Mode, v.Encoding, j.ID)
			txt := hdr
			if body != "" {
				txt += "\n" + body
			}
			txt = attachNodeHeader(txt, j.Node)
			failed := !j.Active() && j.State != "succeeded"
			return ToolReply{Text: txt, IsError: failed}, nil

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
					Node:       execNode,
					Workspace:  v.Workspace,
					RequestID:  v.RequestID,
					Mode:       mode,
					Persistent: true,
					Cwd:        v.Cwd,
					Env:        v.Env,
					Cols:       v.Cols,
					Rows:       v.Rows,
				}
				j, sl, reused, err := s.SessionOpenWithIdempotency(ctx, p, spec)
				if err != nil {
					return ToolReply{}, err
				}
				if v.Command != "" && !reused {
					waitMs := resolveYieldMs(v.YieldMs, v.WaitMs, DefaultYieldMs, dispatchStart)
					if waitMs == 0 {
						waitMs = 1
					}
					t0 := time.Now()
					j, sl, err = s.SessionExec(ctx, p, j.ID, v.Command, waitMs)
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
				body := formatStreamBody(sl, j.Mode, "utf8", j.ID)
				if strings.TrimSpace(body) != "" {
					hdr += "\n" + body
				}
				return ToolReply{Text: attachNodeHeader(hdr, j.Node)}, nil

			case "exec":
				if v.ID == "" || v.Command == "" {
					return ToolReply{}, errors.New("session exec 需要提供会话 id 与 command")
				}
				waitMs := resolveYieldMs(v.YieldMs, v.WaitMs, DefaultYieldMs, dispatchStart)
				if waitMs == 0 {
					waitMs = 1
				}
				t0 := time.Now()
				j, sl, err := s.SessionExec(ctx, p, v.ID, v.Command, waitMs)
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
				if execNode != "local" || terminalOnly(ctx) {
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
			if strings.HasPrefix(v.ID, "mcpjob-") {
				return mcpJobIO(ctx, s, p, execNode, v, dispatchStart)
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
			if !hasExplicitWait && !wroteOrSignaled && v.Cursor != nil {
				if curJob, jErr := s.Job(p, v.ID); jErr == nil && curJob.Active() && curJob.Mode == "exec" && !curJob.Persistent {
					j, sl, err = s.WaitExecChunk(ctx, p, v.ID, cursor, waitMs, 128<<10, v.Stream)
				} else {
					j, sl, err = s.WaitOutput(ctx, p, v.ID, cursor, waitMs, 128<<10, v.Stream)
				}
			} else {
				j, sl, err = s.WaitOutput(ctx, p, v.ID, cursor, waitMs, 128<<10, v.Stream)
			}
			if err != nil {
				return ToolReply{}, err
			}
			parts := []string{fmt.Sprintf("state=%s", j.State)}
			if !j.Active() && j.ExitCode != nil {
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
			hdr := strings.Join(parts, " ")
			if typedEncoding(v.Encoding) {
				return typedReply(s, p, j, attachNodeHeader(hdr, j.Node), v.Encoding)
			}
			body := formatStreamBody(sl, j.Mode, v.Encoding, j.ID)
			if body != "" {
				hdr += "\n" + body
			}
			return ToolReply{Text: attachNodeHeader(hdr, j.Node)}, nil

		case "jobs":
			var v JobsArgs
			if len(raw) > 0 {
				_ = json.Unmarshal(raw, &v)
			}
			nodeFilter := ""
			if execNode != "local" || terminalOnly(ctx) {
				nodeFilter = execNode
			}
			list, err := s.JobsByNode(p, nodeFilter)
			if err != nil {
				return ToolReply{}, err
			}
			limit := v.Limit
			if limit <= 0 || limit > 100 {
				limit = 30
			}
			now := time.Now().UnixMilli()
			var lines []string
			rpcJobs, e := s.MCPJobs(p, nodeFilter, v.State == "active", limit)
			if e != nil {
				return ToolReply{}, e
			}
			for _, j := range rpcJobs {
				lines = append(lines, fmt.Sprintf("id=%s kind=mcp state=%s node=%s operation=%q elapsed=%s", j.ID, j.State, j.Node, j.Operation, formatElapsed(func() int64 {
					if j.Active() {
						return now - j.Created
					}
					return j.Updated - j.Created
				}())))
			}
			for _, j := range list {
				if len(lines) >= limit {
					break
				}
				if v.State == "active" && !j.Active() {
					continue
				}
				end := now
				if !j.Active() {
					end = j.Updated
				}
				cmdDesc := j.Spec.Command
				if cmdDesc == "" {
					cmdDesc = strings.Join(j.Spec.Argv, " ")
				}
				cmdDesc = strings.ReplaceAll(strings.TrimSpace(cmdDesc), "\n", " ; ")
				if len(cmdDesc) > 72 {
					cmdDesc = cmdDesc[:72] + "..."
				}
				kind := j.Mode
				if j.Persistent {
					kind = "session:" + j.Mode
				}
				exitStr := "-"
				if j.ExitCode != nil {
					exitStr = fmt.Sprintf("%d", *j.ExitCode)
				}
				ln := fmt.Sprintf("id=%s kind=%s state=%s exit=%s pid=%d elapsed=%s cwd=%s cmd=%q",
					j.ID, kind, j.State, exitStr, j.PID, formatElapsed(end-j.Created), j.Cwd, cmdDesc)
				lines = append(lines, attachNodeHeader(ln, j.Node))
				if len(lines) >= limit {
					break
				}
			}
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
		code := 0
		if j.ExitCode != nil {
			code = *j.ExitCode
		}
		hdr = fmt.Sprintf("state=%s exit=%d elapsed=%s cwd=%s session=%s", j.State, code, formatElapsed(elapsedMs), j.Cwd, j.ID)
		isErr = code != 0
	}
	body := formatStreamBody(sl, j.Mode, "utf8", j.ID)
	if body != "" {
		hdr += "\n" + body
	}
	return ToolReply{Text: hdr, IsError: isErr}
}

func addPrimitive[In any](server *mcp.Server, d Dispatch, name, desc string, readOnly bool, confirmBeforeExec bool) {
	destructive := !readOnly && confirmBeforeExec
	openWorld := false
	mcp.AddTool(server, &mcp.Tool{
		Name:        name,
		Description: desc,
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: readOnly, DestructiveHint: &destructive, OpenWorldHint: &openWorld},
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in In) (*mcp.CallToolResult, any, error) {
		raw, err := json.Marshal(in)
		if err != nil {
			return nil, nil, err
		}
		rep, err := d(ctx, name, raw)
		if err != nil {
			return nil, nil, err
		}
		return rep.MCPResult(), nil, nil
	})
}

func NewMCP(d Dispatch) *mcp.Server { return NewMCPWithOptions(d, nil) }

func NewMCPWithOptions(d Dispatch, opts *mcp.ServerOptions) *mcp.Server {
	return NewMCPForClient(d, opts, false)
}

func NewMCPForClient(d Dispatch, opts *mcp.ServerOptions, confirmBeforeExec bool) *mcp.Server {
	if opts == nil {
		opts = &mcp.ServerOptions{}
	}
	copyOpts := *opts
	copyOpts.Instructions = strings.TrimSpace(copyOpts.Instructions + "\n" + capabilityInstructions + "\n" + skillsInstructions + "\n" + mcpLibraryInstructions)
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
	addPrimitive[ExecArgs](s, d, "exec", "在本机或任意免装 SSH 远端节点(node)直接执行原生登录 Shell 命令(command)或程序(argv)。保留真实登录环境、独立 stdout/stderr、退出码、信号及 Base64 无损二进制；encoding=image/audio/resource/resource_link/json 可将完整 stdout 作为标准 MCP 图片、音频、内嵌资源或 JSON 对象返回（非 PTY，最多 4 MiB，后台任务完成后通过 io 同 encoding 读取）；默认 15s 自动平滑让出(yield_ms/wait_ms，避开客户端 25s RPC 超时并返回 state=running、job 与 next_cursor 供 io 续读)，支持 request_id 幂等去重与 timeout_s=0 无限后台运行。Computer Use: exec argv=[cua-driver,list-tools] / describe TOOL / list_windows / get_window_state, use AX/background only. Approved local Cua MCP: capability=cua-driver, operation, arguments. See nodes(action=discover/describe).", false, confirmBeforeExec)
	addPrimitive[SessionArgs](s, d, "session", "管理本机或免装 SSH 远端节点的持久化交互式 Shell / PTY 伪终端会话(open / exec / resize / list / close)。完整保留 cd、export、alias、作业控制及 vim/top/REPL 交互终端语义；长命令默认 15s 自动平滑让出(yield_ms/wait_ms)。", false, confirmBeforeExec)
	addPrimitive[IOArgs](s, d, "io", "对运行中的任务或持久会话进行事件驱动的原始流读写与信号控制：写入文本或 Base64 二进制 stdin、关闭 EOF、发送 SIGINT(Ctrl+C)/SIGTSTP(Ctrl+Z)/SIGCONT/SIGTERM/SIGKILL，以及按 cursor 分流续读 stdout/stderr；encoding=image/audio/resource/resource_link/json 可读取已完成非 PTY exec 的完整 stdout（最多 4 MiB）(跟进运行中任务默认等待至多 15s 直至完成或新输出到达)。", false, confirmBeforeExec)
	addPrimitive[JobsArgs](s, d, "jobs", "查看当前活跃或近期的持久化会话与后台进程状态。", true, confirmBeforeExec)
	addPrimitive[NodesArgs](s, d, "nodes", "列出获准访问的计算节点。action=discover: 能力目录；action=describe,node=local,capability=cua-driver,operation=get_window_state: 用法及 Schema。Computer Use 通过 exec 调用 Cua Driver，优先 AX/background。MCP: action=mcp/list, mcp/tools, mcp/describe; exec with capability ID and operation. Skills: action=skills/list 查找分配的技能；skills/get 和 skills/read 带 uri 读取。", true, confirmBeforeExec)
	addSkillsExtension(s, d)
	return s
}

func ErrorText(err error) string { return fmt.Sprint(err) }
