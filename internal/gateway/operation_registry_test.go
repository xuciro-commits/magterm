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
