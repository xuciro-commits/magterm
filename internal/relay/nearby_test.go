package relay

import (
	"context"
	"net"
	"os"
	"sync/atomic"
	"testing"
	"time"
)

func nearbyFixtureIdentity(t *testing.T) Identity {
	t.Helper()
	cert, key, _, _, e := GenerateP256PEM("magterm-nearby-test")
	if e != nil {
		t.Fatal(e)
	}
	id, e := IdentityFromPEM(cert, key)
	if e != nil {
		t.Fatal(e)
	}
	return id
}
func TestNearbySignedAddressHint(t *testing.T) {
	id := nearbyFixtureIdentity(t)
	other := nearbyFixtureIdentity(t)
	node := "nd_1234567890abcdef"
	query := nearbyQuery(node, 42)
	addr := "192.168.10.5:12345"
	c := signCandidateAddresses(node, id, []string{addr})
	answer := nearbyAnswer(query, node, c, net.ParseIP("192.168.10.5"), 12345)
	if got := readNearbyAnswer(answer, node, id.Fingerprint, 42); len(got) != 1 || got[0] != addr {
		t.Fatalf("verified address=%v packet bytes=%d", got, len(answer))
	}
	if got := readNearbyAnswer(answer, node, other.Fingerprint, 42); len(got) != 0 {
		t.Fatal("foreign identity accepted")
	}
	if got := readNearbyAnswer(answer, node, id.Fingerprint, 43); len(got) != 0 {
		t.Fatal("wrong query ID accepted")
	}
	if got := readNearbyAnswer(answer, "nd_0000000000000000", id.Fingerprint, 42); len(got) != 0 {
		t.Fatal("wrong device accepted")
	}
	tampered := *c
	tampered.Addresses = []string{"192.168.10.6:12345"}
	if got := readNearbyAnswer(nearbyAnswer(query, node, &tampered, net.ParseIP("192.168.10.5"), 12345), node, id.Fingerprint, 42); len(got) != 0 {
		t.Fatal("unsigned replacement address accepted")
	}
	// Validly signed address change by the same enrolled identity.
	moved := "192.168.10.8:23456"
	movedC := signCandidateAddresses(node, id, []string{moved})
	if got := readNearbyAnswer(nearbyAnswer(query, node, movedC, net.ParseIP("192.168.10.8"), 23456), node, id.Fingerprint, 42); len(got) != 1 || got[0] != moved {
		t.Fatalf("signed roam %v", got)
	}
	for i := 0; i < len(answer); i++ {
		if got := readNearbyAnswer(answer[:i], node, id.Fingerprint, 42); len(got) > 0 {
			t.Fatalf("accepted truncated packet at %d", i)
		}
	}
	malformed := append([]byte(nil), query...)
	malformed[12] = 0xc0
	malformed[13] = 12
	if _, _, _, ok := nearbyQuestion(malformed); ok {
		t.Fatal("compression cycle accepted")
	}
}
func TestNearbyRaceRefreshesStaleHint(t *testing.T) {
	d := PathDialer{hints: map[string]candidateCache{"device": {addresses: []string{"old"}, until: time.Now().Add(time.Minute), nearby: true}}}
	var count atomic.Int32
	src := pathSources{
		discover: func(context.Context) candidateCache { return candidateCache{} },
		nearby: func(context.Context) candidateCache {
			return candidateCache{addresses: []string{"new"}, until: time.Now().Add(time.Minute)}
		},
		direct: func(ctx context.Context, addr string) (net.Conn, error) {
			count.Add(1)
			if addr == "old" {
				return nil, &net.OpError{Op: "dial", Err: context.DeadlineExceeded}
			}
			a, b := net.Pipe()
			go func() { defer b.Close(); <-ctx.Done() }()
			return a, nil
		},
		relay:     func(ctx context.Context) (net.Conn, error) { <-ctx.Done(); return nil, ctx.Err() },
		headStart: time.After(150 * time.Millisecond),
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	c, e := d.race(ctx, "device", src)
	if e != nil {
		t.Fatal(e)
	}
	c.Close()
	if count.Load() != 2 || d.Last("device").Transport != "direct" {
		t.Fatalf("attempts=%d path=%+v", count.Load(), d.Last("device"))
	}
}

// Local multicast is optional in CI. Explicitly exercise actual mDNS on the
// developer host when requested; no real device data or service is exposed.
func TestNearbyLiveMulticast(t *testing.T) {
	if os.Getenv("MAGTERM_TEST_MDNS") != "1" {
		t.Skip("set MAGTERM_TEST_MDNS=1 for host multicast test")
	}
	if len(nearbyInterfaces()) == 0 {
		t.Fatal("no private multicast interface")
	}
	id := nearbyFixtureIdentity(t)
	node := "nd_6e65617262797473"
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var enabled atomic.Bool
	enabled.Store(true)
	go runNearbyResponder(ctx, NearbyOptions{Enabled: enabled.Load}, node, id, 34567)
	deadline := time.Now().Add(2 * time.Second)
	var got []string
	for time.Now().Before(deadline) {
		got = lookupNearby(ctx, node, id.Fingerprint)
		if len(got) > 0 {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if len(got) == 0 {
		t.Fatal("host multicast loopback unavailable")
	}
	t.Logf("real mDNS lookup: %v", got)
	enabled.Store(false)
	if got := lookupNearby(ctx, node, id.Fingerprint); len(got) != 0 {
		t.Fatalf("disabled responder advertised %v", got)
	}
}
