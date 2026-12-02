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

func TestMultipathAuthenticatedFallback(t *testing.T) {
	hub := NewHub()
	srv := httptest.NewServer(hub.HTTPHandler("test"))
	defer srv.Close()
	ctrl, err := LoadOrCreateFabricKey("")
	if err != nil {
		t.Fatal(err)
	}
	ep, err := LoadOrCreateFabricKey("")
	if err != nil {
		t.Fatal(err)
	}
	id, err := ep.TLSIdentity("test")
	if err != nil {
		t.Fatal(err)
	}
	stall, err := net.Listen("tcp4", "0.0.0.0:0")
	if err != nil {
		t.Fatal(err)
	}
	defer stall.Close()
	hints := signedCandidates(ep.NodeID, id, stall.Addr().(*net.TCPAddr).Port)
	if hints == nil {
		t.Skip("no private IPv4 interface")
	}
	pin := "pk_" + ep.PubHex
	if len(verifiedCandidates(ep.NodeID, pin, hints)) == 0 {
		t.Fatal("signature did not verify")
	}
	forged := *hints
	forged.Signature = strings.Repeat("00", 64)
	if len(verifiedCandidates(ep.NodeID, pin, &forged)) != 0 {
		t.Fatal("accepted forged candidates")
	}
	if len(verifiedCandidates("other-node", pin, hints)) != 0 {
		t.Fatal("accepted another node's candidates")
	}
	accepted := make(chan struct{}, 32)
	closed := make(chan struct{}, 32)
	go func() {
		for {
			c, e := stall.Accept()
			if e != nil {
				return
			}
			accepted <- struct{}{}
			go func() {
				defer c.Close()
				c.SetDeadline(time.Now().Add(4 * time.Second))
				_, _ = io.Copy(io.Discard, c)
				closed <- struct{}{}
			}()
		}
	}()
	ticket, _, err := SignJoinTicket(ctrl, srv.URL, "test", "owned", ep.PubHex, 0, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	var calls atomic.Int32
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = RunPersistentAgent(ctx, ep, ticket, "test", "test", "darwin", "arm64", time.Time{}, func(_ context.Context, c net.Conn) error {
			defer c.Close()
			b := make([]byte, 4)
			if _, e := io.ReadFull(c, b); e != nil {
				return e
			}
			calls.Add(1)
			_, e := c.Write(b)
			return e
		}, func() {})
	}()
	for {
		hub.mu.Lock()
		ag := hub.agents[ctrl.PubHex][ep.NodeID]
		if ag != nil {
			ag.info.Candidates = hints
		}
		hub.mu.Unlock()
		if ag != nil {
			break
		}
		select {
		case <-ctx.Done():
			t.Fatal("registration timeout")
		case <-time.After(10 * time.Millisecond):
		}
	}
	var d PathDialer
	start := time.Now()
	c, err := d.Dial(ctx, srv.URL, ctrl, Identity{}, ep.NodeID, pin)
	if err != nil {
		t.Fatal(err)
	}
	elapsed := time.Since(start)
	path := d.Path(srv.URL, ep.NodeID, pin)
	hostBlockedDirect := path.Fallback == "direct candidates failed"
	if path.Transport != "relay" || path.Fallback == "" || (!hostBlockedDirect && elapsed < 125*time.Millisecond) || elapsed > 3*time.Second {
		t.Fatalf("unexpected fallback: %+v %v", path, elapsed)
	}
	if _, err = c.Write([]byte("once")); err != nil {
		t.Fatal(err)
	}
	b, err := io.ReadAll(c)
	c.Close()
	if err != nil || string(b) != "once" || calls.Load() != 1 {
		t.Fatalf("response=%q err=%v calls=%d", b, err, calls.Load())
	}
	if !hostBlockedDirect {
		select {
		case <-accepted:
		default:
			t.Fatal("no real direct attempt")
		}
		select {
		case <-closed:
		case <-time.After(time.Second):
			t.Fatal("losing direct socket not closed")
		}
	}
	t.Logf("relay fallback after %v; one application request", elapsed)
	cancel()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("agent did not stop")
	}
}
