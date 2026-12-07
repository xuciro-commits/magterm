package gateway

import (
	"testing"

	"magterm/internal/engine"
)

func TestPostRegisterGateCheckClosesRegistrationRace(t *testing.T) {
	s, err := engine.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	SetOSIdleEnabledForTest(s, false)

	agent := engine.Principal{Name: "agent", Workspace: "ws"}
	if err := postRegisterGateCheck(s, agent); err != nil {
		t.Fatalf("running gate must not reject: %v", err)
	}
	if _, err := ControlHumanGate(s, "stop"); err != nil {
		t.Fatal(err)
	}
	err = postRegisterGateCheck(s, agent)
	if err == nil {
		t.Fatal("stopped gate must reject a dispatch that registered after the first check")
	}
	if engine.ErrorEffect(err) != engine.EffectNone {
		t.Fatalf("rejection must be effect=none, got %q", engine.ErrorEffect(err))
	}
	if err := postRegisterGateCheck(s, engine.Admin); err != nil {
		t.Fatalf("owner must not be blocked by the gate: %v", err)
	}
}
