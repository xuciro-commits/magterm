package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"quickrun/internal/engine"
)

type Dispatch func(context.Context, string, json.RawMessage) (any, error)
type JobArgs struct {
	Job string `json:"job"`
}
type LogsArgs struct {
	Job    string `json:"job"`
	Offset *int64 `json:"offset,omitempty"`
}
type WaitArgs struct {
	Job   string `json:"job"`
	WaitS int    `json:"wait_s,omitempty"`
}
type Empty struct{}
type RunArgs = engine.Spec
type RunResult struct {
	Job engine.Job `json:"job"`
	Log string     `json:"log"`
}

func Local(s *engine.Store, p engine.Principal) Dispatch {
	return func(ctx context.Context, name string, raw json.RawMessage) (any, error) {
		switch name {
		case "start", "run":
			var v RunArgs
			if err := json.Unmarshal(raw, &v); err != nil {
				return nil, err
			}
			j, err := s.Start(p, v)
			if err != nil {
				return nil, err
			}
			if name == "start" {
				return j, nil
			}
			// A synchronous convenience call waits at most 25 seconds. The accepted job
			// is durable; a disconnected caller can recover it with jobs/wait/logs.
			j, err = s.Wait(ctx, p, j.ID, 25)
			if err != nil {
				return RunResult{Job: j}, err
			}
			l, err := s.Log(p, j.ID, 0, true)
			return RunResult{Job: j, Log: l.Text}, err
		case "jobs":
			return s.Jobs(p)
		case "workspaces":
			return s.Workspaces(p)
		case "logs":
			var v LogsArgs
			if err := json.Unmarshal(raw, &v); err != nil {
				return nil, err
			}
			if v.Offset == nil {
				return s.Log(p, v.Job, 0, true)
			}
			return s.Log(p, v.Job, *v.Offset, false)
		case "wait":
			var v WaitArgs
			if err := json.Unmarshal(raw, &v); err != nil {
				return nil, err
			}
			return s.Wait(ctx, p, v.Job, v.WaitS)
		case "stop":
			var v JobArgs
			if err := json.Unmarshal(raw, &v); err != nil {
				return nil, err
			}
			return s.Cancel(p, v.Job)
		default:
			return nil, errors.New("unknown tool")
		}
	}
}

func add[In any](server *mcp.Server, d Dispatch, name, desc string, readOnly bool) {
	destructive := !readOnly
	openWorld := !readOnly
	mcp.AddTool(server, &mcp.Tool{Name: name, Description: desc, Annotations: &mcp.ToolAnnotations{ReadOnlyHint: readOnly, DestructiveHint: &destructive, OpenWorldHint: &openWorld}}, func(ctx context.Context, _ *mcp.CallToolRequest, in In) (*mcp.CallToolResult, any, error) {
		raw, err := json.Marshal(in)
		if err != nil {
			return nil, nil, err
		}
		out, err := d(ctx, name, raw)
		if err != nil {
			return nil, nil, err
		}
		data, err := json.Marshal(out)
		if err != nil {
			return nil, nil, err
		}
		failed := false
		if r, ok := out.(RunResult); ok {
			failed = !r.Job.Active() && r.Job.State != "succeeded"
		}
		return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: string(data)}}, IsError: failed}, nil, nil
	})
}

func NewMCP(d Dispatch) *mcp.Server {
	s := mcp.NewServer(&mcp.Implementation{Name: "quickrun", Version: engine.Version}, nil)
	add[RunArgs](s, d, "run", "Execute in an authorized workspace. Wait at most 25 seconds and return job ID, state and tail output. If still active, use wait/logs. Provide argv or an explicitly enabled trusted shell command.", false)
	add[RunArgs](s, d, "start", "Start a durable execution job. It survives client disconnects and daemon restarts while its supervisor lives. Provide argv or command; timeout defaults to 600s (max 7200).", false)
	add[LogsArgs](s, d, "logs", "Read log tail or a byte-offset chunk (max 64 KiB) and current job state.", true)
	add[WaitArgs](s, d, "wait", "Wait up to 25 seconds for a job; returns current state even if still active.", true)
	add[JobArgs](s, d, "stop", "Request cancellation of this job's managed process group.", false)
	add[Empty](s, d, "jobs", "List recent and active jobs in authorized workspaces.", true)
	add[Empty](s, d, "workspaces", "List authorized workspaces and execution policy.", true)
	return s
}

func ErrorText(err error) string { return fmt.Sprint(err) }
