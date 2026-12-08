package gateway

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"magterm/internal/engine"
)

// #44 / AX-F0018/0019: a rejected top-level field on a non-issue capability
// call must name the two mutually exclusive exec shapes without inventing a
// field whitelist for capabilities whose envelope was not verified.
func TestUnknownFieldHintExplainsExecShapesForOtherCapabilities(t *testing.T) {
	orig := engine.WithEffect(errors.New(`json: unknown field "task"`), engine.EffectNone)
	raw := json.RawMessage(`{"capability":"cua-driver","operation":"run","task":"x"}`)
	got := AnnotateAXDispatchError("exec", raw, orig)
	msg := got.Error()
	for _, want := range []string{"[ax.help]", "command/argv", "capability+operation", "arguments", "collab/checkin"} {
		if !strings.Contains(msg, want) {
			t.Fatalf("hint lacks %q:\n%s", want, msg)
		}
	}
	if strings.Contains(msg, "顶层只接受") {
		t.Fatalf("must not assert a field whitelist for an unverified envelope:\n%s", msg)
	}
	if engine.ErrorEffect(got) != engine.EffectNone {
		t.Fatalf("effect lost: %q", engine.ErrorEffect(got))
	}
}

func TestUnknownFieldHintOmitsShapeAdviceWithoutCapability(t *testing.T) {
	orig := engine.WithEffect(errors.New(`json: unknown field "x"`), engine.EffectNone)
	got := AnnotateAXDispatchError("exec", json.RawMessage(`{"command":"ls","x":1}`), orig)
	if strings.Contains(got.Error(), "capability+operation") {
		t.Fatalf("shape advice must only appear on capability calls:\n%s", got)
	}
}
