package gateway

import (
	"context"
	"encoding/json"
	"os/exec"
	"strings"
	"testing"
	"time"

	"magterm/internal/engine"
)

func TestEmbeddedRelayPkPinWithPythonAndNodeNoSSHInvite(t *testing.T) {
	ctrlStore, err := engine.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer ctrlStore.Close()
	adminTok, _ := ctrlStore.AdminToken()

	emb := NewEmbeddedRelay(ctrlStore.Dir)
	defer emb.Close()
	st, err := emb.Configure(true, 0, "127.0.0.1")
	if err != nil {
		t.Fatal(err)
	}
	if !st.Enabled || !strings.Contains(st.URL, "#pk_") {
		t.Fatalf("expected #pk_ pinned embedded relay URL, got %+v", st)
	}

	ctrlGW := Server{Store: ctrlStore, AdminToken: adminTok, EmbeddedRelay: emb}

	for _, tc := range []struct {
		name, key, bin string
	}{
		{"emb-py", "python_cmd", "python3"},
		{"emb-node", "node_cmd", "node"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := exec.LookPath(tc.bin); err != nil {
				t.Skipf("%s not installed", tc.bin)
			}
			minted, err := ctrlGW.MintRelayJoinWithRole(engine.Admin, tc.name, tc.name, "terminal", "embedded", "")
			if err != nil {
				t.Fatal(err)
			}
			scriptCmd, _ := minted[tc.key].(string)
			ctx, cancel := context.WithTimeout(context.Background(), 12*time.Second)
			defer cancel()
			cmd := exec.CommandContext(ctx, "/bin/sh", "-c", scriptCmd)
			if err := cmd.Start(); err != nil {
				t.Fatal(err)
			}
			defer func() {
				_ = cmd.Process.Kill()
				_ = cmd.Wait()
			}()

			var online bool
			for i := 0; i < 60; i++ {
				snap, sErr := ctrlGW.buildTopology(ctx, engine.Admin, "http://127.0.0.1:18780")
				if sErr == nil {
					for _, d := range snap.Devices {
						if d.Name == tc.name && d.Online {
							online = true
							break
						}
					}
				}
				if online {
					break
				}
				time.Sleep(60 * time.Millisecond)
			}
			if !online {
				t.Fatalf("%s did not come online via #pk_ embedded relay", tc.name)
			}

			rep, err := Local(ctrlStore, engine.Admin)(ctx, "exec", json.RawMessage(`{"node":"`+tc.name+`","command":"printf emb-ok-`+tc.name+`"}`))
			if err != nil || rep.IsError || !strings.Contains(rep.Text, "emb-ok-"+tc.name) {
				t.Fatalf("exec over #pk_ embedded relay failed: rep=%+v err=%v", rep, err)
			}
			_ = ctrlStore.DeleteNode(engine.Admin, tc.name)
		})
	}
}

func TestExecutionGatewayOverRelayWithChildDevicesAndRoutedExec(t *testing.T) {
	if _, err := exec.LookPath("python3"); err != nil {
		t.Skip("python3 not installed")
	}

	ctrlStore, err := engine.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer ctrlStore.Close()
	adminTok, _ := ctrlStore.AdminToken()

	emb := NewEmbeddedRelay(ctrlStore.Dir)
	defer emb.Close()
	st, err := emb.Configure(true, 0, "127.0.0.1")
	if err != nil {
		t.Fatal(err)
	}
	_ = ctrlStore.SetRelayAddress(st.URL)
	ctrlGW := Server{Store: ctrlStore, AdminToken: adminTok, EmbeddedRelay: emb}

	// 1. Mint an Execution Gateway invitation (role="gateway") and bring up remote Home Gateway over E2EE Relay
	gwMinted, err := ctrlGW.MintRelayJoinWithRole(engine.Admin, "home-gw", "家里网关", "gateway", st.URL, "")
	if err != nil {
		t.Fatal(err)
	}
	bundleStr, _ := gwMinted["bundle"].(string)
	gwJB, _, _, err := DecodeJoinBundle(bundleStr)
	if err != nil {
		t.Fatal(err)
	}

	homeStore, err := engine.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer homeStore.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	go func() {
		_ = ServeRelayBundle(ctx, homeStore, gwJB, nil)
	}()

	gwNode, _ := ctrlStore.Node("home-gw")
	if !gwNode.IsGateway() {
		t.Fatal("expected home-gw IsGateway() == true")
	}
	var gwOnline bool
	for i := 0; i < 60; i++ {
		if ctrlStore.ProbeOneNode(ctx, gwNode).Online {
			gwOnline = true
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if !gwOnline {
		t.Fatal("home-gw failed to come online")
	}

	// 2. Mint a no-SSH child invitation ON home-gw (for LAN child device "nas-box") via Controller's child-gateway proxy!
	rem, err := ctrlGW.childGateway(engine.Admin, "home-gw")
	if err != nil {
		t.Fatal(err)
	}
	reqRaw, _ := json.Marshal(map[string]string{"name": "nas-box", "label": "家里 NAS", "relay": st.URL})
	childRaw, err := rem.Request(ctx, "POST", "/api/v1/relay/join", strings.NewReader(string(reqRaw)))
	if err != nil {
		t.Fatalf("mint child invite on home-gw: %v", err)
	}
	var childMinted map[string]any
	_ = json.Unmarshal(childRaw, &childMinted)
	pyCmd, _ := childMinted["python_cmd"].(string)

	cmd := exec.CommandContext(ctx, "/bin/sh", "-c", pyCmd)
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
	}()

	// 3. Verify Controller's /api/v1/topology discovers child route "home-gw/nas-box" online!
	var childOnline bool
	for i := 0; i < 60; i++ {
		snap, sErr := ctrlGW.buildTopology(ctx, engine.Admin, "http://127.0.0.1:18780")
		if sErr == nil {
			for _, r := range snap.Routed {
				if r.Name == "home-gw/nas-box" && r.Online {
					childOnline = true
					break
				}
			}
		}
		if childOnline {
			break
		}
		time.Sleep(60 * time.Millisecond)
	}
	if !childOnline {
		t.Fatal("expected child device home-gw/nas-box to appear online in topology.Routed")
	}

	// 4. Verify 2-hop MCP tool execution: Controller -> #pk_ Relay -> home-gw -> #pk_ Relay -> nas-box!
	nodesRep, err := Local(ctrlStore, engine.Admin)(ctx, "nodes", nil)
	if err != nil || !strings.Contains(nodesRep.Text, "node=home-gw/nas-box") {
		t.Fatalf("expected nodes() to list home-gw/nas-box, got: %s (err=%v)", nodesRep.Text, err)
	}
	execRep, err := Local(ctrlStore, engine.Admin)(ctx, "exec", json.RawMessage(`{"node":"home-gw/nas-box","command":"printf two-hop-nas-ok"}`))
	if err != nil || execRep.IsError || !strings.Contains(execRep.Text, "two-hop-nas-ok") || !strings.Contains(execRep.Text, "node=home-gw/nas-box") {
		t.Fatalf("2-hop routed exec failed: rep=%+v err=%v", execRep, err)
	}
	assertTaskContract(t, ctx, ctrlStore, "home-gw/nas-box", "remote")
	assertExecutionOwnership(t, ctx, ctrlStore, "home-gw/nas-box")
	assertPortPreview(t, ctrlStore, "home-gw/nas-box", func() {
		if e := homeStore.DeleteNode(engine.Admin, "nas-box"); e != nil {
			t.Fatal(e)
		}
	})
}
