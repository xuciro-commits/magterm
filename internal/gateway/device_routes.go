package gateway

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"magterm/internal/engine"
)

// A route is a reference into the owning gateway's directory, never a copied
// SSH configuration. Only one gateway hop is supported.
func splitDeviceRoute(id string) (string, string, bool) {
	parent, child, ok := strings.Cut(id, "/")
	return parent, child, ok && engine.ValidDeviceRoute(id)
}

func routedViews(ctx context.Context, s *engine.Store, p engine.Principal) []engine.NodeView {
	list, e := s.Nodes()
	if e != nil {
		return nil
	}
	var wg sync.WaitGroup
	var mu sync.Mutex
	out := []engine.NodeView{}
	for _, n := range list {
		if !n.IsGateway() {
			continue
		}
		eligible := p.AllowsNode(n.Name)
		for _, id := range p.Grants.AllowedNodes {
			if strings.HasPrefix(id, n.Name+"/") {
				eligible = true
				break
			}
		}
		if !eligible {
			continue
		}
		wg.Add(1)
		go func(n engine.Node) {
			defer wg.Done()
			c, cancel := context.WithTimeout(ctx, 4*time.Second)
			defer cancel()
			rem, e := (Server{Store: s}).remoteForNode(engine.Admin, n.Name)
			if e != nil {
				return
			}
			raw, e := rem.Request(c, "GET", "/api/v1/nodes", nil)
			if e != nil {
				return
			}
			var views []engine.NodeView
			if json.Unmarshal(raw, &views) != nil {
				return
			}
			for _, v := range views {
				if v.IsLocal || !v.IsNativeSSH() {
					continue
				}
				route := n.Name + "/" + v.Name
				if !engine.ValidDeviceRoute(route) || !p.AllowsNode(route) {
					continue
				}
				v.Name = route
				v.Label = n.Label + " / " + v.Label
				v.URL = ""
				v.SSHTarget = ""
				v.SSHIdentity = ""
				v.SSHConfig = ""
				mu.Lock()
				out = append(out, v)
				mu.Unlock()
			}
		}(n)
	}
	wg.Wait()
	return out
}

func validRoutedArguments(args map[string]json.RawMessage) bool {
	for k := range args {
		if k != strings.ToLower(k) {
			return false
		}
		switch k {
		case "node", "capability", "operation", "arguments":
			return false
		}
	}
	return true
}

// A child grant does not grant the gateway's own shell. Never accept a
// caller-controlled second target or route a native capability call here.
func dispatchDeviceRoute(ctx context.Context, s *engine.Store, p engine.Principal, route, tool string, raw json.RawMessage) (ToolReply, error) {
	parent, child, ok := splitDeviceRoute(route)
	if !ok || !p.AllowsNode(route) {
		return ToolReply{}, engine.ErrDenied
	}
	n, e := s.Node(parent)
	if e != nil || !n.IsGateway() {
		return ToolReply{}, engine.ErrNotFound
	}
	if !p.Admin {
		w, e := s.Workspace(p, p.Workspace)
		if e != nil || !w.Shell {
			return ToolReply{}, engine.ErrDenied
		}
		var v struct {
			PTY                   bool
			Capability, Operation string
			Arguments             json.RawMessage
		}
		if len(raw) > 0 && json.Unmarshal(raw, &v) != nil {
			return ToolReply{}, engine.ErrDenied
		}
		if (v.PTY || tool == "session") && !p.Grants.AllowPTY {
			return ToolReply{}, engine.ErrDenied
		}
	}
	var args map[string]json.RawMessage
	if len(raw) > 0 && json.Unmarshal(raw, &args) != nil {
		return ToolReply{}, errors.New("无效执行参数")
	}
	if args == nil {
		args = map[string]json.RawMessage{}
	}
	if !validRoutedArguments(args) {
		return ToolReply{}, engine.ErrDenied
	}
	// Idempotency keys at the remote gateway are otherwise shared by its admin.
	if val := args["request_id"]; len(val) > 0 {
		var id string
		if json.Unmarshal(val, &id) != nil {
			return ToolReply{}, errors.New("无效 request_id")
		}
		if id != "" {
			h := sha256.Sum256([]byte(p.Name + "\x00" + route + "\x00" + id))
			args["request_id"], _ = json.Marshal(fmt.Sprintf("route-%x", h))
		}
	}
	payload, e := json.Marshal(args)
	if e != nil {
		return ToolReply{}, e
	}
	remote, e := (Server{Store: s}).remoteForNode(engine.Admin, parent)
	if e != nil {
		return ToolReply{}, e
	}
	data, e := remote.Request(ctx, "POST", "/api/v1/routed-tools/"+url.PathEscape(child)+"/"+tool, bytes.NewReader(payload))
	if e != nil {
		return ToolReply{}, e
	}
	var rep ToolReply
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	if e = dec.Decode(&rep); e != nil {
		return ToolReply{}, e
	}
	rep.Text = "route=" + route + "\n" + rep.Text
	return rep, nil
}
func (s Server) registerDeviceRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/v1/routed-nodes", s.auth(func(w http.ResponseWriter, r *http.Request, p engine.Principal) {
		views := routedViews(r.Context(), s.Store, p)
		if views == nil {
			views = []engine.NodeView{}
		}
		write(w, 200, views)
	}))
	mux.HandleFunc("POST /api/v1/routed-tools/{child}/{tool}", s.auth(func(w http.ResponseWriter, r *http.Request, p engine.Principal) {
		if !p.Admin {
			fail(w, engine.ErrDenied)
			return
		}
		child, tool := r.PathValue("child"), r.PathValue("tool")
		n, e := s.Store.Node(child)
		// At this hop only native SSH terminals are independently executable.
		if e != nil || !n.IsNativeSSH() {
			fail(w, engine.ErrNotFound)
			return
		}
		switch tool {
		case "exec", "session", "io", "jobs":
		default:
			fail(w, engine.ErrDenied)
			return
		}
		var args map[string]json.RawMessage
		if e = decode(w, r, &args); e != nil || args == nil {
			if e == nil {
				e = errors.New("无效参数")
			}
			fail(w, e)
			return
		}
		if !validRoutedArguments(args) {
			fail(w, engine.ErrDenied)
			return
		}
		// A job ID must belong to this child, even though the transport uses the
		// gateway admin identity. No cross-child signals, reads or session reuse.
		if tool == "io" || tool == "session" {
			var id string
			if val := args["id"]; len(val) > 0 {
				if json.Unmarshal(val, &id) != nil {
					fail(w, engine.ErrDenied)
					return
				}
			}
			if id != "" {
				j, e := s.Store.Job(p, id)
				if e != nil || j.Node != child {
					fail(w, engine.ErrDenied)
					return
				}
			}
		}
		args["node"], _ = json.Marshal(child)
		raw, _ := json.Marshal(args)
		rep, e := LocalWithBase(s.Store, p, s.BaseURL)(r.Context(), tool, raw)
		respond(w, rep, e)
	}))
}
