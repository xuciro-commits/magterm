package gateway

import (
	"context"
	"magterm/internal/engine"
	"magterm/internal/testfixture"
	"os/exec"
	"strings"
	"testing"
	"time"
)

func TestRelayDeployUsesExistingSSHAndValidatesPlan(t *testing.T) {
	store, e := engine.Open(t.TempDir())
	if e != nil {
		t.Fatal(e)
	}
	defer store.Close()
	s := Server{Store: store}
	n, e := store.AddNode(engine.Admin, engine.NodeCreate{Name: "cloud-fixture", Label: "云服务器", Mode: "reliable_ssh", SSHTarget: "root@192.0.2.1", SSHPort: 2222})
	if e != nil {
		t.Fatal(e)
	}
	v, e := relayDeployTarget(s, relayDeployInput{Node: n.Name})
	if e != nil || v.SSHTarget != "root@192.0.2.1" || v.SSHPort != 2222 {
		t.Fatal(v, e)
	}
	if _, e = relayDeployTarget(s, relayDeployInput{Node: n.Name, Password: "fixture"}); e == nil {
		t.Fatal("accepted ambiguous credentials")
	}
	if _, e = relayDeployTarget(s, relayDeployInput{Node: "not-present"}); e == nil {
		t.Fatal("unknown node")
	}
	if _, e = relayPublicHost(context.Background(), v, "example.com/"); e == nil {
		t.Fatal("invalid override")
	}
	script := relayDeployScript(18444)
	cmd := exec.Command("sh", "-n")
	cmd.Stdin = strings.NewReader(script)
	if out, e := cmd.CombinedOutput(); e != nil {
		t.Fatal(string(out), e)
	}
	for _, required := range []string{"magterm-relay.service", "DynamicUser=yes", "--tls-state", "SHA256SUMS.sig", "openssl dgst -sha256 -verify", "目标端口已被占用"} {
		if !strings.Contains(script, required) {
			t.Fatal("missing", required)
		}
	}
	if strings.Contains(script, "magpiper") || strings.Contains(script, "iptables") || strings.Contains(script, "chmod 777") {
		t.Fatal("unrelated services or firewall modified")
	}
	if _, e = s.deployRelay(context.Background(), relayDeployInput{Node: n.Name, Port: 22}); e == nil {
		t.Fatal("reserved port accepted")
	}
}

func TestRelayDeployTrustedSSHReuse(t *testing.T) {
	port, key, cfg, _ := testfixture.StartEphemeralSSHD(t)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	v := engine.NodeCreate{SSHTarget: "testbox", SSHPort: port, SSHIdentity: key, SSHConfig: cfg}
	if _, e := runSSHSetupOutput(ctx, v, "", "printf test", true); e == nil {
		t.Fatal("unverified host accepted")
	}
	if e := runSSHSetup(ctx, v, "", "true"); e != nil {
		t.Fatal(e)
	}
	host, e := relayPublicHost(ctx, v, "")
	if e != nil || host != "127.0.0.1" {
		t.Fatal(host, e)
	}
	out, e := runSSHSetupOutput(ctx, v, "", "printf MAGTERM_PIN:fixture", true)
	if e != nil || out != "MAGTERM_PIN:fixture" {
		t.Fatal(out, e)
	}
}
