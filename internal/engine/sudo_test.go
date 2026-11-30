package engine

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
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
		{Spec{Command: "cat <<'EOF'\nsudo fake\nEOF"}, false},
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

func TestNodeSudoVaultShimAndIdentityReset(t *testing.T) {
	s, e := Open(t.TempDir())
	if e != nil {
		t.Fatal(e)
	}
	defer s.Close()
	s.sudoFileVault = true

	if _, e = s.SetNodeSudo(context.Background(), Principal{Name: "agent"}, "local", true, ""); !errors.Is(e, ErrDenied) {
		t.Fatal(e)
	}
	if e = s.saveSudoPassword("fixture", "s3cr3t'pw"); e != nil {
		t.Fatal(e)
	}
	if pw, ok := s.readSudoPassword("fixture"); !ok || pw != "s3cr3t'pw" {
		t.Fatalf("unexpected vault read: %q ok=%v", pw, ok)
	}
	dir, cleanup, e := PrepareLocalSudoShim("s3cr3t'pw")
	if e != nil {
		t.Fatal(e)
	}
	defer cleanup()
	if info, err := os.Stat(dir); err != nil || info.Mode().Perm() != 0700 {
		t.Fatalf("expected 0700 shim dir, got %v err=%v", info, err)
	}
	env := injectLocalSudoEnv([]string{"PATH=/usr/bin:/bin"}, dir)
	foundAsk := false
	for _, kv := range env {
		if kv == "SUDO_ASKPASS="+filepath.Join(dir, "askpass") {
			foundAsk = true
		}
	}
	if !foundAsk {
		t.Fatalf("missing SUDO_ASKPASS in %v", env)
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

func TestNodeSudoProbeFailureReasons(t *testing.T) {
	for _, tc := range []struct {
		code   int
		stderr string
		remote bool
		want   string
	}{
		{1, "sudo: a password is required", true, "要求管理员身份验证"},
		{1, "sudo: a terminal is required to read the password", false, "要求管理员身份验证"},
		{1, "user is not in the sudoers file", true, "未允许此账户"},
		{255, "connection refused", true, "SSH 连接失败"},
		{1, "unexpected result", true, "未通过非交互 sudo 验证"},
	} {
		got := nodeSudoProbeFailure(tc.code, tc.stderr, tc.remote).Error()
		if !strings.Contains(got, tc.want) {
			t.Fatalf("got %q, want %q", got, tc.want)
		}
	}
}
