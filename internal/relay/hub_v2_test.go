package relay

import (
	"context"
	"io"
	"net"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestPersistentGatewayV2DiscoveryStreamAndRevoke(t *testing.T) {
	hub := NewHub()
	var sawPlaintext atomic.Bool
	hub.OnRawBytes = func(_, _ string, raw []byte) {
		if strings.Contains(string(raw), "SECRET_PAYLOAD_V2") {
			sawPlaintext.Store(true)
		}
	}
	srv := httptest.NewServer(hub.HTTPHandler("test"))
	defer srv.Close()

	ctrlKey, err := LoadOrCreateFabricKey("")
	if err != nil {
		t.Fatal(err)
	}
	epKey, err := LoadOrCreateFabricKey("")
	if err != nil {
		t.Fatal(err)
	}

	ticketStr, _, err := SignJoinTicket(ctrlKey, srv.URL, "gw_test", "owned", epKey.PubHex, 0, time.Hour)
	if err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var revokedCalled atomic.Bool
	doneCh := make(chan struct{})
	go func() {
		defer close(doneCh)
		_ = RunPersistentAgent(
			ctx,
			epKey,
			ticketStr,
			"张工的办公电脑",
			"zhang-macbook.local",
			"darwin",
			"arm64",
			time.Time{},
			func(_ context.Context, c net.Conn) error {
				defer c.Close()
				buf := make([]byte, 256)
				n, rErr := c.Read(buf)
				if rErr != nil {
					return rErr
				}
				_, wErr := c.Write([]byte("ACK:" + string(buf[:n])))
				return wErr
			},
			func() { revokedCalled.Store(true) },
		)
	}()

	// 1. Controller discovers self-named Endpoint on Public Gateway
	var found []AgentView
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		list, _, lErr := ListGatewayAgents(ctx, srv.URL, ctrlKey)
		if lErr == nil && len(list) == 1 {
			found = list
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	if len(found) != 1 || found[0].Name != "张工的办公电脑" || found[0].NodeID != epKey.NodeID {
		t.Fatalf("unexpected discovered agents: %+v", found)
	}

	// 2. Controller opens on-demand E2EE stream through Gateway -> Endpoint -> Gateway -> Controller
	stream, _, err := DialAgentE2EE(ctx, srv.URL, ctrlKey, found[0].NodeID, found[0].EPPubKeyID)
	if err != nil {
		t.Fatalf("DialAgentE2EE: %v", err)
	}
	if _, err := stream.Write([]byte("SECRET_PAYLOAD_V2")); err != nil {
		t.Fatal(err)
	}
	reply, err := io.ReadAll(stream)
	_ = stream.Close()
	if err != nil || string(reply) != "ACK:SECRET_PAYLOAD_V2" {
		t.Fatalf("unexpected stream reply: %q err=%v", string(reply), err)
	}
	if sawPlaintext.Load() {
		t.Fatal("gateway observed plaintext over E2EE v2 bridge!")
	}

	// 3. Controller revokes Endpoint via Gateway
	if err := RevokeGatewayAgent(ctx, srv.URL, ctrlKey, found[0].NodeID); err != nil {
		t.Fatalf("RevokeGatewayAgent: %v", err)
	}
	select {
	case <-doneCh:
	case <-time.After(3 * time.Second):
		t.Fatal("expected agent loop to exit immediately on revoke")
	}
	if !revokedCalled.Load() {
		t.Fatal("expected onRevoke callback to fire")
	}
}

// Revocation must not wake an observer with the old online snapshot (9d7e332).
// Check the notification boundary synchronously rather than relying on timing.
func TestRevokeNotificationAfterOnlineRemoval(t *testing.T) {
	h := NewHub()
	a := &liveAgent{info: AgentRegistration{NodeID: "node-a"}}
	h.registerAgent("owner-a", a)
	rev, notify := h.snapshotV2Rev()
	h.markAgentRevoked("owner-a", "node-a")
	select {
	case <-notify:
		t.Fatal("revocation notified before online removal")
	default:
	}
	if got, _ := h.snapshotV2Rev(); got != rev {
		t.Fatal("premature revision")
	}
	h.unregisterAgent("owner-a", "node-a", a)
	select {
	case <-notify:
	default:
		t.Fatal("online removal did not notify")
	}
	if got, _ := h.snapshotV2Rev(); got != rev+1 {
		t.Fatal("revision not advanced exactly once", got, rev)
	}
	if len(h.listAgents("owner-a")) != 0 {
		t.Fatal("revoked agent still listed")
	}
	h.unregisterAgent("owner-a", "node-a", a)
	if got, _ := h.snapshotV2Rev(); got != rev+1 {
		t.Fatal("duplicate removal advanced revision")
	}
}
