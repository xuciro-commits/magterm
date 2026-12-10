package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"magterm/internal/engine"
)

func TestUnknownFieldRejectionCarriesRecoveryHint(t *testing.T) {
	s, err := engine.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	SetOSIdleEnabledForTest(s, false)
	if _, err := s.AddWorkspace(engine.Admin, engine.Workspace{Name: "ws", Root: t.TempDir()}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.NewClient(engine.Admin, "agent", "ws"); err != nil {
		t.Fatal(err)
	}
	agent := engine.Principal{Name: "agent", Workspace: "ws", Grants: engine.ClientGrants{AllowedNodes: []string{"local"}}}

	cases := []struct{ name, raw, want string }{
		{"task", `{"capability":"issue","operation":"list","arguments":{},"task":"x"}`, `operation="checkin"`},
		{"done", `{"capability":"issue","operation":"list","arguments":{},"done":"x"}`, `exec(done=`},
		{"friction", `{"capability":"memo","operation":"list","arguments":{},"friction":"x"}`, `operation="report"`},
		{"list node", `{"capability":"issue","operation":"list","arguments":{},"node":"local"}`, `字段 "node" 请放在 issue.list 的 arguments 中`},
		{"list state", `{"capability":"issue","operation":"list","arguments":{"state":"open"}}`, "issue.list 使用 arguments.status"},
		{"report cwd", `{"capability":"issue","operation":"report","arguments":{"body":"x"},"cwd":"/somewhere"}`, `请省略字段 "cwd"`},
		{"issue ack", `{"capability":"issue","operation":"get","arguments":{"id":"1"},"ack_ids":["cm_01"]}`, `operation="ack",arguments={"message_ids":`},
		{"comment alias", `{"capability":"issue","operation":"comment","arguments":{"id":"1","content":"x"}}`, `arguments={"id":"issue.update"}`},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			_, err := Local(s, agent)(context.Background(), "exec", json.RawMessage(c.raw))
			if err == nil {
				t.Fatal("strict envelope must reject the extra field")
			}
			msg := err.Error()
			if !strings.Contains(msg, "[ax.help]") || !strings.Contains(msg, c.want) {
				t.Fatalf("rejection lacks recovery hint %q:\n%s", c.want, msg)
			}
			if engine.ErrorEffect(err) != engine.EffectNone {
				t.Fatalf("effect must stay none, got %q", engine.ErrorEffect(err))
			}
		})
	}
}

func TestUnknownFieldHintDoesNotInventEnvelopeForOtherCapabilities(t *testing.T) {
	orig := engine.WithEffect(errors.New(`json: unknown field "x"`), engine.EffectNone)
	got := AnnotateAXDispatchError("exec", json.RawMessage(`{"capability":"cua-driver","operation":"run","x":1}`), orig)
	if !strings.Contains(got.Error(), "[ax.help]") {
		t.Fatalf("expected recovery hint, got %v", got)
	}
	if strings.Contains(got.Error(), "顶层只接受") {
		t.Fatalf("must not assert an envelope field list for a capability whose envelope was not verified: %v", got)
	}
	if engine.ErrorEffect(got) != engine.EffectNone {
		t.Fatalf("effect lost: %q", engine.ErrorEffect(got))
	}
}
