package engine

import (
	"context"
	"path/filepath"
	"testing"
)

func TestExecutionEffectOrthogonalToLifecycle(t *testing.T) {
	s, e := Open(t.TempDir())
	if e != nil {
		t.Fatal(e)
	}
	defer s.Close()
	if _, e = s.AddWorkspace(Admin, Workspace{Name: "effects", Root: t.TempDir()}); e != nil {
		t.Fatal(e)
	}
	ctx := context.Background()
	for _, tc := range []struct {
		name   string
		spec   Spec
		state  string
		effect Effect
	}{
		{"missing program", Spec{Argv: []string{filepath.Join(t.TempDir(), "not-present")}}, "failed", EffectNone},
		{"nonzero after launch", Spec{Command: "exit 7"}, "failed", EffectUnknown},
		{"success", Spec{Command: "exit 0"}, "succeeded", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tc.spec.Workspace = "effects"
			j, e := s.Start(Admin, tc.spec)
			if e != nil {
				t.Fatal(e)
			}
			j, e = s.Wait(ctx, Admin, j.ID, 5000)
			if e != nil || j.State != tc.state || j.Effect != tc.effect {
				t.Fatalf("job=%+v err=%v", j, e)
			}
			persisted, e := s.Job(Admin, j.ID)
			if e != nil || persisted.Effect != tc.effect {
				t.Fatalf("persisted effect=%s err=%v", persisted.Effect, e)
			}
		})
	}
	_, e = s.Start(Admin, Spec{Workspace: "effects"})
	if ErrorEffect(e) != EffectNone {
		t.Fatalf("invalid spec effect=%s err=%v", ErrorEffect(e), e)
	}
}
