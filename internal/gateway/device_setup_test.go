package gateway

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"magterm/internal/engine"
	"magterm/internal/testfixture"
)

func TestReverseSSHBridgeReal(t *testing.T) {
	port, key, cfg, _ := testfixture.StartEphemeralSSHD(t)
	store, e := engine.Open(t.TempDir())
	if e != nil {
		t.Fatal(e)
	}
	defer store.Close()
	srv := httptest.NewServer(NewScopedMCPHandler(store, "http://127.0.0.1"))
	defer srv.Close()
	u, _ := url.Parse(srv.URL)
	scoped, _ := strconv.Atoi(u.Port())
	s := Server{Store: store, ScopedMCPPort: scoped}
	ctx, cancel := context.WithTimeout(context.Background(), 25*time.Second)
	defer cancel()
	v := deviceSetupInput{NodeCreate: engine.NodeCreate{Name: "reverse-edge", SSHTarget: "testbox", SSHPort: port, SSHIdentity: key, SSHConfig: cfg}, Role: "gateway"}
	hub, e := s.setupReverseBridge(ctx, &v)
	if e != nil {
		t.Fatal(e)
	}
	if !strings.HasPrefix(hub, "http://127.0.0.1:") {
		t.Fatal(hub)
	}
	inv, e := store.CreateDeviceInvite(engine.Admin, v.Name, "", "gateway")
	if e != nil {
		t.Fatal(e)
	}
	raw, _ := json.Marshal(map[string]string{"name": inv.Name, "role": inv.Role, "code": inv.Code, "secret": strings.Repeat("a", 64)})
	script := "curl -fsS --max-time 5 -H 'Content-Type: application/json' --data " + shellWord(string(raw)) + " " + shellWord(hub+deviceLinkPrefix+"claim") + " >/dev/null"
	if e = runSSHSetup(ctx, v.NodeCreate, "", script); e != nil {
		t.Fatal(e)
	}
	if n, e := store.Node(inv.Name); e != nil || n.Mode != "callback_gateway" {
		t.Fatal(n, e)
	}
	store.SSH.Stop(inv.Name)
	c, stop := context.WithCancel(ctx)
	defer stop()
	go store.RunReverseSSHLinks(c)
	if e = runSSHSetup(ctx, v.NodeCreate, "", "for i in 1 2 3 4 5 6; do curl -fsS --max-time 1 "+shellWord(hub+deviceLinkPrefix+"health")+" >/dev/null && exit 0; sleep 1; done; exit 1"); e != nil {
		t.Fatal("reconnect", e)
	}
	if e = store.DeleteNode(engine.Admin, inv.Name); e != nil {
		t.Fatal(e)
	}
	if _, e = os.Stat(filepath.Join(store.Dir, "reverse-links", inv.Name+".json")); !os.IsNotExist(e) {
		t.Fatal("reverse config not removed", e)
	}
}
func TestSharedBootstrapExistingBinary(t *testing.T) {
	d := t.TempDir()
	bin := filepath.Join(d, "magterm")
	code := strings.Repeat("a", 48)
	inv := engine.DeviceInvite{Name: "edge", Role: "gateway", Code: code}
	script := "#!/bin/sh\nif [ \"$1\" = --version ]; then echo " + engine.Version + "; else printf '%s\\n' \"$@\"; fi\n"
	if e := os.WriteFile(bin, []byte(script), 0700); e != nil {
		t.Fatal(e)
	}
	cmd := exec.Command("/bin/sh", "-c", deviceBootstrap("https://test.example", inv))
	cmd.Env = append(os.Environ(), "PATH="+d+":/usr/bin:/bin", "HOME="+d)
	out, e := cmd.CombinedOutput()
	if e != nil {
		t.Fatal(e, string(out))
	}
	expected := "join\n--background\n--hub\nhttps://test.example\n--name\nedge\n--role\ngateway\n--code\n" + code + "\n"
	if string(out) != expected {
		t.Fatal("bootstrap arguments mismatch")
	}
}

// Opt-in against the actual built CLI, with isolated daemon state and SSHD.
func TestActiveGatewayBootstrapRealCLI(t *testing.T) {
	bin := os.Getenv("MAGTERM_TEST_BINARY")
	if bin == "" {
		t.Skip("set MAGTERM_TEST_BINARY to built CLI")
	}
	bin, e := filepath.Abs(bin)
	if e != nil {
		t.Fatal(e)
	}
	hub, e := engine.Open(t.TempDir())
	if e != nil {
		t.Fatal(e)
	}
	defer hub.Close()
	remote, e := engine.Open(t.TempDir())
	if e != nil {
		t.Fatal(e)
	}
	defer remote.Close()
	remoteToken, e := remote.AdminToken()
	if e != nil {
		t.Fatal(e)
	}
	hs := httptest.NewServer(NewScopedMCPHandler(hub, "http://127.0.0.1"))
	defer hs.Close()
	rs := httptest.NewServer(Server{Store: remote, AdminToken: remoteToken}.Handler())
	defer rs.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	linkCtx, stop := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() { defer close(done); RunDeviceLinks(linkCtx, remote, rs.URL, remoteToken) }()
	defer func() { stop(); <-done }()
	port, key, cfg, _ := testfixture.StartEphemeralSSHDWithEnv(t, map[string]string{"HOME": remote.Dir, "MAGTERM_HOME": remote.Dir, "MAGTERM_URL": rs.URL, "PATH": filepath.Dir(bin) + ":/usr/bin:/bin"})
	v := deviceSetupInput{NodeCreate: engine.NodeCreate{Name: "fresh-gateway", SSHTarget: "testbox", SSHPort: port, SSHIdentity: key, SSHConfig: cfg}, Role: "gateway", Hub: hs.URL}
	a, _ := sshSetupArgs(v.NodeCreate, false)
	probe := exec.CommandContext(ctx, "ssh", a...)
	probe.Stdin = strings.NewReader("test \"$(command -v magterm)\" = " + shellWord(bin) + " && test \"$MAGTERM_HOME\" = " + shellWord(remote.Dir) + " && test \"$MAGTERM_URL\" = " + shellWord(rs.URL) + "\n")
	if e := probe.Run(); e != nil {
		t.Fatal("isolated SSH fixture did not preserve its state directory", e)
	}
	s := Server{Store: hub}
	res, e := s.setupDevice(ctx, engine.Admin, v)
	if e != nil {
		t.Fatal(e)
	}
	if n, e := hub.Node(v.Name); e != nil || n.Mode != "callback_gateway" {
		t.Fatal(res, n, e)
	}
	childPort, childKey, childCfg, _ := testfixture.StartEphemeralSSHD(t)
	if _, e = remote.AddNode(engine.Admin, engine.NodeCreate{Name: "private-child", Mode: "ssh", SSHTarget: "testbox", SSHPort: childPort, SSHIdentity: childKey, SSHConfig: childCfg}); e != nil {
		t.Fatal(e)
	}
	call := LocalWithBase(hub, engine.Admin, "")
	rep, e := call(ctx, "exec", json.RawMessage(`{"node":"fresh-gateway/private-child","argv":["printf","ACTIVE_GATEWAY_ROUTE_OK"]}`))
	if e != nil || rep.IsError || !strings.Contains(rep.Text, "ACTIVE_GATEWAY_ROUTE_OK") {
		t.Fatal(rep, e)
	}
}

func TestDefaultIngressPersistence(t *testing.T) {
	store, e := engine.Open(t.TempDir())
	if e != nil {
		t.Fatal(e)
	}
	defer store.Close()
	srv := httptest.NewServer(NewScopedMCPHandler(store, "http://127.0.0.1"))
	defer srv.Close()
	s := Server{Store: store}
	if e = s.saveIngress(srv.URL); e != nil {
		t.Fatal(e)
	}
	// A fresh handler resolves the same default without per-device input.
	fresh := Server{Store: store}
	v := fresh.ingressStatus("")
	if !v.Online || v.Address != srv.URL || v.Source != "saved" {
		t.Fatal(v)
	}
	if e = fresh.saveIngress("http://example.com"); e == nil {
		t.Fatal("accepted unsafe address")
	}
	if e = fresh.saveIngress(srv.URL + "?token=secret"); e == nil {
		t.Fatal("accepted query token")
	}
	if got, e := fresh.savedIngress(); e != nil || got != srv.URL {
		t.Fatal(got, e)
	}
	if e = fresh.saveIngress(""); e != nil {
		t.Fatal(e)
	}
	if got, e := fresh.savedIngress(); e != nil || got != "" {
		t.Fatal(got, e)
	}
}
