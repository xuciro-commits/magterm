package gateway

import (
	"encoding/base64"
	"errors"
	"fmt"
	"strings"
	"time"

	"magterm/internal/engine"
	"magterm/internal/mcp"
	"magterm/internal/ptycore"
)

// The actual execution entry and its discovery projection share one definition.
// Shell/argv/background are modes, and IO input/EOF/signal can compose in one
// call; their help examples are aliases, not independent execution handlers.
type primitiveOperation[A any] struct {
	help     operationSpec
	aliases  []operationSpec
	contract operationContract
	run      func(executionCall, A) (ToolReply, error)
}

func definePrimitiveOperation[A any](help operationSpec, readOnly bool, route string, run func(executionCall, A) (ToolReply, error), aliases ...operationSpec) primitiveOperation[A] {
	var keys []string
	for _, alias := range aliases {
		keys = append(keys, alias.key)
	}
	return primitiveOperation[A]{help: help, aliases: aliases, contract: operationContract{Key: help.key, ReadOnly: readOnly, Route: route, Schema: mcp.InputSchemaFor[A](), Aliases: keys}, run: run}
}

var (
	processOperation                 primitiveOperation[ExecArgs]
	ioOperation, statusOperation     primitiveOperation[IOArgs]
	jobsOperation                    primitiveOperation[JobsArgs]
	fleetOperation                   primitiveOperation[NodesArgs]
	sharedMCPOperation, cuaOperation primitiveOperation[ExecArgs]
)

func buildPrimitiveOperations() {
	processOperation = definePrimitiveOperation(operationSpec{"process.exec", "Execute a command / 执行命令", "shell command run terminal 命令 执行", `exec(command="...")`}, false, "exec:process", runProcess, operationSpec{"process.argv", "Execute argv / 执行参数数组", "argv command binary 参数 程序", `exec(argv=["program","arg"])`}, operationSpec{"process.background", "Start a background job / 后台运行", "background long task 后台 长任务", `exec(command="...",background=true)`}, operationSpec{"update.diagnostics", "Diagnose update / 升级故障现场", "update upgrade failed rollback diagnostics 更新 升级 失败 回滚 诊断", `exec(node="local",command="magterm update-diagnostics") — authorized local shell; records persist across daemon restarts.`})
	ioOperation = definePrimitiveOperation(operationSpec{"job.resume", "Read existing job output / 续读任务输出", "job cursor output stdout stderr logs read resume history background 后台 进度 续读 输出 日志 读取任务输出 读取完整输出 读取输出 完整输出 任务日志 任务结果 输出游标 续读任务 读取日志 查看输出 回读结果", `io(node="ORIGINAL_NODE",id="JOB_ID",cursor=NEXT_CURSOR)`}, false, "io:stream", runJobStream, operationSpec{"job.input", "Send input to a running job / 向任务发送输入", "stdin input pty 输入 终端 写入输入 发送输入 交互输入 输入文字 向任务输入", `io(id="JOB_ID",stdin="...")`}, operationSpec{"job.signal", "Signal a job / 发送进程信号", "signal interrupt terminate cancel 中断 取消 终止任务 停止任务 取消任务 发送信号", `io(id="JOB_ID",signal="SIGINT")`}, operationSpec{"job.eof", "Close input / 关闭标准输入", "stdin eof close input 结束输入 关闭输入 标准输入 发送EOF", `io(id="JOB_ID",eof=true)`})
	statusOperation = definePrimitiveOperation(operationSpec{"job.status", "Check or await task completion / 查看或等待任务状态", "job status completion wait terminal 状态 等结束 不读日志 任务状态 完成状态 退出状态 等待结束 等待完成 是否结束 是否完成 是否停止 任务停止 终态等待 超时状态 确认任务停止 子进程回收", `io(node="ORIGINAL_NODE",id="JOB_ID",stream="status",yield_ms=15000) — omit yield_ms for immediate state; bounded wait ignores stdout activity, returns task state only; use ordinary io to read output afterward. No cursor or input with status. A terminal receipt is not proof that every OS descendant stopped; verify exact process identity on the target if necessary.`}, true, "io:status", runJobStatus)
	// Status consumes no cursor and cannot mutate the task. Discovery must
	// not advertise the write/read-stream fields of the general IO envelope.
	props := statusOperation.contract.Schema["properties"].(map[string]any)
	for _, key := range []string{"stdin", "stdin_base64", "eof", "signal", "encoding", "cursor"} {
		delete(props, key)
	}
	props["stream"] = map[string]any{"type": "string", "const": "status"}
	statusOperation.contract.Schema["required"] = []string{"id", "stream"}
	jobsOperation = definePrimitiveOperation(operationSpec{"job.list", "List jobs / 查询任务", "job list task running history 任务 查询 历史", `jobs(state="active")`}, true, "jobs", runJobs)
	fleetOperation = definePrimitiveOperation(operationSpec{"node.list", "List execution nodes / 查询设备", "node device fleet endpoint 设备 节点", `nodes()`}, true, "nodes:fleet", runFleet)
	sharedMCPOperation = definePrimitiveOperation(operationSpec{"mcp.invoke", "Invoke shared tool / 调用共享工具", "mcp invoke call tool 调用 执行", `exec(node="NODE",capability="SERVER_ID",operation="TOOL",arguments={...})`}, false, "exec:dynamic_mcp", runSharedMCP)
	cuaOperation = definePrimitiveOperation(operationSpec{"cua-driver.invoke", "Invoke desktop tool / 调用桌面工具", "desktop cua driver accessibility browser 桌面 后台 操控", `exec(node="NODE",capability="cua-driver",operation="TOOL",arguments={...}) — inspect live downstream schema using nodes(action="describe",node="NODE",capability="cua-driver",operation="TOOL").`}, false, "exec:dynamic_cua", runCuaCapability)

}
func primitiveContracts() []operationContract {
	return []operationContract{processOperation.contract, ioOperation.contract, statusOperation.contract, jobsOperation.contract, fleetOperation.contract, sharedMCPOperation.contract, cuaOperation.contract}
}
func appendPrimitiveHelp[A any](out []operationSpec, op primitiveOperation[A]) []operationSpec {
	out = append(out, op.help)
	return append(out, op.aliases...)
}
func primitiveHelpEntries() []operationSpec {
	var out []operationSpec
	out = appendPrimitiveHelp(out, processOperation)
	out = appendPrimitiveHelp(out, ioOperation)
	out = appendPrimitiveHelp(out, statusOperation)
	out = appendPrimitiveHelp(out, jobsOperation)
	out = appendPrimitiveHelp(out, fleetOperation)
	out = appendPrimitiveHelp(out, sharedMCPOperation)
	out = appendPrimitiveHelp(out, cuaOperation)
	return out
}
func runJobStatus(c executionCall, v IOArgs) (ToolReply, error) {
	return jobStatus(c.ctx, c.s, c.p, c.execNode, v, c.collabWorker, c.dispatchStart, c.traceID)
}
func runSharedMCP(c executionCall, v ExecArgs) (ToolReply, error) {
	return invokeLibraryMCP(c.ctx, c.s, c.p, c.execNode, v)
}

func runProcess(c executionCall, v ExecArgs) (ToolReply, error) {
	ctx := c.ctx
	s := c.s
	p := c.p
	execNode := c.execNode
	traceID := c.traceID
	collabWorker := c.collabWorker
	dispatchStart := c.dispatchStart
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
		Label:       strings.TrimSpace(v.Task),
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
	if reused {
		s.RefreshTaskWorker(j.ID, collabWorker.ID, j.Active(), j.Cwd)
	} else {
		s.BindTaskWorker(j.ID, collabWorker.ID, j.Active(), j.Cwd)
	}
	ym := v.YieldMs
	if ym == nil {
		ym = v.WaitMs
	}
	s.RecordTaskCallMeta(j.ID, collabWorker.ID, v.Task, v.Done, ym)
	*c.effect = engine.EffectUnknown
	waitMs := 0
	if !v.Background {
		waitMs = resolveYieldMs(v.YieldMs, v.WaitMs, DefaultYieldMs, dispatchStart)
	}
	if waitMs > 0 && j.Active() {
		waitStarted := time.Now()
		// Allow fast commands (~150-400ms, e.g. git/status) to complete in one
		// round-trip before yielding for queued collab mail.
		waitCtx, stopWake, wokeByMail := collabWakeContext(ctx, s, p, collabWorker, 450*time.Millisecond)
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
	s.RefreshTaskWorker(j.ID, collabWorker.ID, j.Active(), j.Cwd)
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
		if clamped := yieldClampedMs(v.YieldMs, v.WaitMs); !v.Background && clamped > 0 {
			hdr += fmt.Sprintf(" yield_clamped=%d", clamped)
		}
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

}

func runJobStream(c executionCall, v IOArgs) (ToolReply, error) {
	if engine.IsRPCTask(strings.TrimSpace(v.ID)) {
		return mcpJobIO(c.ctx, c.s, c.p, c.execNode, v, c.dispatchStart)
	}

	ctx := c.ctx
	s := c.s
	p := c.p
	execNode := c.execNode
	traceID := c.traceID
	collabWorker := c.collabWorker
	dispatchStart := c.dispatchStart
	if v.ID == "" {
		return ToolReply{}, errors.New("请提供目标任务或会话 id")
	}
	if j, e := s.Job(p, v.ID); e == nil && j.Node == execNode {
		s.Routes.Bind(traceID, v.ID)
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
		*c.effect = engine.EffectUnknown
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
		*c.effect = engine.EffectUnknown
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
	s.RefreshTaskWorker(j.ID, collabWorker.ID, j.Active() && !j.Persistent, j.Cwd)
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
	if j.Active() {
		if clamped := yieldClampedMs(v.YieldMs, v.WaitMs); clamped > 0 {
			parts = append(parts, fmt.Sprintf("yield_clamped=%d", clamped))
		}
	}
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
	return ToolReply{Text: attachNodeHeader(hdr, j.Node), Effect: j.Effect, ProcessExit: j.ExitCode}, nil

}

func runJobs(c executionCall, v JobsArgs) (ToolReply, error) {
	s := c.s
	p := c.p
	execNode := c.execNode
	targetNode := c.targetNode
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

}

func runFleet(c executionCall, v NodesArgs) (ToolReply, error) {
	ctx := c.ctx
	s := c.s
	p := c.p
	baseURL := c.baseURL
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
		if v.Online && !v.Stale && v.Runtime != nil && v.Runtime.Authorization != nil {
			a := v.Runtime.Authorization
			lines[len(lines)-1] += fmt.Sprintf(" authorization=%s", a.State)
			for _, it := range a.Items {
				lines[len(lines)-1] += fmt.Sprintf(" %s=%s", it.ID, it.State)
			}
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
