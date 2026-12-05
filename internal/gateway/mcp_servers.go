package gateway

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"os/exec"
	"reflect"
	"slices"
	"strings"
	"time"

	"magterm/internal/capability"
	"magterm/internal/engine"
	"magterm/internal/mcp"
)

const mcpLibraryInstructions = "Shared MCP servers: nodes(action=mcp/list) lists assigned servers, nodes(action=mcp/tools,capability=ID,cursor=...) lists tool names and descriptions, nodes(action=mcp/describe,capability=ID,operation=NAME) obtains the full schema. Invoke exec(node=listed_node,capability=ID,operation=NAME,arguments={...}). No need to install the server in the host."

type mcpHTTPAuth struct{ bearer string }

func (a mcpHTTPAuth) RoundTrip(r *http.Request) (*http.Response, error) {
	req := r.Clone(r.Context())
	if a.bearer != "" {
		req.Header.Set("Authorization", "Bearer "+a.bearer)
	}
	return http.DefaultTransport.RoundTrip(req)
}

func mcpServerAccess(s *engine.Store, p engine.Principal, id string) (engine.MCPServer, error) {
	fresh, e := s.CurrentPrincipal(p)
	if e != nil {
		return engine.MCPServer{}, e
	}
	v, e := s.MCPServer(id)
	if e != nil {
		return v, e
	}
	if !v.Enabled || !fresh.AllowsNode(v.Node) || !capabilityShell(s, fresh) || (!fresh.Admin && !s.CapabilityGrant(fresh.Name, id, v.Node)) {
		return v, engine.ErrDenied
	}
	if v.Transport == "ssh" {
		n, e := s.Node(v.Node)
		if e != nil || !n.IsNativeSSH() {
			return v, engine.ErrDenied
		}
	}
	return v, nil
}
func withMCPServer(ctx context.Context, s *engine.Store, p engine.Principal, id string, fn func(context.Context, *mcp.ClientSession) error) error {
	v, e := mcpServerAccess(s, p, id)
	if e != nil {
		return e
	}
	var target engine.Node
	key := capability.Identity{Actor: p.Name, Resource: id, Node: v.Node, Transport: v.Transport, Revision: fmt.Sprint(v.Revision)}
	if v.Transport == "ssh" {
		target, e = s.Node(v.Node)
		if e != nil {
			return e
		}
		raw, _ := json.Marshal(target)
		key.Generation = fmt.Sprintf("%x", sha256.Sum256(raw))
	}
	authorize := func() error {
		fresh, e := mcpServerAccess(s, p, id)
		if e == nil && fresh.Revision != v.Revision {
			return engine.ErrDenied
		}
		if e != nil {
			return e
		}
		if v.Transport == "ssh" {
			n, e := s.Node(v.Node)
			if e != nil || !reflect.DeepEqual(n, target) {
				return engine.ErrDenied
			}
		}
		return nil
	}
	return s.CapabilityRuntime.WithTransport(ctx, key, func() (mcp.Transport, error) {
		if v.Transport == "http" {
			var tr http.RoundTripper = mcpHTTPAuth{bearer: v.Bearer}
			oauth, e := s.MCPOAuth(v.ID)
			if e == nil {
				if oauth.Revision != v.Revision {
					return nil, engine.ErrDenied
				}
				tr = oauthRoundTripper{store: s, cfg: v, authorize: authorize}
			} else if !errors.Is(e, engine.ErrNotFound) {
				return nil, e
			}
			if e = authorize(); e != nil {
				return nil, e
			}
			client := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }, Transport: tr}
			return &mcp.StreamableClientTransport{Endpoint: v.Endpoint, HTTPClient: client, MaxRetries: -1, DisableStandaloneSSE: true}, nil
		}
		var cmd *exec.Cmd
		if v.Transport == "ssh" {
			cmd, e = s.MCPCommandConfig(target, v.Command, v.Args, v.Cwd, v.Env)
			if e != nil {
				return nil, e
			}
		} else {
			cmd = exec.Command(v.Command, v.Args...)
			cmd.Dir = v.Cwd
			env := map[string]string{}
			for _, entry := range engine.LoginEnv() {
				if k, val, ok := strings.Cut(entry, "="); ok {
					env[k] = val
				}
			}
			maps.Copy(env, v.Env)
			keys := slices.Sorted(maps.Keys(env))
			cmd.Env = make([]string, 0, len(keys))
			for _, k := range keys {
				cmd.Env = append(cmd.Env, k+"="+env[k])
			}
		}
		return &mcp.CommandTransport{Command: cmd, TerminateDuration: time.Second}, nil
	}, authorize, fn)

}
func runMCPList(ctx context.Context, s *engine.Store, p engine.Principal, v NodesArgs) (ToolReply, error) {
	all, e := s.MCPServers(engine.Admin)
	if e != nil {
		return ToolReply{}, e
	}
	out := []map[string]string{}
	for _, x := range all {
		if _, e = mcpServerAccess(s, p, x.ID); e == nil && (v.Node == "" || v.Node == x.Node) {
			out = append(out, map[string]string{"id": x.ID, "name": x.Name, "node": x.Node})
		}
	}
	raw, _ := json.Marshal(out)
	return ToolReply{Text: mcpLibraryInstructions + "\n" + string(raw), Structured: map[string]any{"servers": out}}, nil
}
func runMCPTools(ctx context.Context, s *engine.Store, p engine.Principal, v NodesArgs) (ToolReply, error) {
	return readMCPToolCatalog(ctx, s, p, v, projectMCPTools)
}
func runMCPDescribe(ctx context.Context, s *engine.Store, p engine.Principal, v NodesArgs) (ToolReply, error) {
	return readMCPToolCatalog(ctx, s, p, v, projectMCPDescription)
}
func projectMCPTools(c context.Context, cs *mcp.ClientSession, v NodesArgs, rep *ToolReply) error {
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
	return nil
}
func projectMCPDescription(c context.Context, cs *mcp.ClientSession, v NodesArgs, rep *ToolReply) error {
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
	return nil
}
func readMCPToolCatalog(ctx context.Context, s *engine.Store, p engine.Principal, v NodesArgs, project func(context.Context, *mcp.ClientSession, NodesArgs, *ToolReply) error) (ToolReply, error) {
	cfg, e := mcpServerAccess(s, p, v.Capability)
	if e != nil {
		return ToolReply{}, e
	}
	if v.Node != "" && v.Node != cfg.Node {
		return ToolReply{}, engine.ErrDenied
	}
	ctx, cancel := context.WithTimeout(ctx, 18*time.Second)
	defer cancel()
	var rep ToolReply
	e = withMCPServer(ctx, s, p, v.Capability, func(c context.Context, cs *mcp.ClientSession) error {
		if e := project(c, cs, v, &rep); e != nil {
			return e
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
	if v.Operation == "" || v.Command != "" || len(v.Argv) > 0 || v.PTY || v.KeepStdin || v.Encoding != "" || v.Cwd != "" || len(v.Env) > 0 || v.Stdin != "" || v.StdinBase64 != "" || v.Cols != 0 || v.Rows != 0 || v.Workspace != "" && !p.Allows(v.Workspace) {
		return ToolReply{}, engine.ErrDenied
	}
	cfg, e := mcpServerAccess(s, p, v.Capability)
	if e != nil {
		return ToolReply{}, e
	}
	if node != cfg.Node {
		return ToolReply{}, engine.ErrDenied
	}
	timeout := 600 * time.Second
	if v.Background {
		timeout = 0
	}
	if v.TimeoutS != nil {
		if *v.TimeoutS < 0 || *v.TimeoutS > 86400 {
			return ToolReply{}, errors.New("invalid timeout")
		}
		timeout = time.Duration(*v.TimeoutS) * time.Second
	}
	authorize := func() error {
		cur, e := mcpServerAccess(s, p, cfg.ID)
		if e != nil {
			return e
		}
		if cur.Revision != cfg.Revision || cur.Node != cfg.Node {
			return engine.ErrDenied
		}
		return nil
	}
	fingerprint := engine.InvocationFingerprint([]any{cfg.ID, cfg.Revision, node, v.Operation, v.Arguments, timeout})
	started := time.Now()
	j, reused, e := s.StartMCPJob(p, cfg, v.Operation, v.RequestID, fingerprint, timeout, authorize, func(c context.Context) ([]byte, bool, error) {
		var raw []byte
		var failed bool
		e := withMCPServer(c, s, p, v.Capability, func(c context.Context, cs *mcp.ClientSession) error {
			if e := authorize(); e != nil {
				return e
			}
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
			raw, e = json.Marshal(result)
			if e != nil {
				return e
			}
			if len(raw) > 4<<20 {
				return errors.New("MCP result exceeds transport limit")
			}
			failed = result.IsError
			return nil
		})
		return raw, failed, e
	})
	if e != nil {
		return ToolReply{}, e
	}
	bindLaunchedRPC(ctx, s, p, j, reused)
	wait := 0
	if !v.Background {
		wait = resolveYieldMs(v.YieldMs, v.WaitMs, DefaultYieldMs, started)
	}
	return awaitRPCLaunch(ctx, s, p, j, wait)
}
func rpcJobAuthorized(s *engine.Store, p engine.Principal, j engine.MCPJob) bool {
	if j.Capability == "human" {
		fresh, e := s.CurrentPrincipal(p)
		return e == nil && fresh.OwnsTask(j.Actor, j.Node)
	}
	if j.Capability == "cua-driver" {
		fresh, e := s.CurrentPrincipal(p)
		if e != nil || !fresh.OwnsTask(j.Actor, j.Node) {
			return false
		}
		return cuaNodeAccess(s, p, j.Node) == nil
	}
	cfg, e := mcpServerAccess(s, p, j.Capability)
	return e == nil && cfg.Revision == j.Revision && cfg.Node == j.Node
}

func mcpJobReply(s *engine.Store, p engine.Principal, j engine.MCPJob, cursor int64) (ToolReply, error) {
	if !rpcJobAuthorized(s, p, j) {
		return ToolReply{}, engine.WithEffect(engine.ErrDenied, engine.EffectNone)
	}
	kind := "mcp"
	if j.Capability == "human" {
		kind = "human"
	}
	meta := map[string]any{"id": j.ID, "job": j.ID, "state": j.State, "node": j.Node, "kind": kind, "next_cursor": 0}
	header := fmt.Sprintf("state=%s kind=%s node=%s job=%s next_cursor=0", j.State, kind, j.Node, j.ID)
	if j.Active() {
		if j.State == engine.StateWaitingForHuman {
			if ask, aErr := s.GetHumanAsk(j.ID); aErr == nil {
				meta["prompt"] = ask.Prompt
				meta["expires_at"] = ask.ExpiresAt
				header += fmt.Sprintf(" prompt=%q resume=%q", ask.Prompt, "io(id=\""+j.ID+"\")")
			}
		} else if j.Capability == "cua-driver" {
			meta["effect"] = string(engine.EffectUnknown)
		}
		rep := ToolReply{Text: header, Structured: meta}
		if j.State == "running" && j.Capability == "cua-driver" {
			rep.Effect = engine.EffectUnknown
		}
		return rep, nil
	}
	meta["next_cursor"] = 1
	isUncertainFailure := j.State == "timed_out" || j.State == "cancelled" || j.State == "interrupted" || j.State == "failed"
	if j.Capability == "human" && j.State != "succeeded" {
		isUncertainFailure = false
	}
	var eff engine.Effect
	if isUncertainFailure {
		eff = engine.EffectUnknown
		meta["effect"] = string(engine.EffectUnknown)
	}
	if cursor >= 1 {
		return ToolReply{
			Text:       strings.Replace(header, "next_cursor=0", "next_cursor=1", 1),
			Structured: meta,
			IsError:    j.State != "succeeded",
			Effect:     eff,
		}, nil
	}
	if len(j.Result) == 0 && j.Capability == "human" && j.State == "succeeded" {
		if ask, aErr := s.GetHumanAsk(j.ID); aErr == nil {
			summary := "owner approved"
			if !ask.Approved {
				summary = "owner denied"
			}
			if ask.ReplyText != "" {
				summary += ": " + ask.ReplyText
			}
			recRes := mcp.CallToolResult{
				Content: []mcp.Content{&mcp.TextContent{Text: summary}},
				StructuredContent: map[string]any{
					"job":         j.ID,
					"approved":    ask.Approved,
					"reply":       ask.ReplyText,
					"answered_by": ask.AnsweredBy,
				},
			}
			j.Result, _ = json.Marshal(&recRes)
		}
	}
	if len(j.Result) == 0 {
		txt := strings.Replace(header, "next_cursor=0", "next_cursor=1", 1) + " error=" + j.Error
		if eff != "" {
			txt += " effect=" + string(eff)
		}
		return ToolReply{Text: txt, Structured: meta, IsError: true, Effect: eff}, nil
	}
	var result mcp.CallToolResult
	if e := json.Unmarshal(j.Result, &result); e != nil {
		return ToolReply{}, e
	}
	var texts []string
	for _, x := range result.Content {
		if t, ok := x.(*mcp.TextContent); ok {
			texts = append(texts, t.Text)
		}
	}
	if result.Meta == nil {
		result.Meta = mcp.Meta{}
	}
	result.Meta["io.magterm/job"] = meta
	if result.IsError && eff == "" && j.Capability != "human" {
		eff = engine.EffectUnknown
		meta["effect"] = string(engine.EffectUnknown)
	}
	return ToolReply{Native: &result, Text: strings.Join(texts, "\n"), IsError: result.IsError, Effect: eff, Structured: meta}, nil
}

func mcpJobIO(ctx context.Context, s *engine.Store, p engine.Principal, requestedNode string, v IOArgs, started time.Time) (ToolReply, error) {
	if v.Stdin != "" || v.StdinBase64 != "" || v.EOF || v.Encoding != "" || v.Stream != "" && v.Stream != "all" {
		return ToolReply{}, engine.WithEffect(errors.New("MCP jobs support result read and cancellation, not process stdin"), engine.EffectNone)
	}
	task, e := s.Task(p, v.ID, requestedNode)
	if e != nil {
		return ToolReply{}, engine.WithEffect(e, engine.EffectNone)
	}
	j := *task.RPC
	if !rpcJobAuthorized(s, p, j) {
		return ToolReply{}, engine.WithEffect(engine.ErrDenied, engine.EffectNone)
	}
	if v.Signal != "" {
		switch strings.ToUpper(v.Signal) {
		case "SIGINT", "SIGTERM", "SIGKILL":
			if _, e = s.CancelTask(p, j.ID, requestedNode); e != nil {
				return ToolReply{}, e
			}
		default:
			return ToolReply{}, engine.WithEffect(errors.New("unsupported MCP job signal"), engine.EffectNone)
		}
	}
	wait := resolveYieldMs(v.YieldMs, v.WaitMs, DefaultYieldMs, started)
	cursor := int64(0)
	if v.Cursor != nil {
		cursor = *v.Cursor
	}
	rep, err := awaitRPCReceipt(ctx, s, p, j, wait, cursor)
	if err == nil && j.Node != "" && j.Node != "local" {
		rep.Text = attachNodeHeader(rep.Text, j.Node)
	}
	return rep, err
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
	mux.HandleFunc("PATCH /api/v1/mcp-servers/{id}", admin(func(w http.ResponseWriter, r *http.Request, p engine.Principal) {
		var in engine.MCPServerEdit
		if e := decode(w, r, &in); e != nil {
			fail(w, e)
			return
		}
		v, e := s.Store.EditMCPServer(p, r.PathValue("id"), in)
		respond(w, v, e)
	}))
	mux.HandleFunc("PUT /api/v1/mcp-servers/{id}", admin(func(w http.ResponseWriter, r *http.Request, p engine.Principal) {
		id := r.PathValue("id")
		cfg, e := s.Store.MCPServer(id)
		if e != nil {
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
		if v.Enabled {
			o, err := s.Store.MCPOAuth(id)
			if err == nil && (o.Revision != cfg.Revision || o.Access == "" && o.Refresh == "" || o.Expires <= time.Now().Unix() && o.Refresh == "") {
				fail(w, errors.New("请先完成 OAuth 授权"))
				return
			}
			if err != nil && !errors.Is(err, engine.ErrNotFound) {
				fail(w, err)
				return
			}
		}
		e = s.Store.SetCapabilityBinding(p, id, cfg.Node, v.Enabled)
		respond(w, map[string]bool{"ok": true}, e)
	}))
	mux.HandleFunc("PUT /api/v1/mcp-servers/{id}/grant", admin(func(w http.ResponseWriter, r *http.Request, p engine.Principal) {
		id := r.PathValue("id")
		cfg, e := s.Store.MCPServer(id)
		if e != nil {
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
		e = s.Store.SetCapabilityGrant(p, v.Actor, id, cfg.Node, v.Enabled)
		respond(w, map[string]bool{"ok": true}, e)
	}))
	mux.HandleFunc("DELETE /api/v1/mcp-servers/{id}", admin(func(w http.ResponseWriter, r *http.Request, p engine.Principal) {
		e := s.Store.DeleteMCPServer(p, r.PathValue("id"))
		respond(w, map[string]bool{"ok": true}, e)
	}))
	mux.HandleFunc("POST /api/v1/mcp-servers/{id}/probe", admin(func(w http.ResponseWriter, r *http.Request, p engine.Principal) {
		id := r.PathValue("id")
		rep, e := dispatchNodeOperation(r.Context(), s.Store, p, NodesArgs{Action: "mcp/tools", Capability: id})
		if e != nil {
			fail(w, fmt.Errorf("MCP connection failed: %w", e))
			return
		}
		write(w, 200, rep.Structured)
	}))
}

func awaitRPCLaunch(ctx context.Context, s *engine.Store, p engine.Principal, j engine.MCPJob, wait int) (ToolReply, error) {
	return awaitRPCReceipt(ctx, s, p, j, wait, 0)
}
func awaitRPCReceipt(ctx context.Context, s *engine.Store, p engine.Principal, j engine.MCPJob, wait int, cursor int64) (ToolReply, error) {
	task, e := s.WaitTask(ctx, p, j.ID, j.Node, wait)
	if e != nil {
		cur, readErr := s.MCPJob(p, j.ID)
		if readErr != nil || !rpcJobAuthorized(s, p, cur) {
			return ToolReply{}, engine.AfterDispatchError(fmt.Errorf("%w (job=%s)", e, j.ID))
		}
		rep, replyErr := mcpJobReply(s, p, cur, cursor)
		if replyErr != nil {
			return ToolReply{}, engine.AfterDispatchError(fmt.Errorf("%w (job=%s)", replyErr, j.ID))
		}
		refreshRPCWorker(ctx, s, p, cur)
		if j.Capability == "human" {
			return rep, nil
		}
		rep.Effect = engine.EffectUnknown
		if rep.Structured != nil {
			rep.Structured["effect"] = string(engine.EffectUnknown)
		}
		return rep, nil
	}
	rep, e := mcpJobReply(s, p, *task.RPC, cursor)
	if e != nil {
		return ToolReply{}, engine.AfterDispatchError(fmt.Errorf("%w (job=%s)", e, j.ID))
	}
	refreshRPCWorker(ctx, s, p, *task.RPC)
	return rep, nil
}
