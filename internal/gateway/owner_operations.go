package gateway

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	"magterm/internal/engine"
	"magterm/internal/mcp"
)

type humanOperationArgs struct {
	Prompt     string   `json:"prompt,omitempty" jsonschema:"Question shown to owner"`
	Text       string   `json:"text,omitempty" jsonschema:"Legacy alias for prompt"`
	Choices    []string `json:"choices,omitempty"`
	AllowInput *bool    `json:"allow_input,omitempty"`
	TTLS       int      `json:"ttl_s,omitempty"`
	RequestID  string   `json:"request_id,omitempty"`
}
type glassOperationArgs struct {
	Prompt    string `json:"prompt,omitempty"`
	Anywhere  *bool  `json:"anywhere,omitempty"`
	ViewOnly  bool   `json:"view_only,omitempty"`
	Duration  string `json:"duration,omitempty"`
	TTLS      int    `json:"ttl_s,omitempty"`
	RequestID string `json:"request_id,omitempty"`
}
type ownerOperation struct {
	help     operationSpec
	schema   map[string]any
	readOnly bool
	aliases  []string
	run      func(context.Context, *engine.Store, engine.Principal, string, ExecArgs) (ToolReply, error)
}

func defineOwnerOperation[A any](help operationSpec, readOnly bool, handler func(context.Context, *engine.Store, engine.Principal, string, ExecArgs, A) (ToolReply, error), aliases ...string) ownerOperation {
	return ownerOperation{help: help, schema: mcp.InputSchemaFor[A](), readOnly: readOnly, aliases: aliases, run: func(ctx context.Context, s *engine.Store, p engine.Principal, node string, v ExecArgs) (ToolReply, error) {
		raw, err := json.Marshal(v.Arguments)
		if err != nil {
			return ToolReply{}, engine.WithEffect(err, engine.EffectNone)
		}
		var a A
		if err = decodeBytes(raw, &a); err != nil {
			return ToolReply{}, engine.WithEffect(fmt.Errorf("invalid %s arguments: %w", help.key, err), engine.EffectNone)
		}
		return handler(ctx, s, p, node, v, a)
	}}
}

var ownerOperations []ownerOperation

func buildOwnerOperations() []ownerOperation {
	return []ownerOperation{
		defineOwnerOperation(operationSpec{"human.ask", "Ask owner / 向主人提问", "human ask owner question 人工 提问", `exec(capability="human",operation="ask",arguments={"prompt":"..."})`}, false, runHumanAsk, "", "help", "request_help"),
		defineOwnerOperation(operationSpec{"human.confirm", "Request confirmation / 请求确认", "human confirm owner 人工 确认", `exec(capability="human",operation="confirm",arguments={"prompt":"..."})`}, false, runHumanAsk),
		defineOwnerOperation(operationSpec{"human.handoff", "Hand off to owner / 人工接管", "human handoff owner 人工 接管", `exec(capability="human",operation="handoff",arguments={"prompt":"..."})`}, false, runHumanAsk),

		defineOwnerOperation(operationSpec{"glass.status", "Inspect takeover availability / 查询接管状态", "glass status 远程 接管 状态", `exec(capability="glass",operation="status")`}, true, runGlassStatus),
		defineOwnerOperation(operationSpec{"glass.request_takeover", "Request visual takeover / 请求画面接管", "glass takeover handoff 远程 画面 接管 扫码", `exec(capability="glass",operation="request_takeover",arguments={"prompt":"...","duration":"30m"}) — owner-only private link.`}, false, runGlassTakeover, "handoff"),
	}
}

func ownerOperationByName(capability, name string) (ownerOperation, bool) {
	name = strings.ToLower(strings.TrimSpace(name))
	for _, op := range ownerOperations {
		domain, canonical, _ := strings.Cut(op.help.key, ".")
		if domain == capability && (name == canonical || slices.Contains(op.aliases, name)) {
			return op, true
		}
	}
	return ownerOperation{}, false
}
func runOwnerOperation(ctx context.Context, s *engine.Store, p engine.Principal, node string, v ExecArgs) (ToolReply, error) {
	op, ok := ownerOperationByName(v.Capability, v.Operation)
	if !ok {
		return ToolReply{}, engine.WithEffect(fmt.Errorf("unknown %s operation %q", v.Capability, v.Operation), engine.EffectNone)
	}
	_, v.Operation, _ = strings.Cut(op.help.key, ".")
	return op.run(ctx, s, p, node, v)
}
func ownerHelpEntries() []operationSpec {
	out := make([]operationSpec, 0, len(ownerOperations))
	for _, op := range ownerOperations {
		out = append(out, op.help)
	}
	return out
}
func ownerContracts() []operationContract {
	out := make([]operationContract, 0, len(ownerOperations))
	for _, op := range ownerOperations {
		out = append(out, operationContract{Key: op.help.key, ReadOnly: op.readOnly, Schema: op.schema, Aliases: op.aliases, Route: "exec"})
	}
	return out
}
func ownerContractByHelp(key string) (operationContract, bool) {
	for _, op := range ownerContracts() {
		if op.Key == key {
			return op, true
		}
	}
	return operationContract{}, false
}
func describeOwnerOperation(domain, name string, out map[string]any) (string, error) {
	var names, examples []string
	for _, op := range ownerOperations {
		d, n, _ := strings.Cut(op.help.key, ".")
		if d == domain {
			names = append(names, n)
			examples = append(examples, op.help.example)
		}
	}
	out["operations"] = names
	if name == "" {
		return strings.Join(examples, "\n"), nil
	}
	op, ok := ownerOperationByName(domain, name)
	if !ok {
		return "", engine.WithEffect(fmt.Errorf("unknown %s operation %q", domain, name), engine.EffectNone)
	}
	out["input_schema"] = op.schema
	out["broker_schema"] = op.schema
	out["read_only"] = op.readOnly
	out["canonical_id"] = op.help.key
	return op.help.example, nil
}
