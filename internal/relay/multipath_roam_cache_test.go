package relay

import (
	"context"
	"errors"
	"io"
	"net"
	"sync/atomic"
	"testing"
	"time"
)

func TestMultipathStaleRelayDoesNotOverwriteVerifiedNearbyCache(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()

	var d PathDialer
	var deadAttempts, freshAttempts atomic.Int32

	makeEchoConn := func() (net.Conn, error) {
		a, b := net.Pipe()
		go func() {
			defer b.Close()
			_, _ = io.Copy(b, b)
		}()
		return a, nil
	}

	gate1 := make(chan time.Time)
	sources1 := pathSources{
		discover: func(context.Context) candidateCache {
			time.Sleep(15 * time.Millisecond)
			return candidateCache{addresses: []string{"10.0.0.8:4100"}, until: time.Now().Add(15 * time.Second)}
		},
		nearby: func(context.Context) candidateCache {
			time.Sleep(5 * time.Millisecond)
			return candidateCache{addresses: []string{"192.168.1.22:4100"}, until: time.Now().Add(15 * time.Second)}
		},
		direct: func(_ context.Context, addr string) (net.Conn, error) {
			if addr == "10.0.0.8:4100" {
				deadAttempts.Add(1)
				time.Sleep(40 * time.Millisecond)
				return nil, errors.New("stale pre-roam IP unreachable")
			}
			freshAttempts.Add(1)
			time.Sleep(30 * time.Millisecond)
			return makeEchoConn()
		},
		relay: func(context.Context) (net.Conn, error) {
			return nil, errors.New("relay offline")
		},
		headStart: gate1,
	}

	c1, err := d.race(ctx, "gw\nnd_1\nfp_1", sources1)
	if err != nil {
		t.Fatalf("first roam dial failed unexpectedly: %v", err)
	}
	_ = c1.Close()

	freshAttempts.Store(0)
	deadAttempts.Store(0)
	var secondDiscoveryTriggered atomic.Bool
	gate2 := make(chan time.Time)
	sources2 := pathSources{
		discover: func(context.Context) candidateCache {
			secondDiscoveryTriggered.Store(true)
			return candidateCache{}
		},
		nearby: func(context.Context) candidateCache {
			secondDiscoveryTriggered.Store(true)
			return candidateCache{}
		},
		direct: func(_ context.Context, addr string) (net.Conn, error) {
			if addr == "10.0.0.8:4100" {
				deadAttempts.Add(1)
				return nil, errors.New("stale pre-roam IP unreachable")
			}
			freshAttempts.Add(1)
			return makeEchoConn()
		},
		relay: func(context.Context) (net.Conn, error) {
			return nil, errors.New("relay offline")
		},
		headStart: gate2,
	}

	c2, err := d.race(ctx, "gw\nnd_1\nfp_1", sources2)
	if err == nil {
		_ = c2.Close()
	}
	if freshAttempts.Load() == 0 || secondDiscoveryTriggered.Load() {
		t.Fatalf("stale relay discovery overwrote fresh nearby cache: freshAttempts=%d deadAttempts=%d rediscovered=%v err=%v",
			freshAttempts.Load(), deadAttempts.Load(), secondDiscoveryTriggered.Load(), err)
	}
}
