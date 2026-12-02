package gateway

import (
	"context"
	"encoding/json"

	"magterm/internal/engine"
)

// All sections reuse the existing authorized read models. The shared console
// subscription is admin-only, just like the existing connection event stream.
func (s Server) consoleProjection(ctx context.Context, full bool, previous map[string]json.RawMessage) map[string]json.RawMessage {
	out := map[string]json.RawMessage{}
	put := func(key string, value any, err error) {
		if err != nil || ctx.Err() != nil {
			out[key] = json.RawMessage("null")
			return
		}
		if raw, e := json.Marshal(value); e == nil {
			out[key] = raw
		} else {
			out[key] = json.RawMessage("null")
		}
	}
	if full {
		jobs, e := s.Store.Tasks(engine.Admin, engine.TaskQuery{Node: "local", Limit: 200})
		put("jobs", jobs, e)
		ws, e := s.Store.Workspaces(engine.Admin)
		put("workspaces", ws, e)
	}
	// Expiration and Glass lease readiness may change without an SQLite commit.
	// Only re-read time-dependent asks when there is a pending ask.
	if full || string(previous["asks"]) != "[]" {
		asks, e := s.humanAskViews("")
		put("asks", asks, e)
	}
	// Only the pause/stop controls need this file-backed projection. Do not
	// sample OS idle time just to update two buttons.
	put("gate", LoadGateStatusFromDir(s.Store.Dir), nil)
	return out
}
