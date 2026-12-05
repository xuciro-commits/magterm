package gateway

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"strings"
	"time"

	"magterm/internal/engine"
	"magterm/internal/mcp"
)

type catalogHashKey struct{}

func observedCatalogHash(ctx context.Context) string {
	v, _ := ctx.Value(catalogHashKey{}).(string)
	return v
}

type MCPObserver func(context.Context, string, bool)

// MCPObservationContext copies only the bounded catalog fingerprint, not
// request identity, credentials, cancellation state or the request itself.
func MCPObservationContext(parent, source context.Context) context.Context {
	if hash := observedCatalogHash(source); hash != "" {
		return context.WithValue(parent, catalogHashKey{}, hash)
	}
	return parent
}

func ObserveMCP(s *mcp.Server, observe MCPObserver) *mcp.Server {
	s.AddReceivingMiddleware(func(next mcp.MethodHandler) mcp.MethodHandler {
		return func(ctx context.Context, method string, req mcp.Request) (mcp.Result, error) {
			result, err := next(ctx, method, req)
			if err == nil {
				switch method {
				case "server/discover":
					observe(ctx, method, false)
				case "tools/list":
					if v, ok := result.(*mcp.ListToolsResult); ok {
						ctx = context.WithValue(ctx, catalogHashKey{}, mcp.ToolCatalogHash(v.Tools))
					}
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
	observe := func(ctx context.Context, method string, failed bool) {
		if !p.Admin {
			s.MCP.RecordCatalog(p.Name, method, failed, observedCatalogHash(ctx))
		}
	}
	return ObserveMCP(NewMCPWithWall(d, ObservedMCPOptions(nil, observe), BuildWallSignboard(s, p)), observe)
}
func (r Remote) ObserveMCP(ctx context.Context, method string, failed bool) {
	_ = r.ReportMCPObservation(ctx, method, failed)
}

// ReportMCPObservation allows asynchronous callers to account for rejected,
// canceled or failed telemetry instead of treating it as delivered.
func (r Remote) ReportMCPObservation(ctx context.Context, method string, failed bool) error {
	c, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	b, _ := json.Marshal(map[string]any{"method": method, "failed": failed, "catalog_hash": observedCatalogHash(ctx)})
	_, err := r.Request(c, http.MethodPost, "/api/v1/mcp-observation", strings.NewReader(string(b)))
	return err
}

func (s Server) registerMCPObservation(mux *http.ServeMux) {
	mux.HandleFunc("POST /api/v1/mcp-observation", s.auth(func(w http.ResponseWriter, r *http.Request, p engine.Principal) {
		if p.Admin {
			fail(w, engine.ErrDenied)
			return
		}
		var input struct {
			Method      string `json:"method"`
			Failed      bool   `json:"failed"`
			CatalogHash string `json:"catalog_hash,omitempty"`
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
		if input.CatalogHash != "" {
			raw, ok := strings.CutPrefix(input.CatalogHash, "sha256:")
			_, err := hex.DecodeString(raw)
			if input.Method != "tools/list" || !ok || len(raw) != 64 || err != nil {
				fail(w, engine.ErrDenied)
				return
			}
		}
		s.Store.MCP.RecordCatalog(p.Name, input.Method, input.Failed, input.CatalogHash)
		write(w, 200, map[string]bool{"ok": true})
	}))
}
