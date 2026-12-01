package relay

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http/httptest"
	"sync"
	"testing"
	"time"
)

func TestRelayConnectionCapacity(t *testing.T) {
	const count = 128
	hub := NewHubWithCapacity(count)
	srv := httptest.NewServer(hub.HTTPHandler("test"))
	defer srv.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	var wg sync.WaitGroup
	clients := make([]net.Conn, count)
	errs := make([]error, count)
	start := time.Now()
	for i := range clients {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			clients[i], errs[i] = dialUpgradeWithHeaders(ctx, srv.URL, "/v2/agent", "magterm-agent", nil)
		}(i)
	}
	wg.Wait()
	defer func() {
		for _, c := range clients {
			if c != nil {
				c.Close()
			}
		}
	}()
	for _, e := range errs {
		if e != nil {
			t.Fatal(e)
		}
	}
	if hub.ConnectionCount() != count {
		t.Fatal(hub.ConnectionCount())
	}
	t.Logf("%d concurrent control handshakes in %s", count, time.Since(start))
	if c, e := dialUpgradeWithHeaders(ctx, srv.URL, "/v2/agent", "magterm-agent", nil); e == nil {
		c.Close()
		t.Fatal("capacity exceeded")
	}
	for _, c := range clients {
		c.Close()
	}
	until := time.Now().Add(3 * time.Second)
	for hub.ConnectionCount() > 0 && time.Now().Before(until) {
		time.Sleep(10 * time.Millisecond)
	}
	if n := hub.ConnectionCount(); n != 0 {
		t.Fatal("connection slots leaked", n)
	}
}

// Registered, authenticated agents and encrypted streams, not just sockets.
func TestRelayAuthenticatedFleet(t *testing.T) {
	const count = 128
	h := NewHub()
	srv := httptest.NewServer(h.HTTPHandler("test"))
	defer srv.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	ctrl, e := LoadOrCreateFabricKey("")
	if e != nil {
		t.Fatal(e)
	}
	keys := make([]FabricKey, count)
	tickets := make([]string, count)
	for i := range keys {
		keys[i], e = LoadOrCreateFabricKey("")
		if e != nil {
			t.Fatal(e)
		}
		tickets[i], _, e = SignJoinTicket(ctrl, srv.URL, "test", "owned", keys[i].PubHex, 0, time.Hour)
		if e != nil {
			t.Fatal(e)
		}
	}
	var wg sync.WaitGroup
	defer func() { cancel(); wg.Wait() }()
	start := time.Now()
	for i := range keys {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			_ = RunPersistentAgent(ctx, keys[i], tickets[i], "fixture", "fixture", "linux", "arm64", time.Time{}, func(_ context.Context, c net.Conn) error {
				defer c.Close()
				b := make([]byte, 32)
				n, e := c.Read(b)
				if e != nil {
					return e
				}
				_, e = c.Write(b[:n])
				return e
			}, nil)
		}(i)
	}
	for h.TotalOnlineAgents() != count {
		if ctx.Err() != nil {
			t.Fatal("registration timeout", h.TotalOnlineAgents())
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Logf("%d authenticated agents registered in %s", count, time.Since(start))
	var work sync.WaitGroup
	errs := make(chan error, 32)
	start = time.Now()
	for i := 0; i < 32; i++ {
		work.Add(1)
		go func(i int) {
			defer work.Done()
			c, _, e := DialAgentE2EE(ctx, srv.URL, ctrl, keys[i].NodeID, keys[i].PublicKeyID)
			if e != nil {
				errs <- e
				return
			}
			defer c.Close()
			_ = c.SetDeadline(time.Now().Add(3 * time.Second))
			if _, e = c.Write([]byte("roundtrip")); e != nil {
				errs <- e
				return
			}
			b := make([]byte, 9)
			_, e = io.ReadFull(c, b)
			if e != nil {
				errs <- e
				return
			}
			if string(b) != "roundtrip" {
				errs <- errors.New("payload mismatch")
			}
		}(i)
	}
	work.Wait()
	close(errs)
	for e := range errs {
		t.Fatal(e)
	}
	t.Logf("32 parallel E2EE roundtrips in %s", time.Since(start))
	cancel()
	wg.Wait()
	until := time.Now().Add(2 * time.Second)
	for h.ConnectionCount() > 0 && time.Now().Before(until) {
		time.Sleep(10 * time.Millisecond)
	}
	if h.ConnectionCount() != 0 {
		t.Fatal("connection leak", h.ConnectionCount())
	}
}
