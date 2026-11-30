package engine

import (
	"context"
	"errors"
	"testing"
)

func TestCommandUsesSudo(t *testing.T) {
	cases := []struct {
		spec Spec
		want bool
	}{
		{Spec{Command: "sudo pmset -a sleep 0"}, true},
		{Spec{Command: "echo hi && /usr/bin/sudo mdutil -a -i off"}, true},
		{Spec{Command: "echo sudoing"}, false},
		{Spec{Command: "ls -la /tmp/pseudocode"}, false},
		{Spec{Argv: []string{"sudo", "true"}}, true},
		{Spec{Argv: []string{"/usr/bin/sudo", "ls"}}, true},
		{Spec{Argv: []string{"echo", "hello"}}, false},
	}
	for _, tc := range cases {
		if got := CommandUsesSudo(tc.spec); got != tc.want {
			t.Fatalf("CommandUsesSudo(%+v) = %v, want %v", tc.spec, got, tc.want)
		}
	}
}

func TestNodeSudoNoCredentialAndIdentityReset(t *testing.T) {
	s, e := Open(t.TempDir())
	if e != nil {
		t.Fatal(e)
	}
	defer s.Close()
	if _, e = s.SetNodeSudo(context.Background(), Principal{Name: "agent"}, "local", true, ""); !errors.Is(e, ErrDenied) {
		t.Fatal(e)
	}
	if _, e = s.SetNodeSudo(context.Background(), Admin, "local", true, "fixture-secret"); e == nil {
		t.Fatal("accepted password")
	}
	if _, e = s.AddNode(Admin, NodeCreate{Name: "fixture", Mode: "ssh", SSHTarget: "fixture.invalid"}); e != nil {
		t.Fatal(e)
	}
	if _, e = s.DB.Exec("INSERT INTO node_sudo(node,enabled,updated) VALUES('fixture',1,0)"); e != nil {
		t.Fatal(e)
	}
	if !s.NodeSudoEnabled("fixture") {
		t.Fatal("missing state")
	}
	if _, e = s.DB.Exec("UPDATE nodes SET ssh_target='new.invalid' WHERE name='fixture'"); e != nil {
		t.Fatal(e)
	}
	if s.NodeSudoEnabled("fixture") {
		t.Fatal("changed host inherited sudo")
	}
	if _, e = s.DB.Exec("INSERT INTO node_sudo(node,enabled,updated) VALUES('fixture',1,0)"); e != nil {
		t.Fatal(e)
	}
	if e = s.DeleteNode(Admin, "fixture"); e != nil {
		t.Fatal(e)
	}
	if s.NodeSudoEnabled("fixture") {
		t.Fatal("deleted host retained sudo")
	}
	if _, e = s.SetNodeSudo(context.Background(), Admin, "local", false, ""); e != nil {
		t.Fatal(e)
	}
}
