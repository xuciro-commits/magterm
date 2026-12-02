package relay

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestSharedCandidateDiscovery(t *testing.T) {
	var d PathDialer
	var calls atomic.Int32
	release := make(chan struct{})
	source := func(ctx context.Context) candidateCache {
		calls.Add(1)
		select {
		case <-release:
			return candidateCache{addresses: []string{"fixture"}}
		case <-ctx.Done():
			return candidateCache{}
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	first, stopFirst := context.WithCancel(ctx)
	defer stopFirst()
	var wg sync.WaitGroup
	for i := 0; i < 20; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			c := ctx
			if i == 0 {
				c = first
			}
			got := d.sharedDiscovery(c, "same-identity", source)
			if i != 0 && (len(got.addresses) != 1 || got.addresses[0] != "fixture") {
				t.Errorf("waiter %d lost discovery", i)
			}
		}(i)
	}
	for {
		d.mu.Lock()
		f := d.discoveries["same-identity"]
		ready := f != nil && f.waiters == 20
		d.mu.Unlock()
		if ready {
			break
		}
		select {
		case <-ctx.Done():
			t.Fatal("waiters not joined")
		case <-time.After(time.Millisecond):
		}
	}
	stopFirst()
	close(release)
	wg.Wait()
	if calls.Load() != 1 {
		t.Fatalf("20 concurrent waiters invoked %d discoveries", calls.Load())
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if len(d.discoveries) != 0 {
		t.Fatal("completed discovery retained")
	}
}
