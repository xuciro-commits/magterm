package engine

import (
	"path/filepath"
	"strings"
	"testing"
)

func TestSSHJumpNodeProxyCommandAndCycleGuard(t *testing.T) {
	dir := t.TempDir()
	s, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	keyFile := filepath.Join(dir, "router_key")
	router, err := s.AddNode(Admin, NodeCreate{
		Name:        "router",
		Label:       "路由器",
		Mode:        "reliable_ssh",
		SSHTarget:   "root@192.168.31.1",
		SSHPort:     2222,
		SSHIdentity: keyFile,
	})
	if err != nil {
		t.Fatal(err)
	}
	if router.JumpNode() != "" {
		t.Fatalf("unexpected jump on router: %q", router.JumpNode())
	}

	nas, err := s.AddNode(Admin, NodeCreate{
		Name:      "home-nas",
		Label:     "家里 NAS",
		Mode:      "reliable_ssh",
		SSHTarget: "admin@192.168.31.88",
		JumpHost:  "router",
	})
	if err != nil {
		t.Fatal(err)
	}
	if got := nas.JumpNode(); got != "router" {
		t.Fatalf("JumpNode() = %q, want router (tags=%v)", got, nas.Tags)
	}

	args := s.Mux.MuxArgs(nas, true)
	joined := strings.Join(args, " ")
	if !strings.Contains(joined, "ProxyCommand=") || !strings.Contains(joined, "-W %h:%p -- root@192.168.31.1") || !strings.Contains(joined, "-p 2222") {
		t.Fatalf("expected ProxyCommand reusing router SSH config, got: %s", joined)
	}

	// Self-jump must be rejected cleanly at validation time.
	if _, err := s.AddNode(Admin, NodeCreate{
		Name:      "self-loop",
		Mode:      "ssh",
		SSHTarget: "root@10.0.0.2",
		JumpHost:  "self-loop",
	}); err == nil {
		t.Fatal("expected self jump_host to fail validation")
	}

	// Mutual 2-node cycle must terminate cleanly via depth cap without infinite recursion.
	_, err = s.UpdateNode(Admin, "router", NodeCreate{
		Label:       "路由器",
		Mode:        "reliable_ssh",
		SSHTarget:   "root@192.168.31.1",
		SSHPort:     2222,
		SSHIdentity: keyFile,
		JumpHost:    "home-nas",
	})
	if err != nil {
		t.Fatal(err)
	}
	routerReloaded, _ := s.Node("router")
	_ = s.Mux.MuxArgs(routerReloaded, true)
}
