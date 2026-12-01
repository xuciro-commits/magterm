package gateway

import (
	"context"
	"encoding/json"
	"magterm/internal/engine"
	"net/http"
	"strings"
)

type terminalScopeKey struct{}

func terminalOnly(ctx context.Context) bool { v, _ := ctx.Value(terminalScopeKey{}).(bool); return v }
func (s Server) registerTerminalScope(mux *http.ServeMux) {
	mux.HandleFunc("POST /api/v1/terminal-tools/{tool}", s.auth(func(w http.ResponseWriter, r *http.Request, p engine.Principal) {
		if !p.Admin {
			fail(w, engine.ErrDenied)
			return
		}
		tool := r.PathValue("tool")
		switch tool {
		case "exec", "session", "io", "jobs":
		default:
			fail(w, engine.ErrDenied)
			return
		}
		var args map[string]json.RawMessage
		if e := decode(w, r, &args); e != nil {
			fail(w, e)
			return
		}
		if args == nil {
			args = map[string]json.RawMessage{}
		}
		for k := range args {
			if k != strings.ToLower(k) {
				fail(w, engine.ErrDenied)
				return
			}
		}
		if n := args["node"]; n != nil {
			var id string
			if json.Unmarshal(n, &id) != nil || (id != "" && id != "local") {
				fail(w, engine.ErrDenied)
				return
			}
			delete(args, "node")
		}
		if !validRoutedArguments(args) {
			fail(w, engine.ErrDenied)
			return
		}
		if tool == "io" || tool == "session" {
			var id string
			if raw := args["id"]; raw != nil {
				if json.Unmarshal(raw, &id) != nil {
					fail(w, engine.ErrDenied)
					return
				}
			}
			if id != "" {
				j, e := s.Store.Job(p, id)
				if e != nil || j.Node != "local" {
					fail(w, engine.ErrDenied)
					return
				}
			}
		}
		raw, _ := json.Marshal(args)
		ctx := context.WithValue(r.Context(), terminalScopeKey{}, true)
		rep, e := LocalWithBase(s.Store, p, s.BaseURL)(ctx, tool, raw)
		respond(w, rep, e)
	}))
}
