package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"magterm/internal/engine"
)

// collabDispatchPlan separates pre-dispatch conversation admission from
// post-dispatch piggyback envelope projection.
type collabDispatchPlan struct {
	Worker         engine.CollabWorker
	AllowPiggyback bool
	IncludeRadar   bool
	ReplyBanner    string
}

// parsedPrimitiveArgs decodes an ordinary MCP primitive payload once at
// gateway ingress so admission, validation, and execution share one struct.
type parsedPrimitiveArgs struct {
	Tool    string
	HasBody bool
	Exec    ExecArgs
	Session SessionArgs
	IO      IOArgs
	Jobs    JobsArgs
	Nodes   NodesArgs
	Err     error
}

func parsePrimitiveArgsOnce(tool string, raw json.RawMessage) parsedPrimitiveArgs {
	out := parsedPrimitiveArgs{Tool: tool, HasBody: len(raw) > 0}
	if len(raw) == 0 {
		if tool == "exec" || tool == "io" {
			out.Err = json.Unmarshal(raw, &struct{}{})
		}
		return out
	}
	switch tool {
	case "exec":
		out.Err = json.Unmarshal(raw, &out.Exec)
	case "session":
		out.Err = json.Unmarshal(raw, &out.Session)
	case "io":
		out.Err = json.Unmarshal(raw, &out.IO)
	case "jobs":
		out.Err = json.Unmarshal(raw, &out.Jobs)
	case "nodes":
		out.Err = json.Unmarshal(raw, &out.Nodes)
	default:
		var sink map[string]any
		out.Err = json.Unmarshal(raw, &sink)
	}
	return out
}

func (a parsedPrimitiveArgs) toDispatchMeta() collabDispatchMeta {
	switch a.Tool {
	case "exec":
		return collabDispatchMeta{
			Handle:     a.Exec.Handle,
			Task:       a.Exec.Task,
			Done:       a.Exec.Done,
			ReplyTo:    a.Exec.ReplyTo,
			ReplyBody:  a.Exec.ReplyBody,
			RequestID:  a.Exec.RequestID,
			AckIDs:     a.Exec.AckIDs,
			Capability: a.Exec.Capability,
			Operation:  a.Exec.Operation,
			Arguments:  a.Exec.Arguments,
			Cwd:        a.Exec.Cwd,
			Command:    a.Exec.Command,
			Argv:       a.Exec.Argv,
			Encoding:   a.Exec.Encoding,
		}
	case "session":
		return collabDispatchMeta{
			Handle:    a.Session.Handle,
			Task:      a.Session.Task,
			Done:      a.Session.Done,
			ReplyTo:   a.Session.ReplyTo,
			ReplyBody: a.Session.ReplyBody,
			RequestID: a.Session.RequestID,
			AckIDs:    a.Session.AckIDs,
			Cwd:       a.Session.Cwd,
			ID:        a.Session.ID,
			Action:    a.Session.Action,
			Command:   a.Session.Command,
		}
	case "io":
		return collabDispatchMeta{
			Handle:    a.IO.Handle,
			ReplyTo:   a.IO.ReplyTo,
			ReplyBody: a.IO.ReplyBody,
			AckIDs:    a.IO.AckIDs,
			ID:        a.IO.ID,
			Encoding:  a.IO.Encoding,
		}
	case "jobs":
		return collabDispatchMeta{
			Handle: a.Jobs.Handle,
			AckIDs: a.Jobs.AckIDs,
		}
	case "nodes":
		return collabDispatchMeta{
			Handle:     a.Nodes.Handle,
			AckIDs:     a.Nodes.AckIDs,
			ID:         a.Nodes.ID,
			Action:     a.Nodes.Action,
			Capability: a.Nodes.Capability,
			Operation:  a.Nodes.Operation,
		}
	default:
		return collabDispatchMeta{}
	}
}

// isRecoverySignal preserves the ability to inspect or stop legacy tasks
// without minting a synthetic conversation worker.
func isRecoverySignal(v string) bool {
	switch strings.ToUpper(strings.TrimSpace(v)) {
	case "", "CANCEL", "TERM", "KILL", "SIGTERM", "SIGKILL", "INT", "SIGINT":
		return true
	default:
		return false
	}
}

// isUnboundBootstrapAllowed defines the exact read-only bootstrap and legacy
// task recovery operations allowed on stateless/named-local transports before
// explicit conversation enrollment.
func isUnboundBootstrapAllowed(parsed parsedPrimitiveArgs) bool {
	switch parsed.Tool {
	case "nodes", "jobs":
		return true
	case "io":
		v := parsed.IO
		return parsed.Err == nil && v.ID != "" && v.Stdin == "" && v.StdinBase64 == "" && !v.EOF && isRecoverySignal(v.Signal)
	case "session":
		return parsed.Session.Action == "list" || (parsed.Session.ID != "" && (parsed.Session.Action == "status" || parsed.Session.Action == "close"))
	default:
		return false
	}
}

type collabDispatchMeta struct {
	Handle     string         `json:"handle"`
	Task       string         `json:"task"`
	Done       string         `json:"done"`
	ReplyTo    string         `json:"reply_to"`
	ReplyBody  string         `json:"reply_body"`
	RequestID  string         `json:"request_id"`
	AckIDs     []string       `json:"ack_ids"`
	Capability string         `json:"capability"`
	Operation  string         `json:"operation"`
	Arguments  map[string]any `json:"arguments"`
	Cwd        string         `json:"cwd"`
	ID         string         `json:"id"`
	Action     string         `json:"action"`
	Command    string         `json:"command"`
	Argv       []string       `json:"argv"`
	Encoding   string         `json:"encoding"`
}

func prepareDispatchCollab(ctx context.Context, s *engine.Store, p engine.Principal, node, tool string, raw json.RawMessage) (collabDispatchPlan, error) {
	return prepareDispatchCollabParsed(ctx, s, p, node, parsePrimitiveArgsOnce(tool, raw))
}

func prepareDispatchCollabParsed(ctx context.Context, s *engine.Store, p engine.Principal, node string, parsed parsedPrimitiveArgs) (collabDispatchPlan, error) {
	if s == nil || p.Admin || p.Delegated {
		return collabDispatchPlan{}, nil
	}
	if parsed.HasBody && parsed.Err != nil {
		return collabDispatchPlan{}, engine.WithEffect(parsed.Err, engine.EffectNone)
	}
	sessKey := engine.CollabSessionFromContext(ctx)
	callMeta := engine.CollabCallMetaFromContext(ctx)
	callStartSeq := s.NextCollabCausalSeq()

	meta := parsed.toDispatchMeta()
	tool := parsed.Tool
	capName := strings.TrimSpace(meta.Capability)
	opName := strings.TrimSpace(meta.Operation)
	enc := strings.ToLower(strings.TrimSpace(meta.Encoding))

	if tool == "exec" && capName == "collab" {
		return collabDispatchPlan{}, nil
	}

	explicitCwd := strings.TrimSpace(meta.Cwd) != ""
	cwd := strings.TrimSpace(meta.Cwd)
	if cwd == "" && meta.ID != "" && !engine.IsRPCTask(meta.ID) {
		if j, err := s.Job(p, meta.ID); err == nil && j.Cwd != "" {
			cwd = j.Cwd
			explicitCwd = true
		}
	}
	fallbackCwd := ""
	if cwd == "" && isLocalNode(node) && p.Workspace != "" {
		if w, err := s.Workspace(p, p.Workspace); err == nil && w.Root != "" {
			fallbackCwd = w.Root
		}
	}

	cmdSummary := strings.TrimSpace(meta.Command)
	if cmdSummary == "" && len(meta.Argv) > 0 {
		cmdSummary = strings.Join(meta.Argv, " ")
	}
	if cmdSummary == "" && capName != "" {
		cmdSummary = capName
		if opName != "" {
			cmdSummary += "/" + opName
		}
	}

	toolLabel := tool
	if tool == "session" && meta.Action != "" {
		toolLabel = "session/" + meta.Action
	} else if tool == "exec" && capName != "" {
		toolLabel = "exec/" + capName
	}

	convHandle := strings.TrimSpace(meta.Handle)
	if capName == "catalog" {
		var err error
		convHandle, err = operationHandle(meta.Handle, meta.Arguments)
		if err != nil {
			return collabDispatchPlan{}, err
		}
	}
	taskSummary := strings.TrimSpace(meta.Task)
	if taskSummary == "" && meta.Arguments != nil {
		taskSummary, _ = meta.Arguments["task"].(string)
	}
	isRealWork := (tool == "exec" && capName == "" && (strings.TrimSpace(meta.Command) != "" || len(meta.Argv) > 0)) ||
		(tool == "session" && (meta.Action == "exec" || (meta.Action == "open" && strings.TrimSpace(meta.Command) != "")))

	transportOnly := requiresExplicitIdentity(ctx)
	taskID := meta.ID
	if transportOnly {
		taskID = ""
	}
	streamableHTTP := engine.CollabStreamableHTTP(ctx)
	readOnlyDiscovery := streamableHTTP && (isUnboundBootstrapAllowed(parsed) || (tool == "exec" && capName == "catalog"))
	w := s.TouchWorker(p, engine.CollabTouchInput{
		StatelessHTTP:     engine.CollabStatelessHTTP(ctx),
		StreamableHTTP:    streamableHTTP,
		ReadOnlyDiscovery: readOnlyDiscovery,
		SessionKey:        sessKey,
		CallMeta:          callMeta,
		ConvHandle:        convHandle,
		TaskID:            taskID,
		Node:              node,
		Cwd:               cwd,
		ExplicitCwd:       explicitCwd,
		FallbackCwd:       fallbackCwd,
		Task:              taskSummary,
		ClearDoneOnWork:   isRealWork && strings.TrimSpace(meta.Done) == "",
		Tool:              toolLabel,
		Command:           cmdSummary,
	})
	if w.ID == "" && (transportOnly || streamableHTTP) {
		if len(meta.AckIDs) > 0 || meta.ReplyTo != "" || meta.ReplyBody != "" || meta.Done != "" || convHandle != "" {
			return collabDispatchPlan{Worker: w}, engine.WithEffect(errors.New("会话身份未绑定；请携带有效 handle，或新会话先 collab/checkin"), engine.EffectNone)
		}
		if readOnlyDiscovery || isUnboundBootstrapAllowed(parsed) {
			return collabDispatchPlan{Worker: w}, nil
		}
		if streamableHTTP && !transportOnly {
			return collabDispatchPlan{Worker: w}, engine.WithEffect(errors.New(streamableRotatedIdentityHint), engine.EffectNone)
		}
		return collabDispatchPlan{Worker: w}, engine.WithEffect(errors.New(localIdentityHint), engine.EffectNone)
	}
	s.AutoAckPriorDelivered(w, callStartSeq)

	var replyBanner string
	if len(meta.AckIDs) > 0 {
		if ids, err := s.AcknowledgeCollabMessages(w, meta.AckIDs); err != nil {
			replyBanner = "[magterm.control] ack=failed; use collab/ack with IDs received by THIS conversation"
		} else {
			replyBanner = fmt.Sprintf("[magterm.control] ack=ok count=%d", len(ids))
		}
	}
	if strings.TrimSpace(meta.ReplyTo) != "" || strings.TrimSpace(meta.ReplyBody) != "" {
		if strings.TrimSpace(meta.ReplyTo) == "" || strings.TrimSpace(meta.ReplyBody) == "" {
			return collabDispatchPlan{Worker: w}, engine.WithEffect(errors.New("顺风回复需同时提供 reply_to（原消息 ID）与 reply_body（回复内容）"), engine.EffectNone)
		}
		sentMsg, dState, sErr := s.SendCollabMessage(p, "", engine.CollabSendSpec{
			FromWorker: w.ID,
			RequestID:  meta.RequestID,
			ReplyTo:    strings.TrimSpace(meta.ReplyTo),
			Kind:       "reply",
			Body:       meta.ReplyBody,
		})
		if sErr != nil {
			return collabDispatchPlan{Worker: w}, sErr
		}
		toStr := sentMsg.ToWorker
		if toStr == "" {
			toStr = sentMsg.ToActor
		}
		if replyBanner != "" {
			replyBanner += "\n"
		}
		replyBanner += fmt.Sprintf("[magterm.reply id=%s reply_to=%s to=%s delivery=%s thread=%s]", sentMsg.ID, sentMsg.ReplyToID, toStr, dState, sentMsg.ThreadID)
	}

	isTextEncoding := (enc == "" || enc == "utf8") && !typedEncoding(enc)
	attachIdentity := isTextEncoding && !(tool == "nodes" && strings.HasPrefix(meta.Action, "skills/"))
	includeRadar := isTextEncoding && (tool == "exec" || tool == "session") && capName == ""
	return collabDispatchPlan{
		Worker:         w,
		AllowPiggyback: attachIdentity,
		IncludeRadar:   includeRadar,
		ReplyBanner:    replyBanner,
	}, nil
}
