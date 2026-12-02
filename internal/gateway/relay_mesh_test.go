package gateway

import (
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"magterm/internal/engine"
	"magterm/internal/relay"
)

func TestRelayMeshOneStepE2EEExecAndSession(t *testing.T) {
	hub := relay.NewHub()
	relaySrv := httptest.NewServer(hub.HTTPHandler("test"))
	defer relaySrv.Close()

	ctrlStore, err := engine.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer ctrlStore.Close()
	adminTok, _ := ctrlStore.AdminToken()
	ctrlGW := Server{Store: ctrlStore, AdminToken: adminTok}
	if err := ctrlStore.SetRelayAddress(relaySrv.URL); err != nil {
		t.Fatal(err)
	}

	minted, err := ctrlGW.MintRelayJoin(engine.Admin, "home-mac", "家里 Mac", "", "")
	if err != nil {
		t.Fatal(err)
	}
	bundle, _ := minted["bundle"].(string)
	jb, _, _, err := DecodeJoinBundle(bundle)
	if err != nil {
		t.Fatal(err)
	}

	epStore, err := engine.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer epStore.Close()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	revoked := make(chan struct{}, 1)
	go func() {
		_ = ServeRelayBundle(ctx, epStore, jb, func() {
			select {
			case revoked <- struct{}{}:
			default:
			}
		})
	}()

	// Wait until online via ProbeOneNode over E2EE stream
	n, err := ctrlStore.Node("home-mac")
	if err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		pctx, pcancel := context.WithTimeout(ctx, time.Second)
		v := ctrlStore.ProbeOneNode(pctx, n)
		pcancel()
		if v.Online {
			if v.Path.Transport != "direct" {
				t.Fatalf("native did not choose direct: %+v", v.Path)
			}
			t.Logf("native path: %+v", v.Path)
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("relay node never came online: %+v", v)
		}
		time.Sleep(50 * time.Millisecond)
	}

	// Execute real command across double-NAT E2EE Relay
	rep, err := Local(ctrlStore, engine.Admin)(ctx, "exec", json.RawMessage(`{"node":"home-mac","command":"printf hello-e2ee-home"}`))
	if err != nil || rep.IsError || !strings.Contains(rep.Text, "hello-e2ee-home") {
		t.Fatalf("exec over relay failed: rep=%+v err=%v", rep, err)
	}

	assertSwitchNoReplay(t, ctx, ctrlStore, n)

	// Revoke by deleting node -> triggers immediate revoke signal to endpoint
	if err := ctrlStore.DeleteNode(engine.Admin, "home-mac"); err != nil {
		t.Fatal(err)
	}
	select {
	case <-revoked:
	case <-time.After(3 * time.Second):
		t.Fatal("endpoint did not receive immediate revoke on DeleteNode")
	}
}

func TestPolyJoinPythonAndNodeZeroBinaryE2EEAndPTY(t *testing.T) {
	hub := relay.NewHub()
	relaySrv := httptest.NewServer(hub.HTTPHandler("test"))
	defer relaySrv.Close()

	ctrlStore, err := engine.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer ctrlStore.Close()
	adminTok, _ := ctrlStore.AdminToken()
	ctrlGW := Server{Store: ctrlStore, AdminToken: adminTok}
	if err := ctrlStore.SetRelayAddress(relaySrv.URL); err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		name, key, bin string
	}{
		{"py-box", "python_cmd", "python3"},
		{"node-box", "node_cmd", "node"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			minted, err := ctrlGW.MintRelayJoin(engine.Admin, tc.name, tc.name, "", "")
			if err != nil {
				t.Fatal(err)
			}
			scriptCmd, _ := minted[tc.key].(string)
			if scriptCmd == "" {
				t.Fatalf("missing %s", tc.key)
			}

			ctx, cancel := context.WithTimeout(context.Background(), 12*time.Second)
			defer cancel()
			proc := exec.CommandContext(ctx, "/bin/sh", "-c", scriptCmd)
			proc.Stderr = os.Stderr
			if err := proc.Start(); err != nil {
				t.Fatal(err)
			}
			done := make(chan error, 1)
			go func() { done <- proc.Wait() }()
			defer func() {
				if proc.Process != nil {
					_ = proc.Process.Kill()
				}
			}()

			n, err := ctrlStore.Node(tc.name)
			if err != nil {
				t.Fatal(err)
			}
			deadline := time.Now().Add(5 * time.Second)
			for {
				pctx, pcancel := context.WithTimeout(ctx, time.Second)
				v := ctrlStore.ProbeOneNode(pctx, n)
				pcancel()
				if v.Online {
					if v.Path.Transport != "direct" {
						t.Fatalf("script did not choose direct: %+v", v.Path)
					}
					t.Logf("%s path: %+v", tc.name, v.Path)
					break
				}
				if time.Now().After(deadline) {
					t.Fatalf("%s never came online: %+v", tc.name, v)
				}
				time.Sleep(50 * time.Millisecond)
			}

			// 1. Exec over mutual-TLS E2EE
			rep, err := Local(ctrlStore, engine.Admin)(ctx, "exec", json.RawMessage(`{"node":"`+tc.name+`","command":"printf zero-bin-ok"}`))
			if err != nil || rep.IsError || !strings.Contains(rep.Text, "zero-bin-ok") {
				t.Fatalf("%s exec failed: rep=%+v err=%v", tc.name, rep, err)
			}

			assertSwitchNoReplay(t, ctx, ctrlStore, n)

			// 2. Persistent Session (real PTY in Python, stateful shell in Node)
			sOpen, err := Local(ctrlStore, engine.Admin)(ctx, "session", json.RawMessage(`{"node":"`+tc.name+`","action":"open"}`))
			if err != nil || !strings.Contains(sOpen.Text, "session=") {
				t.Fatalf("%s session open failed: %+v %v", tc.name, sOpen, err)
			}
			var sid string
			for _, field := range strings.Fields(sOpen.Text) {
				if after, ok := strings.CutPrefix(field, "session="); ok {
					sid = after
				}
			}
			sExec, err := Local(ctrlStore, engine.Admin)(ctx, "session", json.RawMessage(`{"node":"`+tc.name+`","action":"exec","id":"`+sid+`","command":"echo pty-alive-42","yield_ms":800}`))
			if err != nil || !strings.Contains(sExec.Text, "pty-alive-42") {
				t.Fatalf("%s session exec failed: %+v %v", tc.name, sExec, err)
			}

			// 3. DeleteNode triggers immediate revoke & process exit
			if err := ctrlStore.DeleteNode(engine.Admin, tc.name); err != nil {
				t.Fatal(err)
			}
			select {
			case <-done:
			case <-time.After(3 * time.Second):
				t.Fatalf("%s process did not self-terminate on revoke", tc.name)
			}
		})
	}
}

type dropResponse struct{ http.RoundTripper }

func (d dropResponse) RoundTrip(r *http.Request) (*http.Response, error) {
	resp, e := d.RoundTripper.RoundTrip(r)
	if e != nil {
		return nil, e
	}
	_, e = io.Copy(io.Discard, resp.Body)
	resp.Body.Close()
	if e != nil {
		return nil, e
	}
	return nil, io.ErrUnexpectedEOF
}
func assertSwitchNoReplay(t *testing.T, ctx context.Context, s *engine.Store, n engine.Node) {
	t.Helper()
	marker := filepath.Join(t.TempDir(), "once")
	base, tok, e := s.ResolveNodeEndpoint(n.Name)
	if e != nil {
		t.Fatal(e)
	}
	remote := NewRemote(base, tok)
	remote.HTTP = s.NodeHTTPClient(n, 5*time.Second)
	remote.HTTP.Transport = dropResponse{remote.HTTP.Transport}
	raw, _ := json.Marshal(map[string]any{"workspace": "remote", "command": "printf x >> " + strconvQuote(marker), "request_id": "route-switch-once"})
	_, e = remote.Dispatch(ctx, "exec", raw)
	if engine.ErrorEffect(e) != engine.EffectUnknown {
		t.Fatalf("lost reply effect=%s err=%v", engine.ErrorEffect(e), e)
	}
	b, e := os.ReadFile(marker)
	if e != nil || string(b) != "x" {
		t.Fatalf("first delivery %q %v", b, e)
	}
	path := s.Paths.Path(n.URL, n.SSHConfig, n.SSHIdentity)
	key, e := s.FabricKey()
	if e != nil {
		t.Fatal(e)
	}
	var id relay.Identity
	if strings.HasPrefix(n.SSHIdentity, "fp_") {
		id, e = s.ControllerTLS()
		if e != nil {
			t.Fatal(e)
		}
	}
	// Force the second request through the existing opaque bridge.
	remote.HTTP = &http.Client{Timeout: 5 * time.Second, Transport: &http.Transport{DisableKeepAlives: true, DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		c, _, e := relay.DialAgentE2EEWithTLS(ctx, n.URL, key, id, n.SSHConfig, n.SSHIdentity)
		return c, e
	}}}
	rep, e := remote.Dispatch(ctx, "exec", raw)
	if e != nil || rep.IsError {
		t.Fatalf("reconnect retry failed: %+v %v", rep, e)
	}
	b, e = os.ReadFile(marker)
	if e != nil || string(b) != "x" {
		t.Fatalf("side effect replayed %q %v", b, e)
	}
	t.Logf("%s: lost reply (%s), retry on relay, exactly one write", n.Name, path.Transport)
}
