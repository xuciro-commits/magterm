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

func TestPathRaceMemoryFaults(t *testing.T) {
	for _, scenario := range []string{"direct-first", "relay-fallback", "relay-fails-direct-recovers", "cancel"} {
		t.Run(scenario, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			var d PathDialer
			gate := make(chan time.Time, 1)
			directEntered, relayEntered, directClosed := make(chan struct{}), make(chan struct{}), make(chan struct{})
			directRelease, relayRelease := make(chan struct{}), make(chan struct{})
			var directCalls, relayCalls atomic.Int32
			// The opposite ends count application bytes, rather than mocking a success.
			newPipe := func(count *atomic.Int32) (net.Conn, error) {
				a, b := net.Pipe()
				go func() {
					defer b.Close()
					buf := make([]byte, 4)
					if _, e := io.ReadFull(b, buf); e == nil {
						count.Add(1)
						_, _ = b.Write(buf)
					}
				}()
				return a, nil
			}
			sources := pathSources{
				discover: func(context.Context) candidateCache {
					return candidateCache{addresses: []string{"signed-address"}, until: time.Now().Add(time.Minute)}
				},
				direct: func(ctx context.Context, _ string) (net.Conn, error) {
					close(directEntered)
					select {
					case <-directRelease:
						return newPipe(&directCalls)
					case <-ctx.Done():
						close(directClosed)
						return nil, ctx.Err()
					}
				},
				relay: func(ctx context.Context) (net.Conn, error) {
					close(relayEntered)
					select {
					case <-relayRelease:
						if scenario == "relay-fails-direct-recovers" {
							return nil, errors.New("relay unavailable")
						}
						return newPipe(&relayCalls)
					case <-ctx.Done():
						return nil, ctx.Err()
					}
				},
				headStart: gate,
			}
			type result struct {
				c net.Conn
				e error
			}
			resultCh := make(chan result, 1)
			go func() { c, e := d.race(ctx, "key", sources); resultCh <- result{c, e} }()
			select {
			case <-directEntered:
			case <-ctx.Done():
				t.Fatal("direct not attempted")
			}
			switch scenario {
			case "direct-first":
				close(directRelease)
			case "cancel":
				cancel()
			default:
				gate <- time.Now()
				select {
				case <-relayEntered:
				case <-ctx.Done():
					t.Fatal("relay not attempted")
				}
				close(relayRelease)
				if scenario == "relay-fails-direct-recovers" {
					close(directRelease)
				}
			}
			r := <-resultCh
			if scenario == "cancel" {
				if r.e == nil || r.c != nil {
					t.Fatalf("cancelled race returned a connection")
				}
				select {
				case <-directClosed:
				case <-time.After(time.Second):
					t.Fatal("direct did not cancel")
				}
				return
			}
			if r.e != nil {
				t.Fatal(r.e)
			}
			defer r.c.Close()
			r.c.SetDeadline(time.Now().Add(time.Second))
			if _, e := r.c.Write([]byte("once")); e != nil {
				t.Fatal(e)
			}
			b := make([]byte, 4)
			if _, e := io.ReadFull(r.c, b); e != nil || string(b) != "once" {
				t.Fatalf("reply=%s err=%v", b, e)
			}
			want := "direct"
			if scenario == "relay-fallback" {
				want = "relay"
				select {
				case <-directClosed:
				case <-ctx.Done():
					t.Fatal("loser not cancelled")
				}
			}
			if got := d.Last("key").Transport; got != want {
				t.Fatalf("path %s want %s", got, want)
			}
			if directCalls.Load()+relayCalls.Load() != 1 {
				t.Fatal("duplicated application delivery")
			}
			if scenario == "direct-first" {
				select {
				case <-relayEntered:
					t.Fatal("relay launched before head-start gate")
				default:
				}
			}
		})
	}
}

func TestLateRelayHintCannotOverwriteAuthenticatedWinner(t *testing.T) {
	var d PathDialer
	late := make(chan struct{})
	finished := make(chan struct{})
	var fresh, dead atomic.Int32
	src := pathSources{
		discover: func(context.Context) candidateCache {
			<-late
			defer close(finished)
			return candidateCache{addresses: []string{"dead"}, until: time.Now().Add(time.Minute)}
		},
		nearby: func(context.Context) candidateCache {
			return candidateCache{addresses: []string{"fresh"}, until: time.Now().Add(time.Minute)}
		},
		direct: func(ctx context.Context, addr string) (net.Conn, error) {
			if addr == "dead" {
				dead.Add(1)
				return nil, errors.New("dead")
			}
			fresh.Add(1)
			a, b := net.Pipe()
			b.Close()
			return a, nil
		},
		relay:     func(context.Context) (net.Conn, error) { return nil, errors.New("relay down") },
		headStart: time.After(150 * time.Millisecond),
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	c, e := d.race(ctx, "roam", src)
	if e != nil {
		t.Fatal(e)
	}
	c.Close()
	close(late)
	<-finished
	// Explicitly let any late discovery goroutine finish. The next dial must
	// try the previously authenticated winner, not wait out a stale hint.
	src.discover = func(context.Context) candidateCache { return candidateCache{} }
	src.nearby = func(context.Context) candidateCache { return candidateCache{} }
	c, e = d.race(ctx, "roam", src)
	if e != nil {
		t.Fatal(e)
	}
	c.Close()
	if fresh.Load() != 2 || dead.Load() != 0 {
		t.Fatalf("fresh=%d dead=%d", fresh.Load(), dead.Load())
	}
}
