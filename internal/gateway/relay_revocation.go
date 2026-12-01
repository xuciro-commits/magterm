package gateway

import (
	"context"
	"magterm/internal/engine"
	"sync"
	"time"
)

// Retry only authenticated, idempotent revocation controls, never previously
// delivered execution requests. A missing acknowledgment stays pending.
func RunRelayRevocations(ctx context.Context, s *engine.Store) {
	tick := time.NewTicker(2 * time.Second)
	defer tick.Stop()
	for {
		pending, e := s.DueRelayRevocations(time.Now())
		if e == nil {
			var wg sync.WaitGroup
			for _, r := range pending {
				wg.Add(1)
				go func(r engine.RelayRevocation) {
					defer wg.Done()
					c, stop := context.WithTimeout(ctx, 3*time.Second)
					defer stop()
					res, e := r.Device.Exchange(c, engine.CallbackRequest{ID: "revoke-link", Method: "REVOKE", Path: "/link"})
					if ctx.Err() == nil {
						_ = s.RecordRelayRevocation(r, e == nil && res.Status == 200, time.Now())
					}
				}(r)
			}
			wg.Wait()
		}
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}
