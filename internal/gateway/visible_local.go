package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"magterm/internal/engine"
	"magterm/internal/ptycore"
)

// Only live interaction uses a 60s per-input budget. Public primitives and
// ordinary process waits remain unchanged.
type interactionTransportKey struct{}

func liveInteractionCall(name string, raw json.RawMessage) bool {
	var v struct {
		Action string `json:"action"`
		Stream string `json:"stream"`
	}
	if json.Unmarshal(raw, &v) != nil {
		return false
	}
	v.Action = strings.ToLower(strings.TrimSpace(v.Action))
	return name == "io" && v.Stream == "interaction" || name == "session" && (v.Action == "wait-input" || v.Action == "wait-input-v4" || v.Action == "wait-input-v3" || v.Action == "wait-input-v2")
}

// Limit a transport slice without changing the user's logical round.
func LimitInteractionTransport(name string, raw json.RawMessage, ms int) json.RawMessage {
	if !liveInteractionCall(name, raw) || ms <= 0 {
		return raw
	}
	var v map[string]json.RawMessage
	if json.Unmarshal(raw, &v) != nil {
		return raw
	}
	if prev := interactionTransport(raw); prev > 0 {
		ms = min(ms, prev)
	}
	v["interaction_transport_ms"], _ = json.Marshal(ms)
	out, _ := json.Marshal(v)
	return out
}
func interactionTransport(raw json.RawMessage) int {
	var v struct {
		Ms int `json:"interaction_transport_ms"`
	}
	_ = json.Unmarshal(raw, &v)
	return min(max(v.Ms, 0), ptycore.MaxInteractionMs)
}
func withInteractionTransport(ctx context.Context, raw json.RawMessage) context.Context {
	return context.WithValue(ctx, interactionTransportKey{}, interactionTransport(raw))
}
func transportMs(ctx context.Context) int {
	v, _ := ctx.Value(interactionTransportKey{}).(int)
	return v
}
func resolveVisiblePolicy(s *engine.Store, v SessionArgs) (ptycore.InteractionPolicy, error) {
	initial, cap := 0, 0
	if v.WaitMs != nil {
		if *v.WaitMs < 1 || *v.WaitMs > 3600000 {
			return ptycore.InteractionPolicy{}, errors.New("wait_ms must be positive")
		}
		cap = (*v.WaitMs + 999) / 1000
	}
	if v.YieldMs != nil {
		if *v.YieldMs < 1 || *v.YieldMs > 3600000 {
			return ptycore.InteractionPolicy{}, errors.New("yield_ms must be positive")
		}
		initial = (*v.YieldMs + 999) / 1000
	}
	return ptycore.ResolveInteractionPolicy(initial, cap, s.TerminalWaitSeconds())
}
func runVisibleLocal(c executionCall, v SessionArgs) (ToolReply, error) {
	if v.PTY != nil && !*v.PTY {
		return ToolReply{}, errors.New("现场窗口必须使用PTY")
	}
	if !ptycore.VisibleAvailable() {
		return ToolReply{}, errors.New("本机没有已登录的可用桌面")
	}
	j, _, reused, e := c.s.SessionOpenWithIdempotency(c.ctx, c.p, engine.Spec{Node: "local", Workspace: v.Workspace, RequestID: v.RequestID, Mode: "pty", Persistent: true, Visible: true, InitialCommand: v.Command, Cwd: v.Cwd, Env: v.Env, Cols: v.Cols, Rows: v.Rows})
	if e != nil {
		return ToolReply{}, e
	}
	c.s.Routes.Bind(c.traceID, j.ID)
	if !reused {
		c.s.BindTaskWorker(j.ID, c.collabWorker.ID, false, j.Cwd)
	}
	*c.effect = engine.EffectUnknown
	until := time.Now().Add(13 * time.Second)
	for j.State == "starting" && time.Now().Before(until) && c.ctx.Err() == nil {
		select {
		case <-c.ctx.Done():
		case <-time.After(40 * time.Millisecond):
		}
		j, e = c.s.Job(c.p, j.ID)
		if e != nil {
			return ToolReply{}, e
		}
	}
	if j.State != "running" {
		if j.Active() {
			_, _ = c.s.Cancel(c.p, j.ID)
		}
		return ToolReply{}, fmt.Errorf("现场窗口未就绪: session=%s state=%s %s", j.ID, j.State, j.Error)
	}
	if v.Command != "" && !reused {
		if e = c.s.WriteInput(c.ctx, c.p, j.ID, []byte(v.Command+"\r"), false); e != nil {
			return ToolReply{}, e
		}
	}
	return ToolReply{Text: "session=" + j.ID + " state=running visibility=interactive next_cursor=0 node=local", Structured: map[string]any{"session": j.ID, "visible_session_v1": true, "next_cursor": 0}}, nil
}
func runVisibleWaitLocal(c executionCall, v SessionArgs) (ToolReply, error) {
	policy, e := resolveVisiblePolicy(c.s, v)
	if e != nil {
		return ToolReply{}, e
	}
	rep, e := runVisibleWaitLocalPolicy(c, v, policy)
	if e != nil {
		return rep, e
	}
	return verifyVisibleReceipt(rep, "wait-input")
}
func runVisibleWaitLocalPolicy(c executionCall, v SessionArgs, policy ptycore.InteractionPolicy) (ToolReply, error) {
	started, e := c.s.ReplyVisible(c.ctx, c.p, v.ID, v.Command, policy)
	if e != nil {
		return ToolReply{}, e
	}
	st := map[string]any{"session": v.ID, "visible_interaction_v1": true, "stream": "interaction", "started": started, "wait_armed": true, "io_required": true, "interaction_policy": policy}
	note := "keep previous interaction cursor"
	if started {
		out, e := c.s.ReadVisible(c.ctx, c.p, v.ID, 0, policy.InitialS*1000, transportMs(c.ctx))
		if e != nil {
			return ToolReply{}, engine.WithEffect(e, engine.EffectUnknown)
		}
		rep := visibleReadReply(v.ID, out)
		for k, x := range st {
			if _, ok := rep.Structured[k]; !ok {
				rep.Structured[k] = x
			}
		}
		return rep, nil
	}
	return ToolReply{Text: fmt.Sprintf("session=%s state=running stream=interaction wait_armed=true %s node=local", v.ID, note), Structured: st}, nil
}
func visibleReadReply(id string, v engine.VisibleRead) ToolReply {
	state := "running"
	if !v.Active {
		state = "ended"
	}
	raw, _ := json.Marshal(v.Events)
	return ToolReply{Text: fmt.Sprintf("state=%s id=%s stream=interaction cursor=%d next_cursor=%d more=%t wait_armed=%t gap=%t node=local\n%s", state, id, v.Cursor, v.NextCursor, v.More, v.Active, v.Gap, raw), Structured: map[string]any{"visible_interaction_v1": true, "state": state, "id": id, "stream": "interaction", "cursor": v.Cursor, "next_cursor": v.NextCursor, "more": v.More, "wait_armed": v.Active, "gap": v.Gap, "messages": v.Events, "io_required": v.Active}}
}
func runVisibleReadLocal(c executionCall, v IOArgs) (ToolReply, error) {
	cursor := int64(0)
	if v.Cursor != nil {
		cursor = *v.Cursor
	}
	wait := ptycore.InteractionWaitMs(v.YieldMs, v.WaitMs)
	out, e := c.s.ReadVisible(c.ctx, c.p, v.ID, cursor, wait, transportMs(c.ctx))
	if e != nil {
		return ToolReply{}, e
	}
	return visibleReadReply(v.ID, out), nil
}
