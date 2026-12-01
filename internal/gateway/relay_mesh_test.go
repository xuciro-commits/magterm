package gateway

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"os"
	"os/exec"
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
