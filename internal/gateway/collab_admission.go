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
func isUnboundBootstrapAllowed(tool, action, id string, raw json.RawMessage) bool {
	switch tool {
	case "nodes", "jobs":
		return true
	case "io":
		var v IOArgs
		return json.Unmarshal(raw, &v) == nil && v.ID != "" && v.Stdin == "" && v.StdinBase64 == "" && !v.EOF && isRecoverySignal(v.Signal)
	case "session":
		return action == "list" || (id != "" && (action == "status" || action == "close"))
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
	if s == nil || p.Admin || p.Delegated {
		return collabDispatchPlan{}, nil
	}
	sessKey := engine.CollabSessionFromContext(ctx)
	callMeta := engine.CollabCallMetaFromContext(ctx)
	callStartSeq := s.NextCollabCausalSeq()

	var meta collabDispatchMeta
	if len(raw) != 0 {
		if err := json.Unmarshal(raw, &meta); err != nil {
			return collabDispatchPlan{}, engine.WithEffect(err, engine.EffectNone)
		}
	}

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
	w := s.TouchWorker(p, engine.CollabTouchInput{
		StatelessHTTP:   engine.CollabStatelessHTTP(ctx),
		SessionKey:      sessKey,
		CallMeta:        callMeta,
		ConvHandle:      convHandle,
		TaskID:          taskID,
		Node:            node,
		Cwd:             cwd,
		ExplicitCwd:     explicitCwd,
		FallbackCwd:     fallbackCwd,
		Task:            taskSummary,
		ClearDoneOnWork: isRealWork && strings.TrimSpace(meta.Done) == "",
		Tool:            toolLabel,
		Command:         cmdSummary,
	})
	if w.ID == "" && transportOnly {
		if len(meta.AckIDs) > 0 || meta.ReplyTo != "" || meta.ReplyBody != "" || meta.Done != "" || convHandle != "" {
			return collabDispatchPlan{Worker: w}, engine.WithEffect(errors.New("会话身份未绑定；请携带有效 handle，或新会话先 collab/checkin"), engine.EffectNone)
		}
		if isUnboundBootstrapAllowed(tool, meta.Action, meta.ID, raw) {
			return collabDispatchPlan{Worker: w}, nil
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
