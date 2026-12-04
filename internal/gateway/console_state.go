package gateway

import (
	"context"
	"encoding/json"

	"magterm/internal/engine"
)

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
	if full || string(previous["asks"]) != "[]" {
		asks, e := s.humanAskViews("")
		put("asks", asks, e)
	}
	put("gate", LoadGateStatusFromDir(s.Store.Dir), nil)
	return out
}
