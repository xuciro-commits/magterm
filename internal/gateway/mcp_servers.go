package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os/exec"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"magterm/internal/engine"
)

const mcpLibraryInstructions = "Shared MCP servers: nodes(action=mcp/list) lists assigned servers, nodes(action=mcp/tools,capability=ID,cursor=...) lists tool names and descriptions, nodes(action=mcp/describe,capability=ID,operation=NAME) obtains the full schema. Invoke exec(capability=ID,operation=NAME,arguments={...}). No need to install the server in the host."

// Only the registered endpoint receives its configured token; never forward
// gateway credentials or follow redirects to a different endpoint.
type mcpHTTPAuth struct{ bearer string }

func (a mcpHTTPAuth) RoundTrip(r *http.Request) (*http.Response, error) {
	req := r.Clone(r.Context())
	if a.bearer != "" {
		req.Header.Set("Authorization", "Bearer "+a.bearer)
	}
	return http.DefaultTransport.RoundTrip(req)
}

func mcpServerAccess(s *engine.Store, p engine.Principal, id string) (engine.MCPServer, error) {
	fresh, e := s.CurrentCapabilityPrincipal(p)
	if e != nil {
		return engine.MCPServer{}, e
	}
	v, e := s.MCPServer(id)
	if e != nil {
		return v, e
	}
	if !v.Enabled || !fresh.AllowsNode("local") || !capabilityShell(s, fresh) || (!fresh.Admin && !s.CapabilityGrant(fresh.Name, id, "local")) {
		return v, engine.ErrDenied
	}
	return v, nil
}
func withMCPServer(ctx context.Context, s *engine.Store, p engine.Principal, id string, fn func(context.Context, *mcp.ClientSession) error) error {
	v, e := mcpServerAccess(s, p, id)
	if e != nil {
		return e
	}
	ctx, cancel := context.WithTimeout(ctx, 18*time.Second)
	defer cancel()
	authorize := func() error { _, e := mcpServerAccess(s, p, id); return e }
	return s.CapabilityRuntime.WithTransport(ctx, p.Name+"/library/"+id, func() mcp.Transport {
		if v.Transport == "http" {
			client := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }, Transport: mcpHTTPAuth{bearer: v.Bearer}}
			return &mcp.StreamableClientTransport{Endpoint: v.Endpoint, HTTPClient: client, MaxRetries: -1, DisableStandaloneSSE: true}
		}
		return &mcp.CommandTransport{Command: exec.Command(v.Command, v.Args...), TerminateDuration: time.Second}
	}, authorize, func(cs *mcp.ClientSession) error { return fn(ctx, cs) })
}
func mcpLibraryDispatch(ctx context.Context, s *engine.Store, p engine.Principal, v NodesArgs) (ToolReply, error) {
	if v.Node != "" && v.Node != "local" {
		return ToolReply{}, engine.ErrDenied
	}
	if v.Action == "mcp/list" {
		all, e := s.MCPServers(engine.Admin)
		if e != nil {
			return ToolReply{}, e
		}
		out := []map[string]string{}
		for _, x := range all {
			if _, e = mcpServerAccess(s, p, x.ID); e == nil {
				out = append(out, map[string]string{"id": x.ID, "name": x.Name, "node": "local"})
			}
		}
		raw, _ := json.Marshal(out)
		return ToolReply{Text: mcpLibraryInstructions + "\n" + string(raw), Structured: map[string]any{"servers": out}}, nil
	}
	if v.Action != "mcp/tools" && v.Action != "mcp/describe" {
		return ToolReply{}, errors.New("unknown MCP library action")
	}
	var rep ToolReply
	e := withMCPServer(ctx, s, p, v.Capability, func(c context.Context, cs *mcp.ClientSession) error {
		if v.Action == "mcp/tools" {
			r, e := cs.ListTools(c, &mcp.ListToolsParams{Cursor: v.Cursor})
			if e != nil {
				return e
			}
			list := []map[string]string{}
			for _, t := range r.Tools {
				desc := []rune(t.Description)
				if len(desc) > 300 {
					desc = desc[:300]
				}
				list = append(list, map[string]string{"name": t.Name, "description": string(desc)})
			}
			rep.Structured = map[string]any{"tools": list, "nextCursor": r.NextCursor}
		} else {
			count := 0
			for t, e := range cs.Tools(c, nil) {
				if e != nil {
					return e
				}
				count++
				if count > 2048 {
					return errors.New("tool catalog limit reached")
				}
				if t.Name == v.Operation {
					rep.Structured = map[string]any{"tool": t}
					break
				}
			}
			if rep.Structured == nil {
				return engine.ErrNotFound
			}
		}
		raw, e := json.Marshal(rep.Structured)
		if e != nil {
			return e
		}
		if len(raw) > 1<<20 {
			return errors.New("tool catalog response too large")
		}
		rep.Text = string(raw)
		return nil
	})
	return rep, e
}
func invokeLibraryMCP(ctx context.Context, s *engine.Store, p engine.Principal, node string, v ExecArgs) (ToolReply, error) {
	if node != "local" || v.Operation == "" || v.Command != "" || len(v.Argv) > 0 || v.PTY || v.KeepStdin || v.Background || v.Encoding != "" || v.Cwd != "" || len(v.Env) > 0 || v.Stdin != "" || v.StdinBase64 != "" || v.RequestID != "" || v.Workspace != "" && !p.Allows(v.Workspace) {
		return ToolReply{}, engine.ErrDenied
	}
	var rep ToolReply
	e := withMCPServer(ctx, s, p, v.Capability, func(c context.Context, cs *mcp.ClientSession) error {
		if e := s.Audit(p.Name, "mcp.invoke", v.Capability+"/"+v.Operation); e != nil {
			return e
		}
		result, e := cs.CallTool(c, &mcp.CallToolParams{Name: v.Operation, Arguments: v.Arguments})
		if e != nil {
			return e
		}
		if result == nil {
			return errors.New("empty MCP result")
		}
		raw, e := json.Marshal(result)
		if e != nil {
			return e
		}
		if len(raw) > 4<<20 {
			return errors.New("MCP result exceeds transport limit")
		}
		var texts []string
		for _, x := range result.Content {
			if t, ok := x.(*mcp.TextContent); ok {
				texts = append(texts, t.Text)
			}
		}
		rep = ToolReply{Native: result, Text: strings.Join(texts, "\n"), IsError: result.IsError}
		return nil
	})
	return rep, e
}
func (s Server) registerMCPServers(mux *http.ServeMux) {
	admin := func(fn func(http.ResponseWriter, *http.Request, engine.Principal)) http.HandlerFunc {
		return s.auth(func(w http.ResponseWriter, r *http.Request, p engine.Principal) {
			if !p.Admin {
				fail(w, engine.ErrDenied)
				return
			}
			fn(w, r, p)
		})
	}
	mux.HandleFunc("GET /api/v1/mcp-servers", admin(func(w http.ResponseWriter, r *http.Request, p engine.Principal) {
		v, e := s.Store.MCPServers(p)
		respond(w, v, e)
	}))
	mux.HandleFunc("POST /api/v1/mcp-servers", admin(func(w http.ResponseWriter, r *http.Request, p engine.Principal) {
		var v engine.MCPServer
		if e := decode(w, r, &v); e != nil {
			fail(w, e)
			return
		}
		v, e := s.Store.AddMCPServer(p, v)
		respond(w, v, e)
	}))
	mux.HandleFunc("PUT /api/v1/mcp-servers/{id}", admin(func(w http.ResponseWriter, r *http.Request, p engine.Principal) {
		id := r.PathValue("id")
		if _, e := s.Store.MCPServer(id); e != nil {
			fail(w, e)
			return
		}
		var v struct {
			Enabled bool `json:"enabled"`
		}
		if e := decode(w, r, &v); e != nil {
			fail(w, e)
			return
		}
		e := s.Store.SetCapabilityBinding(p, id, "local", v.Enabled)
		respond(w, map[string]bool{"ok": true}, e)
	}))
	mux.HandleFunc("PUT /api/v1/mcp-servers/{id}/grant", admin(func(w http.ResponseWriter, r *http.Request, p engine.Principal) {
		id := r.PathValue("id")
		if _, e := s.Store.MCPServer(id); e != nil {
			fail(w, e)
			return
		}
		var v struct {
			Actor   string `json:"actor"`
			Enabled bool   `json:"enabled"`
		}
		if e := decode(w, r, &v); e != nil {
			fail(w, e)
			return
		}
		e := s.Store.SetCapabilityGrant(p, v.Actor, id, "local", v.Enabled)
		respond(w, map[string]bool{"ok": true}, e)
	}))
	mux.HandleFunc("DELETE /api/v1/mcp-servers/{id}", admin(func(w http.ResponseWriter, r *http.Request, p engine.Principal) {
		e := s.Store.DeleteMCPServer(p, r.PathValue("id"))
		respond(w, map[string]bool{"ok": true}, e)
	}))
	mux.HandleFunc("POST /api/v1/mcp-servers/{id}/probe", admin(func(w http.ResponseWriter, r *http.Request, p engine.Principal) {
		id := r.PathValue("id")
		rep, e := mcpLibraryDispatch(r.Context(), s.Store, p, NodesArgs{Action: "mcp/tools", Capability: id})
		if e != nil {
			fail(w, fmt.Errorf("MCP connection failed: %w", e))
			return
		}
		write(w, 200, rep.Structured)
	}))
}
