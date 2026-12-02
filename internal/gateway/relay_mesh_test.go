package gateway

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httptrace"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"magterm/internal/engine"
	"magterm/internal/relay"
)

func hostAllowsPrivateSelfDial() bool {
	ln, err := net.Listen("tcp4", "0.0.0.0:0")
	if err != nil {
		return false
	}
	defer ln.Close()
	addrs := relay.LocalPrivateAddresses(ln.Addr().(*net.TCPAddr).Port)
	if len(addrs) == 0 {
		return false
	}
	for _, addr := range addrs {
		okCh := make(chan bool, 1)
		go func() {
			c, e := ln.Accept()
			if e != nil {
				okCh <- false
				return
			}
			defer c.Close()
			_ = c.SetDeadline(time.Now().Add(300 * time.Millisecond))
			var b [4]byte
			if _, rErr := io.ReadFull(c, b[:]); rErr != nil {
				okCh <- false
				return
			}
			_, wErr := c.Write([]byte("pong"))
			okCh <- (wErr == nil)
		}()
		c, dErr := net.DialTimeout("tcp4", addr, 250*time.Millisecond)
		if dErr != nil {
			_ = ln.Close()
			return false
		}
		_ = c.SetDeadline(time.Now().Add(300 * time.Millisecond))
		_, wErr := c.Write([]byte("ping"))
		var reply [4]byte
		_, rErr := io.ReadFull(c, reply[:])
		_ = c.Close()
		srvOK := <-okCh
		if wErr != nil || rErr != nil || !srvOK || string(reply[:]) != "pong" {
			return false
		}
	}
	return true
}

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
		if v.Online && (v.Path.Transport == "direct" || !hostAllowsPrivateSelfDial()) {
			t.Logf("native path: %+v", v.Path)
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("relay node never established direct path: %+v", v)
		}
		time.Sleep(50 * time.Millisecond)
	}

	assertNativeConnectionReuse(t, ctx, ctrlStore, n)
	assertMixedRelayLanes(t, ctx, ctrlStore, n)
	assertTaskContract(t, ctx, ctrlStore, n.Name, "remote")

	// Execute real command across double-NAT E2EE Relay
	rep, err := Local(ctrlStore, engine.Admin)(ctx, "exec", json.RawMessage(`{"node":"home-mac","command":"printf hello-e2ee-home"}`))
	if err != nil || rep.IsError || !strings.Contains(rep.Text, "hello-e2ee-home") {
		t.Fatalf("exec over relay failed: rep=%+v err=%v", rep, err)
	}

	assertSwitchNoReplay(t, ctx, ctrlStore, n)
	assertExecutionOwnership(t, ctx, ctrlStore, n.Name)
	assertPortPreview(t, ctrlStore, n.Name)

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
				if v.Online && (v.Path.Transport == "direct" || !hostAllowsPrivateSelfDial()) {
					t.Logf("%s path: %+v", tc.name, v.Path)
					break
				}
				if time.Now().After(deadline) {
					t.Fatalf("%s never established direct path: %+v", tc.name, v)
				}
				time.Sleep(50 * time.Millisecond)
			}

			// 1. Exec over mutual-TLS E2EE
			rep, err := Local(ctrlStore, engine.Admin)(ctx, "exec", json.RawMessage(`{"node":"`+tc.name+`","command":"printf zero-bin-ok"}`))
			if err != nil || rep.IsError || !strings.Contains(rep.Text, "zero-bin-ok") {
				t.Fatalf("%s exec failed: rep=%+v err=%v", tc.name, rep, err)
			}

			call := func(tool string, v map[string]any) ToolReply {
				t.Helper()
				v["node"] = tc.name
				b, _ := json.Marshal(v)
				r, e := Local(ctrlStore, engine.Admin)(ctx, tool, b)
				if e != nil {
					t.Fatal(e)
				}
				return r
			}
			first := call("exec", map[string]any{"command": "printf first", "request_id": "collision"})
			if first.IsError || !strings.Contains(first.Text, "first") {
				t.Fatal(first.Text)
			}
			for _, v := range []struct {
				tool string
				args map[string]any
			}{
				{"exec", map[string]any{"command": "printf second", "request_id": "collision"}},
				{"session", map[string]any{"action": "open", "request_id": "collision", "command": "pwd"}},
			} {
				r := call(v.tool, v.args)
				if !r.IsError || r.Effect != engine.EffectNone {
					t.Fatalf("collision: %+v", r)
				}
			}
			marker := filepath.Join(t.TempDir(), "must-not-exist")
			bad := call("exec", map[string]any{"command": "touch " + strconvQuote(marker), "stdin_base64": "!bad!", "request_id": "bad-stdin"})
			if !bad.IsError || bad.Effect != engine.EffectNone {
				t.Fatalf("invalid stdin: %+v", bad)
			}
			if _, e := os.Stat(marker); !os.IsNotExist(e) {
				t.Fatal("invalid stdin launched process")
			}
			bad = call("exec", map[string]any{"argv": []string{}, "request_id": "bad-argv"})
			if !bad.IsError || bad.Effect != engine.EffectNone {
				t.Fatalf("invalid argv: %+v", bad)
			}
			ok := call("exec", map[string]any{"command": "printf recovered", "request_id": "bad-argv"})
			if ok.IsError || !strings.Contains(ok.Text, "recovered") {
				t.Fatalf("prelaunch key poisoned: %+v", ok)
			}
			ok = call("exec", map[string]any{"command": "true", "stdin": strings.Repeat("x", 256<<10), "request_id": "early-exit"})
			if ok.IsError || !strings.Contains(ok.Text, "exit=0") {
				t.Fatalf("early exit with stdin: %+v", ok)
			}

			assertExecutionOwnership(t, ctx, ctrlStore, n.Name)
			assertSwitchNoReplay(t, ctx, ctrlStore, n)
			assertPortPreview(t, ctrlStore, n.Name)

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

func assertNativeConnectionReuse(t *testing.T, ctx context.Context, store *engine.Store, n engine.Node) {
	t.Helper()
	// Count actual connections acquired by independent clients from the
	// shared store. Runtime reads have no execution side effect.
	var fresh, reused atomic.Int32
	traced := httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{GotConn: func(i httptrace.GotConnInfo) {
		if i.Reused {
			reused.Add(1)
		} else {
			fresh.Add(1)
		}
	}})
	base, tok, e := store.ResolvePinnedNodeEndpoint(n)
	if e != nil {
		t.Fatal(e)
	}
	start := time.Now()
	for i := 0; i < 100; i++ {
		remote := NewRemote(base, tok)
		remote.HTTP = store.NodeHTTPClient(n, 5*time.Second)
		if _, e = remote.Request(traced, http.MethodGet, "/api/v1/runtime", nil); e != nil {
			t.Fatal(e)
		}
	}
	t.Logf("100 authenticated runtime calls: new=%d reused=%d elapsed=%s", fresh.Load(), reused.Load(), time.Since(start))
	if fresh.Load() > 2 || reused.Load() < 98 {
		t.Fatal("shared pool failed to reuse connection")
	}

}

// Exercise the actual authenticated HTTP lanes with the endpoint's full
// 16-process capacity occupied. Control reads must still complete and observe
// running work; the execution lane must return every distinct marker.
func assertMixedRelayLanes(t *testing.T, ctx context.Context, store *engine.Store, n engine.Node) {
	t.Helper()
	ctx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	base, tok, e := store.ResolvePinnedNodeEndpoint(n)
	if e != nil {
		t.Fatal(e)
	}
	var execNew, controlNew atomic.Int32
	makeRemote := func() *Remote { r := NewRemote(base, tok); r.HTTP = store.NodeHTTPClient(n, 7*time.Second); return &r }
	traced := func(count *atomic.Int32) context.Context {
		return httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{GotConn: func(i httptrace.GotConnInfo) {
			if !i.Reused {
				count.Add(1)
			}
		}})
	}
	errs := make(chan error, 64)
	var wg sync.WaitGroup
	wg.Add(16)
	for i := range 16 {
		go func() {
			defer wg.Done()
			marker := fmt.Sprintf("MIXED_LANE_%02d", i)
			raw, _ := json.Marshal(map[string]any{"workspace": "remote", "command": "sleep 2; printf " + marker, "timeout_s": 6, "yield_ms": 6000})
			rep, e := makeRemote().Dispatch(traced(&execNew), "exec", raw)
			if e != nil || rep.IsError || !strings.Contains(rep.Text, marker) || !strings.Contains(rep.Text, "exit=0") {
				errs <- fmt.Errorf("execution %d: %s %v", i, rep.Text, e)
			}
		}()
	}
	// Wait for the actual runtime, not a sleep, before fanning out control.
	active := func() (int, error) {
		raw, e := makeRemote().Request(traced(&controlNew), http.MethodGet, "/api/v1/runtime", nil)
		if e != nil {
			return 0, e
		}
		var v engine.RuntimeSummary
		e = json.Unmarshal(raw, &v)
		return v.ActiveJobs, e
	}
	seen := 0
	for ctx.Err() == nil {
		x, e := active()
		if e != nil {
			errs <- e
			break
		}
		seen = max(seen, x)
		if x >= 8 {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	var overlap atomic.Int32
	wg.Add(16)
	for range 16 {
		go func() {
			defer wg.Done()
			x, e := active()
			if e != nil {
				errs <- e
				return
			}
			if x > 0 {
				overlap.Add(1)
			}
		}()
	}
	wg.Wait()
	close(errs)
	for e := range errs {
		t.Error(e)
	}
	if seen < 8 || overlap.Load() == 0 {
		t.Fatalf("control did not overlap execution: observed=%d control=%d", seen, overlap.Load())
	}
	t.Logf("mixed authenticated lanes: 16 executions, 16 controls, overlapping controls=%d, new execution connections=%d, new control connections=%d", overlap.Load(), execNew.Load(), controlNew.Load())
}
