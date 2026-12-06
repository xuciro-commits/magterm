package gateway

import (
	"context"
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"magterm/internal/engine"
)

func TestCollabRegisteredOperationsProjection(t *testing.T) {
	s, _ := openCollabTestEnv(t)
	p := reliabilityClient(t, s, "registry")
	d, ctx := Local(s, p), v2Context("registry")
	if len(collabOperations) != 12 || len(collabHelpEntries()) != 14 {
		t.Fatal("canonical/alias count", len(collabOperations), len(collabHelpEntries()))
	}
	rep, e := discoverCapabilities(context.Background(), s, p, NodesArgs{Action: "describe", Node: "local", Capability: "collab"})
	if e != nil {
		t.Fatal(e)
	}
	names, ok := rep.Structured["operations"].([]string)
	if !ok || len(names) != 12 {
		t.Fatal(rep.Structured)
	}
	for _, op := range collabOperations {
		name := strings.TrimPrefix(op.help.key, "collab.")
		if op.run == nil || op.schema == nil {
			t.Fatal(op.help.key)
		}
		desc, e := discoverCapabilities(context.Background(), s, p, NodesArgs{Action: "describe", Node: "local", Capability: "collab", Operation: name})
		if e != nil {
			t.Fatal(name, e)
		}
		if !reflect.DeepEqual(desc.Structured["input_schema"], op.schema) || desc.Structured["read_only"] != op.readOnly {
			t.Fatal(name, desc.Structured)
		}
		help := reliabilityCall(t, d, ctx, "nodes", map[string]any{"action": "inspect", "id": op.help.key})
		if help.Structured["canonical_id"] != op.help.key || !reflect.DeepEqual(help.Structured["input_schema"], op.schema) {
			t.Fatal(name, help.Structured)
		}
		// Unknown arguments must fail before a registered handler can mutate state.
		raw, _ := json.Marshal(map[string]any{"capability": "collab", "operation": name, "arguments": map[string]any{"UNDECLARED_ARGUMENT": "x"}})
		if _, e = d(ctx, "exec", raw); e == nil || engine.ErrorEffect(e) != engine.EffectNone {
			t.Fatal(name, e)
		}
	}
	for _, alias := range []string{"collab.multito", "collab.broadcast"} {
		help := reliabilityCall(t, d, ctx, "nodes", map[string]any{"action": "inspect", "id": alias})
		if help.Structured["canonical_id"] != "collab.send" {
			t.Fatal(alias, help.Structured)
		}
		if _, ok := collabOperationByName(strings.TrimPrefix(alias, "collab.")); ok {
			t.Fatal("help alias became wire op", alias)
		}
	}
	send, _ := collabOperationByName("send")
	reply, _ := collabOperationByName("reply")
	sendProps := send.schema["properties"].(map[string]any)
	replyProps := reply.schema["properties"].(map[string]any)
	if sendProps["to_workers"] == nil || replyProps["to_workers"] != nil || sendProps["worker"] == nil || sendProps["from"] != nil {
		t.Fatal("wire schema mismatch")
	}
	var count int
	if e = s.DB.QueryRow("SELECT count(*) FROM collab_workers WHERE actor=?", p.Name).Scan(&count); e != nil || count != 0 {
		t.Fatal("invalid args registered worker", count, e)
	}
}

func TestOwnerRegisteredOperationsProjection(t *testing.T) {
	s, _ := openCollabTestEnv(t)
	p := reliabilityClient(t, s, "registry-owner")
	d, ctx := Local(s, p), v2Context("registry-owner")
	if len(ownerOperations) != 5 {
		t.Fatal(len(ownerOperations))
	}
	for _, op := range ownerOperations {
		domain, name, _ := strings.Cut(op.help.key, ".")
		out := map[string]any{}
		if _, e := describeOwnerOperation(domain, name, out); e != nil || !reflect.DeepEqual(out["input_schema"], op.schema) || out["read_only"] != op.readOnly {
			t.Fatal(name, out, e)
		}
		help := reliabilityCall(t, d, ctx, "nodes", map[string]any{"action": "inspect", "id": op.help.key})
		if help.Structured["canonical_id"] != op.help.key || !reflect.DeepEqual(help.Structured["input_schema"], op.schema) {
			t.Fatal(help.Structured)
		}
		raw, _ := json.Marshal(map[string]any{"capability": domain, "operation": name, "arguments": map[string]any{"undeclared": "x"}})
		if _, e := d(ctx, "exec", raw); e == nil || engine.ErrorEffect(e) != engine.EffectNone {
			t.Fatal(name, e)
		}
		for _, alias := range op.aliases {
			got, ok := ownerOperationByName(domain, alias)
			if !ok || got.help.key != op.help.key {
				t.Fatal(domain, alias)
			}
		}
	}
	asks, e := s.PendingHumanAsks("")
	if e != nil || len(asks) != 0 {
		t.Fatal("invalid args created ask", asks, e)
	}
}

func TestCatalogRegisteredOperationsProjection(t *testing.T) {
	s, _ := openCollabTestEnv(t)
	p := reliabilityClient(t, s, "registry-catalog")
	d, ctx := Local(s, p), v2Context("registry-catalog")
	if len(catalogOperations) != 2 {
		t.Fatal(len(catalogOperations))
	}
	for _, op := range catalogOperations {
		help := reliabilityCall(t, d, ctx, "nodes", map[string]any{"action": "inspect", "id": op.help.key})
		if help.Structured["canonical_id"] != op.help.key || !reflect.DeepEqual(help.Structured["input_schema"], op.schema) || help.Structured["read_only"] != true {
			t.Fatal(help.Structured)
		}
	}
	for _, arg := range []string{
		`{"operation":"search","arguments":{"query":"wake","undeclared":"x"}}`,
		`{"operation":"search","arguments":{"query":"wake","action":"inspect"}}`,
		`{"operation":"unknown","arguments":{}}`,
	} {
		raw := json.RawMessage(`{"capability":"catalog",` + arg[1:])
		if _, e := d(ctx, "exec", raw); e == nil || engine.ErrorEffect(e) != engine.EffectNone {
			t.Fatal(string(raw), e)
		}
	}
	var count int
	if e := s.DB.QueryRow("SELECT count(*) FROM collab_workers WHERE actor=?", p.Name).Scan(&count); e != nil || count != 0 {
		t.Fatal(count, e)
	}
}

func TestNodeRegisteredOperationsProjection(t *testing.T) {
	s, _ := openCollabTestEnv(t)
	p := reliabilityClient(t, s, "registry-nodes")
	d, ctx := Local(s, p), v2Context("registry-nodes")
	if len(nodeOperations) != 9 {
		t.Fatal(len(nodeOperations))
	}
	seen := map[string]bool{}
	for _, op := range nodeOperations {
		if seen[op.action] || op.run == nil {
			t.Fatal(op.action)
		}
		seen[op.action] = true
		contract, ok := registeredContractByHelp(op.help.key)
		if !ok || !contract.ReadOnly {
			t.Fatal(op.help.key)
		}
		help := reliabilityCall(t, d, ctx, "nodes", map[string]any{"action": "inspect", "id": op.help.key})
		if help.Structured["canonical_id"] != op.help.key || !reflect.DeepEqual(help.Structured["input_schema"], contract.Schema) {
			t.Fatal(help.Structured)
		}
	}
	for _, action := range []string{"skills/unknown", "mcp/unknown"} {
		raw, _ := json.Marshal(NodesArgs{Action: action})
		if _, e := d(ctx, "nodes", raw); e == nil {
			t.Fatal(action)
		}
	}
}

func TestSessionFeedbackRegisteredOperations(t *testing.T) {
	s, _ := openCollabTestEnv(t)
	p := reliabilityClient(t, s, "registry-session")
	d, ctx := Local(s, p), v2Context("registry-session")
	if len(sessionOperations) != 7 {
		t.Fatal(len(sessionOperations))
	}
	for _, op := range sessionOperations {
		contract, ok := registeredContractByHelp(op.help.key)
		if !ok || op.run == nil || contract.ReadOnly != op.readOnly || contract.Route != "session:"+op.action {
			t.Fatal(op.help.key)
		}
		help := reliabilityCall(t, d, ctx, "nodes", map[string]any{"action": "inspect", "id": op.help.key})
		if !reflect.DeepEqual(help.Structured["input_schema"], contract.Schema) || help.Structured["canonical_id"] != contract.Key {
			t.Fatal(help.Structured)
		}
	}
	feedback := reliabilityCall(t, d, ctx, "nodes", map[string]any{"action": "inspect", "id": "feedback.submit"})
	if !reflect.DeepEqual(feedback.Structured["input_schema"], feedbackContract().Schema) || feedback.Structured["read_only"] != false {
		t.Fatal(feedback.Structured)
	}
	raw := json.RawMessage(`{"capability":"feedback","operation":"submit","arguments":{"body":"test","undeclared":true}}`)
	if _, e := d(ctx, "exec", raw); e == nil || engine.ErrorEffect(e) != engine.EffectNone {
		t.Fatal(e)
	}
	list, e := s.ListAXObservations(engine.Admin, engine.AXQueryFilter{})
	if e != nil || len(list.Items) != 0 {
		t.Fatal("invalid feedback captured", e, list)
	}
	keys := map[string]bool{}
	for _, c := range registeredContracts() {
		if keys[c.Key] || c.Schema == nil || c.Route == "" {
			t.Fatal(c)
		}
		keys[c.Key] = true
		if _, ok := helpIndex()[c.Key]; !ok {
			t.Fatal("registered operation missing help", c.Key)
		}
	}
}

func TestPrimitiveOperationRegistryComplete(t *testing.T) {
	aliases := map[string]string{"process.argv": "process.exec", "process.background": "process.exec", "update.diagnostics": "process.exec", "job.input": "job.resume", "job.signal": "job.resume", "job.eof": "job.resume", "collab.multito": "collab.send", "collab.broadcast": "collab.send"}
	keys := map[string]bool{}
	for _, op := range registeredContracts() {
		if keys[op.Key] {
			t.Fatal("duplicate", op.Key)
		}
		keys[op.Key] = true
	}
	if len(keys) != 53 || len(catalogHelp) != 61 {
		t.Fatal("canonical/help counts", len(keys), len(catalogHelp))
	}
	for _, h := range catalogHelp {
		op, ok := registeredContractByHelp(h.key)
		if !ok {
			t.Fatal("orphan help", h.key)
		}
		want := h.key
		if alias, ok := aliases[h.key]; ok {
			want = alias
		}
		if op.Key != want {
			t.Fatal(h.key, op.Key, want)
		}
	}
	if statusOperation.contract.ReadOnly != true || ioOperation.contract.ReadOnly != false || processOperation.contract.ReadOnly != false {
		t.Fatal("combined effect misclassified")
	}
}
