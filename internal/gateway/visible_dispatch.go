package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"magterm/internal/engine"
	"magterm/internal/ptycore"
)

func prepareVisibleSessionDispatch(s *engine.Store, name string, parsedArgs *parsedPrimitiveArgs, cleanedRaw json.RawMessage) (string, ptycore.InteractionPolicy, json.RawMessage, error) {
	if name != "session" || parsedArgs.Err != nil {
		return "", ptycore.InteractionPolicy{}, cleanedRaw, nil
	}
	act := strings.ToLower(strings.TrimSpace(parsedArgs.Session.Action))
	if act == "wait-input-v2" || act == "wait-input-v3" || act == "wait-input-v4" {
		act = "wait-input"
	}
	if act != "visible" && act != "wait-input" {
		return "", ptycore.InteractionPolicy{}, cleanedRaw, nil
	}
	var args map[string]any
	if e := json.Unmarshal(cleanedRaw, &args); e != nil {
		return "", ptycore.InteractionPolicy{}, cleanedRaw, e
	}
	var policy ptycore.InteractionPolicy
	if act == "wait-input" {
		var e error
		policy, e = resolveVisiblePolicy(s, parsedArgs.Session)
		if e != nil {
			return "", ptycore.InteractionPolicy{}, cleanedRaw, engine.WithEffect(e, engine.EffectNone)
		}
		if inbound, ok := args["interaction_policy"]; ok {
			raw, _ := json.Marshal(inbound)
			var prior ptycore.InteractionPolicy
			if json.Unmarshal(raw, &prior) == nil && prior.InitialS > 0 && prior.MaxS > 0 {
				policy, e = ptycore.ResolveInteractionPolicy(min(policy.InitialS, prior.InitialS), min(policy.MaxS, prior.MaxS), s.TerminalWaitSeconds())
				if e != nil {
					return "", ptycore.InteractionPolicy{}, cleanedRaw, engine.WithEffect(e, engine.EffectNone)
				}
			}
		}
		args["action"] = "wait-input-v4"
		args["interaction_policy"] = policy
		parsedArgs.Session.Action = "wait-input"
	}
	rewritten, _ := json.Marshal(args)
	return act, policy, rewritten, nil
}

func precheckRemoteVisibleOpen(ctx context.Context, remote Remote, n engine.Node, visibleAction string) error {
	if visibleAction != "visible" || n.IsGateway() {
		return nil
	}
	health, e := remote.Request(ctx, "GET", "/healthz", nil)
	if e != nil {
		return engine.WithEffect(e, engine.EffectNone)
	}
	var cap struct {
		Visible bool `json:"visible_terminal_v1"`
	}
	if json.Unmarshal(health, &cap) != nil || !cap.Visible {
		return engine.WithEffect(errors.New("远端未声明现场可见终端能力"), engine.EffectNone)
	}
	return nil
}

func normalizeRemoteVisibleDispatchError(err error, visibleAction string) error {
	if err == nil || visibleAction != "wait-input" {
		return err
	}
	msg := err.Error()
	if strings.Contains(msg, "unknown session action") || strings.Contains(msg, "计时协议已更新") {
		return engine.WithEffect(errors.New("远端尚不支持新版持续交互计时；请升级受控端"), engine.EffectNone)
	}
	return err
}

func verifyRoutedReply(rep ToolReply, node, visibleAction string, interactionOnly, statusOnly bool) (ToolReply, error) {
	if (visibleAction != "" || interactionOnly) && rep.Structured != nil {
		rep.Structured["node"] = node
	}
	switch {
	case visibleAction != "":
		return verifyVisibleReceipt(rep, visibleAction)
	case interactionOnly:
		return verifyInteractionReceipt(rep)
	case statusOnly:
		return checkRemoteStatusReply(rep)
	default:
		return rep, nil
	}
}

func verifyVisibleReceipt(rep ToolReply, action string) (ToolReply, error) {
	if rep.IsError {
		return rep, nil
	}
	key := "visible_session_v1"
	if action == "wait-input" {
		key = "visible_interaction_v1"
	}
	if ok, _ := rep.Structured[key].(bool); !ok {
		return ToolReply{}, engine.WithEffect(errors.New("远端不支持现场终端协议，或未返回明确启动回执；没有将普通会话冒充现场会话"), engine.EffectUnknown)
	}
	if action == "wait-input" {
		rep = withLiveIOHint(rep)
	}
	return rep, nil
}

func verifyInteractionReceipt(rep ToolReply) (ToolReply, error) {
	if rep.IsError {
		return rep, nil
	}
	if ok, _ := rep.Structured["visible_interaction_v1"].(bool); !ok {
		return ToolReply{}, engine.WithEffect(errors.New("远端不支持持续交互输出，请升级受控端"), engine.EffectNone)
	}
	return withLiveIOHint(rep), nil
}

func withLiveIOHint(rep ToolReply) ToolReply {
	if rep.Structured == nil {
		return rep
	}
	if armed, ok := rep.Structured["wait_armed"].(bool); ok && !armed {
		return rep
	}
	rep.Structured["io_required"] = true
	lines := strings.Split(rep.Text, "\n")
	kept := lines[:0]
	for _, line := range lines {
		if !strings.HasPrefix(line, "[magterm.interaction] io_required=true") {
			kept = append(kept, line)
		}
	}
	rep.Text = strings.Join(kept, "\n")
	delete(rep.Structured, "resume_io")
	_, id, cursor, hasCursor, _ := parseStatusHeaderAX(rep)
	if id == "" {
		id, _ = rep.Structured["session"].(string)
	}
	if id != "" && hasCursor {
		resume := strings.TrimSuffix(axResumeIO(rep, id, cursor, true), ")") + ",yield_ms=30000)"
		rep.Structured["resume_io"] = resume
		rep.Text += "\n[magterm.interaction] io_required=true resume=" + resume + "; live assistance: continue io using next_cursor; empty/extended-only reads continue the same round; timed_out ends only this round. AI chooses its own wait budget; coordinate with user. No IO = background reception. Explicitly notify before ending the host turn. No automatic host wake."
	} else {
		rep.Text += "\n[magterm.interaction] io_required=true; continue io using next_cursor from the last read (do not reset cursor). AI chooses its own wait budget; coordinate with user. No IO = background reception. Explicitly notify before ending the host turn. No automatic host wake."
	}
	return rep
}

func observeLiveAssistance(s *engine.Store, p engine.Principal, worker, node, tool string, raw json.RawMessage, rep *ToolReply) {
	if rep == nil {
		return
	}
	var request struct {
		ID     string `json:"id"`
		Action string `json:"action"`
	}
	_ = json.Unmarshal(raw, &request)
	if tool == "session" && strings.EqualFold(strings.TrimSpace(request.Action), "close") && request.ID != "" {
		s.ClearLiveIOForTask(node, request.ID)
		return
	}
	if (tool == "io" || tool == "session") && request.ID != "" {
		if st, _ := traceReplyOutcome(tool, *rep); st == "succeeded" || st == "failed" || st == "cancelled" || st == "timed_out" || st == "lost" || st == "ended" {
			s.ClearLiveIOForTask(node, request.ID)
		}
	}
	if worker == "" {
		return
	}
	if enabled, _ := rep.Structured["visible_interaction_v1"].(bool); enabled {
		_, id, _, _, _ := parseStatusHeaderAX(*rep)
		if id == "" {
			id, _ = rep.Structured["session"].(string)
		}
		if active, ok := rep.Structured["wait_armed"].(bool); ok {
			s.ObserveLiveIO(p.Name, worker, node, id, active)
		}
		return
	}
	refs := s.PendingLiveIO(p.Name, worker)
	if len(refs) == 0 {
		return
	}
	if rep.Structured == nil {
		rep.Structured = map[string]any{}
		rep.SyntheticStructured = true
	}
	rep.Structured["live_io_pending"] = refs
	if rep.Native != nil || len(rep.Contents) > 0 {
		return
	}
	for _, ref := range refs {
		rep.Text += fmt.Sprintf("\n[magterm.interaction] io_required=true: live assistance has no pending IO; after this task resume io(node=%q,id=%q,stream=\"interaction\",cursor=last_received_next_cursor,yield_ms=30000), or explicitly hang up.", ref.Node, ref.ID)
	}
}
