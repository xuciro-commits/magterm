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
			return nil, errors.New("未知工具")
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

func NewMCP(d Dispatch) *mcp.Server { return NewMCPWithOptions(d, nil) }
func NewMCPWithOptions(d Dispatch, opts *mcp.ServerOptions) *mcp.Server {
	s := mcp.NewServer(&mcp.Implementation{Name: "quickrun", Version: engine.Version}, opts)
	add[RunArgs](s, d, "run", "在已授权工作区执行命令，最多等待 25 秒并返回任务 ID、状态和尾部日志。若仍运行，请使用 wait/logs。提供 argv 或明确启用的可信 Shell 命令。", false)
	add[RunArgs](s, d, "start", "启动持久化执行任务。监督进程存续期间，客户端断开或服务重启不影响任务。提供 argv 或 command；默认超时 600 秒，最大 7200 秒。", false)
	add[LogsArgs](s, d, "logs", "读取尾部日志或指定字节偏移的日志片段（最大 64 KiB），同时返回任务状态。", true)
	add[WaitArgs](s, d, "wait", "最多等待任务 25 秒，即使任务仍在运行也返回当前状态。", true)
	add[JobArgs](s, d, "stop", "请求取消此任务管理的进程组。", false)
	add[Empty](s, d, "jobs", "列出已授权工作区的近期任务和运行中任务。", true)
	add[Empty](s, d, "workspaces", "列出已授权工作区及执行策略。", true)
	return s
}

func ErrorText(err error) string { return fmt.Sprint(err) }
