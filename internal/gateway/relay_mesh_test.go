package gateway

import (
	"context"
	"encoding/json"
	"net/http/httptest"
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
