package gateway

import (
	"context"
	"errors"
	"fmt"
	"magterm/internal/engine"
	"strings"
	"time"
)

func formatTaskLines(tasks []engine.Task, now int64) []string {
	lines := make([]string, 0, len(tasks))
	for _, t := range tasks {
		if j := t.RPC; j != nil {
			lines = append(lines, fmt.Sprintf("id=%s kind=%s state=%s node=%s operation=%q elapsed=%s", j.ID, t.Kind(), j.State, j.Node, j.Operation, formatElapsed(t.Elapsed(now))))
			continue
		}
		j := t.Process
		cmd := j.Spec.Command
		if cmd == "" {
			cmd = strings.Join(j.Spec.Argv, " ")
		}
		cmd = strings.ReplaceAll(strings.TrimSpace(cmd), "\n", " ; ")
		if len(cmd) > 72 {
			cmd = cmd[:72] + "..."
		}
		exit := "-"
		if j.ExitCode != nil {
			exit = fmt.Sprintf("%d", *j.ExitCode)
		}
		line := fmt.Sprintf("id=%s kind=%s state=%s exit=%s pid=%d elapsed=%s cwd=%s cmd=%q", j.ID, t.Kind(), j.State, exit, j.PID, formatElapsed(t.Elapsed(now)), j.Cwd, cmd)
		if j.Effect != "" {
			line += " effect=" + string(j.Effect)
		}
		lines = append(lines, attachNodeHeader(line, j.Node))
	}
	return lines
}

func formatRemoteJobs(remote string, local []string, v JobsArgs, node string) string {
	active, exact, _ := engine.NormalizeTaskQueryState(v.State)
	lim := v.Limit
	if lim <= 0 || lim > 100 {
		lim = 30
	}
	lines := append([]string{}, local...)
	for _, line := range strings.Split(remote, "\n") {
		fields := strings.Fields(line)
		if len(fields) == 0 || !strings.HasPrefix(fields[0], "id=") {
			continue
		}
		state := ""
		for _, f := range fields[1:] {
			if strings.HasPrefix(f, "state=") {
				state = strings.TrimPrefix(f, "state=")
				break
			}
		}
		if state == "" || exact != "" && state != exact || active && state != "starting" && state != "running" && state != "waiting_for_human" {
			continue
		}
		lines = append(lines, attachNodeHeader(line, node))
	}
	if len(lines) == 0 {
		return "no matching jobs"
	}
	return strings.Join(lines[:min(lim, len(lines))], "\n")
}

// jobStatus observes the same authorized task as io. It never consumes a log
// cursor, writes stdin, signals a process, or decodes an external RPC result.
// An explicit bounded wait follows completion, not the next stdout byte.
func validateStatusIO(v IOArgs) error {
	if v.Stream == "status" && (v.Stdin != "" || v.StdinBase64 != "" || v.EOF || v.Signal != "" || v.Encoding != "" || v.Cursor != nil) {
		return engine.WithEffect(errors.New("io stream=status is read-only; omit cursor, encoding, stdin and signal"), engine.EffectNone)
	}
	return nil
}

// Older endpoints may ignore stream=status. Do not mislabel their output as
// a status-only receipt; no mutating arguments may have been forwarded.
func checkRemoteStatusReply(rep ToolReply) (ToolReply, error) {
	if rep.IsError {
		return rep, nil
	}
	for _, f := range strings.Fields(statusHeaderLine(rep.Text)) {
		if f == "output=not_read" {
			return rep, nil
		}
	}
	return ToolReply{}, engine.WithEffect(errors.New("remote endpoint does not provide a status-only receipt; upgrade the endpoint or use ordinary io"), engine.EffectNone)
}

func jobStatus(ctx context.Context, s *engine.Store, p engine.Principal, node string, v IOArgs, worker engine.CollabWorker, started time.Time, traceID uint64) (ToolReply, error) {
	if err := validateStatusIO(v); err != nil {
		return ToolReply{}, err
	}
	t, err := s.Task(p, v.ID, node)
	if err != nil {
		return ToolReply{}, engine.WithEffect(err, engine.EffectNone)
	}
	if t.RPC != nil && !rpcJobAuthorized(s, p, *t.RPC) {
		return ToolReply{}, engine.WithEffect(engine.ErrDenied, engine.EffectNone)
	}
	s.Routes.Bind(traceID, t.ID())
	waitMs := resolveYieldMs(v.YieldMs, v.WaitMs, 0, started)
	if waitMs > 0 && t.Active() {
		wctx, stop, woke := collabWakeContext(ctx, s, p, worker, 0)
		waitStarted := time.Now()
		_, err = s.WaitTask(wctx, p, v.ID, node, waitMs)
		stop()
		s.Routes.Waited(traceID, time.Since(waitStarted).Milliseconds())
		if err != nil && !(ctx.Err() == nil && *woke) {
			return ToolReply{}, engine.WithEffect(err, engine.EffectNone)
		}
		// Re-read with current authorization after the wait, including revocation.
		t, err = s.Task(p, v.ID, node)
		if err != nil {
			return ToolReply{}, engine.WithEffect(err, engine.EffectNone)
		}
		if t.RPC != nil && !rpcJobAuthorized(s, p, *t.RPC) {
			return ToolReply{}, engine.WithEffect(engine.ErrDenied, engine.EffectNone)
		}
	}
	state := ""
	exit := ""
	var processExit *int
	if !t.Active() && worker.ID != "" {
		s.ClearTrackedBgJob(worker.ID, t.ID())
	}
	if t.Process != nil {
		state = t.Process.State
		if t.Process.ExitCode != nil {
			exit = fmt.Sprintf(" exit=%d", *t.Process.ExitCode)
			processExit = t.Process.ExitCode
		}
	} else {
		state = t.RPC.State
	}
	clampedPart := ""
	if t.Active() {
		if clamped := yieldClampedMs(v.YieldMs, v.WaitMs); clamped > 0 {
			clampedPart = fmt.Sprintf(" yield_clamped=%d", clamped)
		}
	}
	rep := ToolReply{Text: attachNodeHeader(fmt.Sprintf("state=%s%s id=%s elapsed=%s output=not_read%s", state, exit, t.ID(), formatElapsed(t.Elapsed(time.Now().UnixMilli())), clampedPart), t.Node()), Effect: engine.EffectNone, ProcessExit: processExit}
	if processExit != nil && *processExit != 0 {
		rep.Text = appendHeaderControlTail(rep.Text, "[magterm.control] read_failure="+axResumeIO(rep, t.ID(), 0, false))
	}
	return rep, nil
}
