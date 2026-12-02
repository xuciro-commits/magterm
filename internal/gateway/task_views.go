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
