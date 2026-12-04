package gateway

import (
	"fmt"
	"magterm/internal/engine"
	"strings"
)

// The engine owns selection, ordering and task semantics; the gateway
// only renders the legacy human-readable protocol.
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

// Legacy lightweight endpoints may ignore state/limit. Their canonical rows
// are filtered again at the gateway, without interpreting command output.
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
