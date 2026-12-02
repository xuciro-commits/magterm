package gateway

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"magterm/internal/engine"
	"magterm/internal/relay"
)

// Opt-in strict two-host acceptance using an existing authorized SSH connection.
// No installation or network settings are changed. The local host is the
// endpoint and the SSH host the controller; no relay address hints are used.
// MAGTERM_TEST_PHYSICAL_HOST=macserver MAGTERM_TEST_LAN=<IPv4> go test ./internal/gateway -run '^TestNearbyPhysical$' -v
func TestNearbyPhysical(t *testing.T) {
	host, lan := os.Getenv("MAGTERM_TEST_PHYSICAL_HOST"), os.Getenv("MAGTERM_TEST_LAN")
	if host == "" || lan == "" {
		t.Skip("explicit physical fixture required")
	}
	if strings.HasPrefix(host, "-") || strings.ContainsAny(host, " \t\r\n") || !net.ParseIP(lan).IsPrivate() {
		t.Fatal("invalid fixture configuration")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()
	ssh := func(ctx context.Context, cmd string) *exec.Cmd {
		return exec.CommandContext(ctx, "ssh", "-o", "BatchMode=yes", "-o", "ConnectTimeout=5", host, cmd)
	}
	b, e := ssh(ctx, "mktemp -d /tmp/magterm-nearby-physical.XXXXXXXX").Output()
	if e != nil {
		t.Fatal(e)
	}
	dir := strings.TrimSpace(string(b))
	if !strings.HasPrefix(dir, "/tmp/magterm-nearby-physical.") || strings.ContainsAny(dir, " \t\r\n'\";") || strings.Contains(strings.TrimPrefix(dir, "/tmp/"), "/") {
		t.Fatal("invalid fixture directory")
	}
	defer func() {
		c, stop := context.WithTimeout(context.Background(), 8*time.Second)
		defer stop()
		if e := ssh(c, "rm -rf -- "+dir).Run(); e != nil {
			t.Errorf("fixture cleanup: %v", e)
		}
	}()
	binary, e := os.Executable()
	if e != nil {
		t.Fatal(e)
	}
	if e = exec.CommandContext(ctx, "scp", "-q", "-o", "BatchMode=yes", binary, host+":"+dir+"/controller.test").Run(); e != nil {
		t.Fatal(e)
	}
	managed, e := relay.OpenManagedTLS(filepath.Join(t.TempDir(), "tls"))
	if e != nil {
		t.Fatal(e)
	}
	ln, e := net.Listen("tcp4", net.JoinHostPort(lan, "0"))
	if e != nil {
		t.Fatal(e)
	}
	srv := &http.Server{Handler: candidateFreeRelayHandler(t), TLSConfig: managed.Config(), ReadHeaderTimeout: 5 * time.Second}
	go func() { _ = srv.ServeTLS(ln, "", "") }()
	defer srv.Close()
	s, e := engine.Open(t.TempDir())
	if e != nil {
		t.Fatal(e)
	}
	defer s.Close()
	if e = s.SetNearbyEnabled(true); e != nil {
		t.Fatal(e)
	}
	m := NewNearbyPairing(ctx, s)
	defer m.Close()
	code, _, e := m.Open()
	if e != nil {
		t.Fatal(e)
	}
	var sessionStop context.CancelFunc
	var sessionDone chan struct{}
	restart := func() {
		if sessionStop != nil {
			sessionStop()
			<-sessionDone
		}
		c, stop := context.WithCancel(ctx)
		sessionStop = stop
		sessionDone = make(chan struct{})
		done := sessionDone
		go func() { defer close(done); RunJoinedRelayAgent(c, s) }()
	}
	restart()
	defer func() { sessionStop(); <-sessionDone }()
	cmd := ssh(ctx, "MAGTERM_PHYSICAL_CONTROLLER_HOME="+dir+"/state "+dir+"/controller.test -test.run='^TestNearbyPhysicalControllerHelper$' -test.v -test.timeout=50s")
	input, e := cmd.StdinPipe()
	if e != nil {
		t.Fatal(e)
	}
	output, e := cmd.StdoutPipe()
	if e != nil {
		t.Fatal(e)
	}
	cmd.Stderr = os.Stderr
	if e = cmd.Start(); e != nil {
		t.Fatal(e)
	}
	defer func() {
		input.Close()
		if cmd.Process != nil {
			_ = cmd.Process.Kill()
		}
	}()
	enc := json.NewEncoder(input)
	if e = enc.Encode(map[string]string{"code": code, "relay": "https://" + ln.Addr().String() + "#" + managed.Pin(), "vpn": os.Getenv("MAGTERM_TEST_VPN")}); e != nil {
		t.Fatal(e)
	}
	sc := bufio.NewScanner(output)
	for sc.Scan() {
		line := sc.Text()
		if line == "FIXTURE_RESTART" {
			restart()
			if _, e = fmt.Fprintln(input, "continue"); e != nil {
				t.Fatal(e)
			}
			continue
		}
		if line == "FIXTURE_REVOKE" {
			deadline := time.Now().Add(5 * time.Second)
			for {
				if _, e := os.Stat(joinedStatePath(s.Dir)); os.IsNotExist(e) {
					break
				}
				if time.Now().After(deadline) {
					t.Fatal("remote revocation did not remove binding")
				}
				time.Sleep(50 * time.Millisecond)
			}
			if _, e = fmt.Fprintln(input, "revoked"); e != nil {
				t.Fatal(e)
			}
			continue
		}
		// The helper never prints the code or ticket.
		t.Log(line)
	}
	if e = sc.Err(); e != nil {
		t.Fatal(e)
	}
	if e = cmd.Wait(); e != nil {
		t.Fatalf("physical controller failed: %v", e)
	}
}

func TestNearbyPhysicalControllerHelper(t *testing.T) {
	dir := os.Getenv("MAGTERM_PHYSICAL_CONTROLLER_HOME")
	if dir == "" {
		t.Skip("physical fixture subprocess only")
	}
	if !strings.HasPrefix(filepath.Clean(dir), "/tmp/magterm-nearby-physical.") {
		t.Fatal("invalid fixture directory")
	}
	sc := bufio.NewScanner(os.Stdin)
	if !sc.Scan() {
		t.Fatal("missing fixture config")
	}
	var cfg map[string]string
	if e := json.Unmarshal(sc.Bytes(), &cfg); e != nil {
		t.Fatal("invalid fixture config")
	}
	s, e := engine.Open(dir)
	if e != nil {
		t.Fatal(e)
	}
	defer s.Close()
	if e = s.SetNearbyEnabled(true); e != nil {
		t.Fatal(e)
	}
	if e = s.SetRelayAddress(cfg["relay"]); e != nil {
		t.Fatal(e)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 35*time.Second)
	defer cancel()
	code, e := decodePairCode(cfg["code"], time.Now())
	if e != nil {
		t.Fatal(e)
	}
	// Strictly require mDNS, including the initial owner pairing.
	code.Addresses = nil
	var n engine.Node
	for attempt := 0; attempt < 5; attempt++ {
		n, e = (Server{Store: s}).PairNearby(ctx, encodePairCode(code), "reverse-fixture")
		if e == nil {
			break
		}
		if engine.ErrorEffect(e) == engine.EffectUnknown {
			t.Fatal("ambiguous pair result")
		}
		time.Sleep(150 * time.Millisecond)
	}
	if e != nil {
		t.Fatal(e)
	}
	waitPath := func(path string) engine.NodeView {
		t.Helper()
		for {
			v := s.ProbeOneNode(ctx, n)
			if v.Online && v.Path.Transport == path {
				return v
			}
			select {
			case <-ctx.Done():
				t.Fatalf("expected %s: %+v", path, v)
			case <-time.After(80 * time.Millisecond):
			}
		}
	}
	command := func(marker string) {
		raw, _ := json.Marshal(map[string]string{"node": n.Name, "command": "printf " + marker + "; hostname"})
		rep, e := Local(s, engine.Admin)(ctx, "exec", raw)
		if e != nil || rep.IsError || !strings.Contains(rep.Text, marker) {
			t.Fatalf("execution: %+v %v", rep, e)
		}
	}
	first := waitPath("direct")
	command("reverse-direct-ok")
	t.Logf("physical mDNS first pairing, direct: %s (%dms)", first.Path.Address, first.Path.ConnectMs)
	if vpn := cfg["vpn"]; vpn != "" {
		_, port, e := net.SplitHostPort(first.Path.Address)
		if e != nil {
			t.Fatal(e)
		}
		base, token, e := s.ResolveNodeEndpoint(n.Name)
		if e != nil {
			t.Fatal(e)
		}
		key, e := s.FabricKey()
		if e != nil {
			t.Fatal(e)
		}
		id, e := s.ControllerTLS()
		if e != nil {
			t.Fatal(e)
		}
		remote := NewRemote(base, token)
		remote.HTTP.Transport = &http.Transport{DisableKeepAlives: true, DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			raw, e := (&net.Dialer{}).DialContext(ctx, "tcp", net.JoinHostPort(vpn, port))
			if e != nil {
				return nil, e
			}
			c, _, e := relay.DialAgentE2EEWithIdentity(ctx, n.URL, key, id, n.SSHConfig, n.SSHIdentity, raw)
			return c, e
		}}
		rep, e := remote.Dispatch(ctx, "exec", json.RawMessage(`{"workspace":"remote","command":"printf physical-vpn-ok"}`))
		if e != nil || rep.IsError || !strings.Contains(rep.Text, "physical-vpn-ok") {
			t.Fatalf("same identity on alternate VPN address: %+v %v", rep, e)
		}
		t.Logf("same pinned identity over actual VPN address %s", net.JoinHostPort(vpn, port))
	}

	if e = s.SetNearbyEnabled(false); e != nil {
		t.Fatal(e)
	}
	waitPath("relay")
	command("reverse-relay-ok")
	if e = s.SetNearbyEnabled(true); e != nil {
		t.Fatal(e)
	}
	waitPath("direct")
	fmt.Println("FIXTURE_RESTART")
	if !sc.Scan() || sc.Text() != "continue" {
		t.Fatal("restart fixture failed")
	}
	for {
		v := waitPath("direct")
		if v.Path.Address != first.Path.Address {
			t.Logf("same identity new address: %s -> %s", first.Path.Address, v.Path.Address)
			break
		}
		select {
		case <-ctx.Done():
			t.Fatal("no new address")
		case <-time.After(80 * time.Millisecond):
		}
	}
	command("reverse-roam-ok")
	if e = s.DeleteNode(engine.Admin, n.Name); e != nil {
		t.Fatal(e)
	}
	fmt.Println("FIXTURE_REVOKE")
	if !sc.Scan() || sc.Text() != "revoked" {
		t.Fatal("revocation not observed")
	}
	t.Log("actual commands over direct, relay, restarted mDNS path and remote revocation succeeded")
}
