package gateway

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"magterm/internal/engine"
	"magterm/internal/testfixture"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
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
	for _, required := range []string{"magterm-relay.service", "DynamicUser=yes", "--tls-state", "relay --capabilities", "managed-tls-v1", "SHA256SUMS.sig", "openssl dgst -sha256 -verify", "目标端口已被占用"} {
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

// The stream must reflect a real SSH handshake, then fail safely before
// installation on a deterministic unsupported OS. No host service is touched.
func TestRelayDeployStreamRealSSHFailure(t *testing.T) {
	bin := t.TempDir()
	if e := os.WriteFile(filepath.Join(bin, "uname"), []byte("#!/bin/sh\nprintf fixture-os"), 0700); e != nil {
		t.Fatal(e)
	}
	port, key, cfg, _ := testfixture.StartEphemeralSSHDWithEnv(t, map[string]string{"PATH": bin + ":/usr/bin:/bin:/usr/sbin:/sbin"})
	ctx, cancel := context.WithTimeout(context.Background(), 12*time.Second)
	defer cancel()
	n := engine.NodeCreate{Name: "relay-fixture", Label: "fixture", Mode: "reliable_ssh", SSHTarget: "testbox", SSHPort: port, SSHIdentity: key, SSHConfig: cfg}
	if e := runSSHSetup(ctx, n, "", "true"); e != nil {
		t.Fatal(e)
	}
	store, e := engine.Open(t.TempDir())
	if e != nil {
		t.Fatal(e)
	}
	defer store.Close()
	if _, e = store.AddNode(engine.Admin, n); e != nil {
		t.Fatal(e)
	}
	tok, e := store.AdminToken()
	if e != nil {
		t.Fatal(e)
	}
	srv := httptest.NewServer(Server{Store: store, AdminToken: tok}.Handler())
	defer srv.Close()
	req, e := http.NewRequestWithContext(ctx, "POST", srv.URL+"/api/v1/device-relay/deploy", strings.NewReader(`{"node":"relay-fixture"}`))
	if e != nil {
		t.Fatal(e)
	}
	req.Header.Set("Authorization", "Bearer "+tok)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/x-ndjson")
	resp, e := http.DefaultClient.Do(req)
	if e != nil {
		t.Fatal(e)
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 || resp.Header.Get("Content-Type") != "application/x-ndjson" {
		t.Fatal(resp.StatusCode, resp.Header)
	}
	dec := json.NewDecoder(resp.Body)
	for _, want := range []string{"resolve", "connecting", "ssh"} {
		var got map[string]any
		if e = dec.Decode(&got); e != nil || got["stage"] != want {
			t.Fatal(want, got, e)
		}
	}
	var last map[string]any
	if e = dec.Decode(&last); e != nil || last["error"] != "仅支持 Linux systemd 公网服务器" {
		t.Fatal(last, e)
	}
	if (Server{Store: store}).relayAddress() != "" {
		t.Fatal("failed deployment registered a relay")
	}
}

// Exercise the actual shell payload over a real SSH connection; the
// receiver decodes bytes independently and reports their hashes.
func TestRelayArtifactSSHPayload(t *testing.T) {
	a := relayArtifact{archive: bytes.Repeat([]byte{0, 1, 2, 255, 10, 13, 127}, 40000), sums: []byte("manifest\n"), sig: []byte{0, 255, 1, 10}}
	cmd := exec.Command("sh", "-n")
	cmd.Stdin = strings.NewReader(relayDeployScript(18444, "upload", a.shellPayload()))
	if out, e := cmd.CombinedOutput(); e != nil {
		t.Fatal("upload installer syntax", string(out), e)
	}
	if a.verify(engine.Version, "magterm-linux-amd64.tar.gz") == nil {
		t.Fatal("unsigned artifact accepted")
	}
	port, key, cfg, _ := testfixture.StartEphemeralSSHD(t)
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	n := engine.NodeCreate{SSHTarget: "testbox", SSHPort: port, SSHIdentity: key, SSHConfig: cfg}
	if e := runSSHSetup(ctx, n, "", "true"); e != nil {
		t.Fatal(e)
	}
	// macOS and Linux both provide the BSD/GNU-compatible shasum command.
	script := "set -eu\ntmp=$(mktemp -d)\ntrap 'rm -rf \"$tmp\"' EXIT\nasset=magterm-linux-amd64.tar.gz\nfail(){ exit 1; }\n" + a.shellPayload() + "\nfor f in \"$asset\" SHA256SUMS.txt SHA256SUMS.sig; do if command -v sha256sum >/dev/null; then sha256sum \"$tmp/$f\"; else shasum -a 256 \"$tmp/$f\"; fi | awk '{print $1}'; done"
	out, e := runSSHSetupOutput(ctx, n, "", script, true)
	if e != nil {
		t.Fatal(e, out)
	}
	want := fmt.Sprintf("%x\n%x\n%x", sha256.Sum256(a.archive), sha256.Sum256(a.sums), sha256.Sum256(a.sig))
	if out != want {
		t.Fatal("SSH payload corrupted", out, want)
	}
}
