package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"magterm/internal/engine"
)

// RecordReceiptInlineBodyBytes bounds write-operation receipts so large issue
// or memo bodies are not echoed twice (in Text JSON + Structured["result"]),
// while short notes remain inline and memo/get + issue/get stay 100% lossless.
const RecordReceiptInlineBodyBytes = 256

// Record operations share one wire contract. The registry determines whether
// an operation is read-only; aliases only normalize arguments, never admission.
type recordEnvelope struct {
	Capability string          `json:"capability"`
	Operation  string          `json:"operation"`
	Handle     string          `json:"handle,omitempty"`
	RequestID  string          `json:"request_id,omitempty"`
	Arguments  json.RawMessage `json:"arguments"`
}

func requiresExplicitIdentity(ctx context.Context) bool {
	return engine.CollabStatelessHTTP(ctx) || engine.NamedLocalTransport(engine.CollabSessionFromContext(ctx))
}

func operationHandle(outer string, args map[string]any) (string, error) {
	outer = strings.TrimSpace(outer)
	if v, exists := args["handle"]; exists {
		inner, ok := v.(string)
		if !ok || (outer != "" && outer != strings.TrimSpace(inner)) {
			return "", engine.WithEffect(errors.New("conflicting or invalid handle"), engine.EffectNone)
		}
		return strings.TrimSpace(inner), nil
	}
	return outer, nil
}

func (c memoCall) identity() engine.CollabReadOnlyIdentityInput {
	return engine.CollabReadOnlyIdentityInput{
		SessionKey: engine.CollabSessionFromContext(c.ctx),
		CallMeta:   engine.CollabCallMetaFromContext(c.ctx),
		ConvHandle: c.handle,
	}
}
func (c memoCall) resolveRequestID(inner string) (string, error) {
	if c.requestID == "" {
		return inner, nil
	}
	if inner != "" && inner != c.requestID {
		return "", engine.WithEffect(errors.New("conflicting request_id"), engine.EffectNone)
	}
	return c.requestID, nil
}

// Identity admission is not a mail delivery operation. No auto-ack, reply,
// piggyback, or task adoption belongs here. Native identities may be registered
// by the established resolver; stateless transports must present a handle.
func (c memoCall) admitWrite(key string) error {
	if c.principal.Admin || c.principal.Delegated || !requiresExplicitIdentity(c.ctx) {
		return nil
	}
	in := c.identity()
	w := c.store.TouchWorker(c.principal, engine.CollabTouchInput{
		SessionKey: in.SessionKey, CallMeta: in.CallMeta, ConvHandle: in.ConvHandle,
		StatelessHTTP: engine.CollabStatelessHTTP(c.ctx), Node: "local", Tool: key,
	})
	if w.ID == "" {
		return engine.WithEffect(errors.New(localIdentityHint), engine.EffectNone)
	}
	return nil
}

func compactMemoWriteReceipt(m engine.Memo) engine.Memo {
	if len(m.Body) > RecordReceiptInlineBodyBytes {
		m.BodyBytes = len(m.Body)
		m.Body = ""
		m.BodyOmitted = true
	}
	return m
}

func summarizeRecordWriteText(projected any) string {
	formatMemo := func(m engine.Memo, reused *bool) string {
		parts := []string{"id=" + m.ID}
		if m.Seq > 0 {
			parts = append(parts, fmt.Sprintf("seq=%d", m.Seq))
		}
		if m.Status != "" {
			parts = append(parts, "status="+m.Status)
		}
		if reused != nil {
			parts = append(parts, fmt.Sprintf("reused=%t", *reused))
		}
		if m.BodyOmitted {
			parts = append(parts, fmt.Sprintf("body_bytes=%d", m.BodyBytes))
		}
		return strings.Join(parts, " ")
	}
	switch v := projected.(type) {
	case engine.Memo:
		return formatMemo(v, nil)
	case map[string]any:
		var reusedPtr *bool
		if r, ok := v["reused"].(bool); ok {
			reusedPtr = &r
		}
		for _, k := range []string{"issue", "memo"} {
			if m, ok := v[k].(engine.Memo); ok {
				return formatMemo(m, reusedPtr)
			}
		}
		b, err := json.Marshal(v)
		if err == nil && len(b) <= 320 {
			return string(b)
		}
	}
	return ""
}

func compactRecordWriteValue(readOnly bool, value any) any {
	if readOnly || value == nil {
		return value
	}
	switch v := value.(type) {
	case engine.Memo:
		return compactMemoWriteReceipt(v)
	case map[string]any:
		out := make(map[string]any, len(v))
		for k, item := range v {
			if m, ok := item.(engine.Memo); ok {
				out[k] = compactMemoWriteReceipt(m)
			} else {
				out[k] = item
			}
		}
		return out
	default:
		return value
	}
}

func (v *recordEnvelope) normalize() error {
	if len(v.Arguments) == 0 {
		v.Arguments = json.RawMessage("{}")
	}
	if strings.TrimSpace(string(v.Arguments)) == "null" {
		return errors.New("arguments must be an object")
	}
	if v.Capability != "issue" {
		return nil
	}
	v.Operation = strings.ToLower(strings.TrimSpace(v.Operation))
	var action string
	switch v.Operation {
	case "claim", "unclaim", "assign", "review", "link", "unlink", "comment", "edit", "ready", "close", "reopen", "released":
		action = v.Operation
	}
	if action == "" && v.Operation != "update" {
		return nil
	}
	var args map[string]json.RawMessage
	if err := json.Unmarshal(v.Arguments, &args); err != nil {
		return err
	}
	if action != "" {
		v.Operation = "update"
		if raw, exists := args["action"]; exists {
			var existing string
			if err := json.Unmarshal(raw, &existing); err != nil {
				return err
			}
			if strings.TrimSpace(existing) != "" && existing != action {
				return errors.New("conflicting action argument")
			}
		}
		args["action"], _ = json.Marshal(action)
	}
	var act, comment, body string
	_ = json.Unmarshal(args["action"], &act)
	if act == "comment" {
		if raw, exists := args["comment"]; exists {
			if err := json.Unmarshal(raw, &comment); err != nil {
				return err
			}
		}
		if raw, exists := args["body"]; exists {
			if err := json.Unmarshal(raw, &body); err != nil {
				return err
			}
		}
		if strings.TrimSpace(comment) == "" && strings.TrimSpace(body) != "" {
			args["comment"] = args["body"]
			delete(args, "body")
		}
	}
	raw, err := json.Marshal(args)
	if err != nil {
		return err
	}
	v.Arguments = raw
	return nil
}

func recordDispatch(ctx context.Context, s *engine.Store, p engine.Principal, tool string, raw json.RawMessage) (bool, ToolReply, error) {
	if tool != "exec" {
		return false, ToolReply{}, nil
	}
	var head struct {
		Capability string `json:"capability"`
	}
	if json.Unmarshal(raw, &head) != nil || (head.Capability != "issue" && head.Capability != "memo") {
		return false, ToolReply{}, nil
	}
	bad := func(e error) (bool, ToolReply, error) {
		return true, ToolReply{}, engine.WithEffect(e, engine.EffectNone)
	}
	var v recordEnvelope
	if e := decodeBytes(raw, &v); e != nil {
		return bad(e)
	}
	requested := v.Operation
	if e := v.normalize(); e != nil {
		return bad(e)
	}
	key := v.Capability + "." + v.Operation
	var op memoOperation
	var ok bool
	if v.Capability == "issue" {
		op, ok = issueOperationByKey(key)
	} else {
		op, ok = memoOperationByKey(key)
	}
	if !ok {
		return bad(errors.New("unknown " + v.Capability + " operation"))
	}
	if v.RequestID != "" && key != "memo.add" && key != "issue.create" && key != "issue.report" {
		return bad(errors.New("request_id supported by add/create/report only"))
	}
	c := memoCall{ctx, s, p, v.Handle, v.RequestID}
	value, err := op.run(c, v.Arguments)
	if err != nil {
		return true, ToolReply{}, err
	}
	projected := compactRecordWriteValue(op.readOnly, value)
	textLine := "state=ok op=" + v.Capability + "/" + requested
	if !op.readOnly {
		if summary := summarizeRecordWriteText(projected); summary != "" {
			textLine += " " + summary
		}
	} else {
		b, err := json.Marshal(projected)
		if err != nil {
			return true, ToolReply{}, err
		}
		textLine += "\n" + string(b)
	}
	rep := ToolReply{Text: textLine, Structured: map[string]any{"result": projected}}
	if op.readOnly {
		rep.Effect = engine.EffectNone
	}
	return true, rep, nil
}
