package gateway

import (
	"context"
	"magterm/internal/engine"
)

// An RPC gets identity from the actual authenticated dispatch, never from
// downstream payload fields or the shared client token alone.
type rpcWorkerKey struct{}

func withRPCWorker(ctx context.Context, w engine.CollabWorker) context.Context {
	return context.WithValue(ctx, rpcWorkerKey{}, w)
}
func rpcWorker(ctx context.Context, p engine.Principal) string {
	w, _ := ctx.Value(rpcWorkerKey{}).(engine.CollabWorker)
	if w.Actor != p.Name {
		return ""
	}
	return w.ID
}
func bindLaunchedRPC(ctx context.Context, s *engine.Store, p engine.Principal, j engine.MCPJob, reused bool) {
	w := rpcWorker(ctx, p)
	if w == "" {
		return
	}
	if reused {
		s.RefreshTaskWorker(j.ID, w, j.Active(), "")
	} else {
		s.BindTaskWorker(j.ID, w, j.Active(), "")
	}
}
func refreshRPCWorker(ctx context.Context, s *engine.Store, p engine.Principal, j engine.MCPJob) {
	if w := rpcWorker(ctx, p); w != "" {
		s.RefreshTaskWorker(j.ID, w, j.Active(), "")
	}
}
