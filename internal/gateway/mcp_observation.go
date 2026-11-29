package gateway

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"magterm/internal/engine"
)

type MCPObserver func(context.Context, string, bool)

func ObserveMCP(s *mcp.Server, observe MCPObserver) *mcp.Server {
	s.AddReceivingMiddleware(func(next mcp.MethodHandler) mcp.MethodHandler {
		return func(ctx context.Context, method string, req mcp.Request) (mcp.Result, error) {
			result, err := next(ctx, method, req)
			if err == nil {
				switch method {
				case "server/discover", "tools/list":
					observe(ctx, method, false)
				case "tools/call":
					if v, ok := result.(*mcp.CallToolResult); ok {
						observe(ctx, method, v.IsError)
					}
				}
			}
			return result, err
		}
	})
	return s
}

// Legacy handshake completion uses notifications/initialized; modern MCP uses server/discover.
func ObservedMCPOptions(opts *mcp.ServerOptions, observe MCPObserver) *mcp.ServerOptions {
	if opts == nil {
		opts = &mcp.ServerOptions{}
	}
	prev := opts.InitializedHandler
	opts.InitializedHandler = func(ctx context.Context, r *mcp.InitializedRequest) {
		if prev != nil {
			prev(ctx, r)
		}
		observe(ctx, "initialize", false)
	}
	return opts
}

func StoreMCP(s *engine.Store, p engine.Principal, d Dispatch) *mcp.Server {
	observe := func(_ context.Context, method string, failed bool) {
		if !p.Admin {
			s.MCP.Record(p.Name, method, failed)
		}
	}
	return ObserveMCP(NewMCPForClient(d, ObservedMCPOptions(nil, observe), p.Grants.ConfirmBeforeExec), observe)
}
func (r Remote) ObserveMCP(ctx context.Context, method string, failed bool) {
	// A monitoring failure must not change the tool result.
	c, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Second)
	defer cancel()
	b, _ := json.Marshal(map[string]any{"method": method, "failed": failed})
	_, _ = r.Request(c, http.MethodPost, "/api/v1/mcp-observation", strings.NewReader(string(b)))
}
func (s Server) registerMCPObservation(mux *http.ServeMux) {
	mux.HandleFunc("POST /api/v1/mcp-observation", s.auth(func(w http.ResponseWriter, r *http.Request, p engine.Principal) {
		if p.Admin {
			fail(w, engine.ErrDenied)
			return
		}
		var input struct {
			Method string `json:"method"`
			Failed bool   `json:"failed"`
		}
		if e := decode(w, r, &input); e != nil {
			fail(w, e)
			return
		}
		switch input.Method {
		case "initialize", "server/discover", "tools/list", "tools/call":
		default:
			fail(w, engine.ErrDenied)
			return
		}
		s.Store.MCP.Record(p.Name, input.Method, input.Failed)
		write(w, 200, map[string]bool{"ok": true})
	}))
}
