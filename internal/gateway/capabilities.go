package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"magterm/internal/capability"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"magterm/internal/engine"
	"magterm/internal/mcp"
)

const capabilityInstructions = "Magterm exposes five execution primitives. Call nodes with action=discover to list enabled node capabilities; nodes(action=describe, capability=ID, node=local, operation=TOOL) returns usage and parameter schemas. When Cua Driver is listed, use exec(capability=\"cua-driver\", operation=TOOL, arguments={...}) if proxy_allowed is true, or exec argv=[\"cua-driver\",\"list-tools\"] / describe TOOL otherwise. Use fresh AX element_token and delivery_mode=background without foreground escalation. Report image content based only on actual ImageContent blocks returned. " + browserGuide

type CapabilityDescriptor struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	Kind        string `json:"kind"`
	Description string `json:"description"`
	Program     string `json:"program"`
	Guide       string `json:"guide"`
}

const browserGuide = "Browser Use: on the approved node use exec argv=[agent-browser,skills,get,core] to load the installed CLI guide. Use a dedicated session and authorized browser identity; exec argv=[agent-browser,--session,NAME,snapshot,-i]."

var capabilityCatalog = []CapabilityDescriptor{
	{"agent-browser", "Agent Browser", "cli", "浏览器操作、网页快照与登录会话", "agent-browser", browserGuide},
	{"cua-driver", "Cua Driver", "mcp", "后台桌面操控、AX 控件树与单窗口截图", "cua-driver", "Native proxy: exec capability=cua-driver, operation=list_windows|get_window_state|click|type_text|press_key|set_value|invoke_menu|check_permissions|get_guide, arguments=JSON object. CLI fallback: exec argv=[\"cua-driver\",\"list-tools\"]; exec argv=[\"cua-driver\",\"describe\",\"get_window_state\"]; list_windows '{}' finds pid/window_id. get_window_state with include_screenshot=false returns AX tree; include_screenshot=true with screenshot_out_file writes a PNG readable via exec cat encoding=image. Use fresh element_token and delivery_mode=background."},
	{"git", "Git", "cli", "版本控制", "git", "exec argv=[\"git\",\"status\",\"--short\"]"},
	{"gh", "GitHub CLI", "cli", "GitHub 仓库与 PR", "gh", "exec argv=[\"gh\",\"--help\"]"},
	{"go", "Go", "cli", "Go 构建与测试", "go", "exec argv=[\"go\",\"version\"]; go test ./..."},
	{"node", "Node.js", "cli", "JavaScript 运行时", "node", "exec argv=[\"node\",\"--version\"]"},
	{"docker", "Docker", "cli", "容器运行时", "docker", "exec argv=[\"docker\",\"--version\"]"},
	{"rustc", "Rust", "cli", "Rust 编译器", "rustc", "exec argv=[\"rustc\",\"--version\"]"},
}
var cuaOperations = []string{"list_windows", "get_window_state", "click", "type_text", "press_key", "set_value", "invoke_menu", "check_permissions", "get_guide"}

var cuaAllowedArgs = map[string][]string{
	"list_windows":      {"pid", "on_screen_only"},
	"get_window_state":  {"pid", "window_id", "include_screenshot", "include_accessibility_tree", "tree_format", "max_elements", "max_depth", "query", "since", "max_dimension", "timeout_ms"},
	"click":             {"pid", "window_id", "element_token", "action", "delivery_mode"},
	"type_text":         {"pid", "window_id", "element_token", "text", "delivery_mode"},
	"press_key":         {"pid", "window_id", "element_token", "key", "delivery_mode"},
	"set_value":         {"pid", "window_id", "element_token", "value", "delivery_mode"},
	"invoke_menu":       {"pid", "window_id", "path", "delivery_mode"},
	"check_permissions": {},
	"get_guide":         {"topic"},
}

func descriptor(id string) (CapabilityDescriptor, bool) {
	for _, d := range capabilityCatalog {
		if d.ID == id {
			return d, true
		}
	}
	return CapabilityDescriptor{}, false
}

type capabilityView struct {
	Descriptor CapabilityDescriptor `json:"descriptor"`
	engine.CapabilityBinding
	ShellAllowed bool `json:"shell_allowed"`
	ProxyAllowed bool `json:"proxy_allowed"`
}

func capabilityShell(s *engine.Store, p engine.Principal) bool {
	if p.Admin {
		return true
	}
	w, e := s.Workspace(p, p.Workspace)
	return e == nil && w.Shell
}
func capabilityViews(s *engine.Store, p engine.Principal) ([]capabilityView, error) {
	bindings, e := s.CapabilityBindings()
	if e != nil {
		return nil, e
	}
	shell := capabilityShell(s, p)
	out := []capabilityView{}
	for _, b := range bindings {
		d, ok := descriptor(b.ID)
		if !ok || !p.AllowsNode(b.Node) || (!p.Admin && (!b.Enabled || !shell)) {
			continue
		}
		if b.CheckedAt > 0 && time.Now().UnixMilli()-b.CheckedAt > 86400000 {
			b.State = "stale"
		}
		if b.Node == "local" && ((b.ID == "cua-driver" && resolveCuaBinary() == "") || (b.ID == "agent-browser" && resolveBrowserBinary() == "")) {
			b.State = "missing"
		}
		out = append(out, capabilityView{Descriptor: d, CapabilityBinding: b, ShellAllowed: shell, ProxyAllowed: b.Enabled && b.Node == "local" && b.ID == "cua-driver" && (p.Admin || s.CapabilityGrant(p.Name, b.ID, b.Node))})
	}
	return out, nil
}

// A compact, authorized first-page directory for hosts that expose only nodes().
// No skill file is read and no upstream MCP process is started here.
func resourceDiscoverySummary(ctx context.Context, s *engine.Store, p engine.Principal) []string {
	const maxEntries = 32
	short := func(v string) string {
		r := []rune(strings.Join(strings.Fields(v), " "))
		if len(r) > 180 {
			return string(r[:180]) + "…"
		}
		return string(r)
	}
	lines := []string{}
	if caps, e := capabilityViews(s, p); e == nil {
		for _, c := range caps {
			if !c.Enabled || !c.ShellAllowed {
				continue
			}
			switch c.ID {
			case "agent-browser":
				lines = append(lines, fmt.Sprintf("browser node=%s state=%s: %s", c.Node, c.State, browserGuide))
			case "cua-driver":
				lines = append(lines, fmt.Sprintf("desktop node=%s state=%s: exec argv=[cua-driver,list-tools]; read fresh AX tree and prefer background delivery.", c.Node, c.State))
			}
			if len(lines) >= maxEntries {
				break
			}
		}
	}
	if skills, e := s.SkillViews(p); e == nil {
		n := 0
		for _, x := range skills {
			if !x.Enabled {
				continue
			}
			if n == maxEntries {
				lines = append(lines, "More skills: use skills/list or nodes(action=skills/list)")
				break
			}
			lines = append(lines, fmt.Sprintf("skill=%q description=%q uri=%s", short(fmt.Sprint(x.Entry.Frontmatter["name"])), short(fmt.Sprint(x.Entry.Frontmatter["description"])), x.Entry.URI))
			n++
		}
	}
	if reply, e := mcpLibraryDispatch(ctx, s, p, NodesArgs{Action: "mcp/list"}); e == nil {
		if servers, ok := reply.Structured["servers"].([]map[string]string); ok {
			for i, x := range servers {
				if i == maxEntries {
					lines = append(lines, "More MCP servers: nodes(action=mcp/list)")
					break
				}
				lines = append(lines, fmt.Sprintf("mcp=%s name=%q node=%s", x["id"], short(x["name"]), x["node"]))
			}
		}
	}
	return lines
}

type NodesArgs struct {
	URI        string `json:"uri,omitempty"`
	Cursor     string `json:"cursor,omitempty"`
	Action     string `json:"action,omitempty" jsonschema:"omit for node status; discover/describe for capabilities; skills/list, skills/get, skills/read for assigned skills"`
	Node       string `json:"node,omitempty"`
	Capability string `json:"capability,omitempty"`
	Operation  string `json:"operation,omitempty"`
}

func discoverCapabilities(ctx context.Context, s *engine.Store, p engine.Principal, v NodesArgs) (ToolReply, error) {
	views, e := capabilityViews(s, p)
	if e != nil {
		return ToolReply{}, e
	}
	filtered := []capabilityView{}
	for _, x := range views {
		if (v.Node == "" || x.Node == v.Node) && (v.Capability == "" || x.ID == v.Capability) && x.Enabled {
			filtered = append(filtered, x)
		}
	}
	if v.Action == "discover" {
		b, _ := json.Marshal(filtered)
		return ToolReply{Text: capabilityInstructions + "\n" + string(b), Structured: map[string]any{"capabilities": filtered}}, nil
	}
	if v.Action != "describe" || v.Capability == "" || v.Node == "" {
		return ToolReply{}, errors.New("nodes describe requires capability and node")
	}
	if len(filtered) != 1 {
		return ToolReply{}, engine.ErrDenied
	}
	x := filtered[0]
	out := map[string]any{"capability": x, "guide": x.Descriptor.Guide}
	text := x.Descriptor.Guide
	if x.ID == "cua-driver" {
		out["operations"] = cuaOperations
		if v.Operation != "" {
			if !slices.Contains(cuaOperations, v.Operation) {
				return ToolReply{}, engine.ErrDenied
			}
			if x.Node != "local" {
				return ToolReply{}, errors.New("remote schema: use exec argv=[cua-driver,describe,operation] on the approved node")
			}
			bin := resolveCuaBinary()
			if bin == "" {
				return ToolReply{}, engine.ErrNotFound
			}
			c, cancel := context.WithTimeout(ctx, 3*time.Second)
			defer cancel()
			b, e := exec.CommandContext(c, bin, "describe", v.Operation).Output()
			if e != nil {
				return ToolReply{}, e
			}
			if len(b) > 256<<10 {
				return ToolReply{}, errors.New("schema too large")
			}
			text += "\n" + string(b)
			if _, raw, ok := strings.Cut(string(b), "input_schema:\n"); ok {
				var schema map[string]any
				if json.Unmarshal([]byte(raw), &schema) == nil {
					out["input_schema"] = schema
					// The CLI schema remains complete; the broker has a strictly narrower contract.
					props, _ := schema["properties"].(map[string]any)
					brokerProps := map[string]any{}
					for _, key := range cuaAllowedArgs[v.Operation] {
						if v, ok := props[key]; ok {
							brokerProps[key] = v
						}
					}
					required := []string{}
					if v.Operation != "check_permissions" && v.Operation != "get_guide" && v.Operation != "list_windows" {
						required = append(required, "pid", "window_id")
					}
					if v.Operation == "click" || v.Operation == "type_text" || v.Operation == "set_value" {
						required = append(required, "element_token")
					}
					if old, ok := schema["required"].([]any); ok {
						for _, k := range old {
							if key, ok := k.(string); ok && slices.Contains(cuaAllowedArgs[v.Operation], key) && !slices.Contains(required, key) {
								required = append(required, key)
							}
						}
					}
					if _, ok := brokerProps["delivery_mode"]; ok {
						brokerProps["delivery_mode"] = map[string]any{"type": "string", "enum": []string{"background"}}
					}
					broker := map[string]any{"type": "object", "properties": brokerProps, "required": required, "additionalProperties": false}
					out["broker_schema"] = broker
					schemaBytes, _ := json.MarshalIndent(broker, "", "  ")
					text += "\n\nMagterm approved local broker schema (narrower than CLI):\n" + string(schemaBytes)
				}
			}
		}
	}
	return ToolReply{Text: text, Structured: out}, nil
}

// Detect executable replacement without starting the driver or reading its
// contents on each operation. This is a runtime identity, not a code signature.
func cuaExecutableIdentity(bin string) (string, error) {
	if bin == "" {
		return "", engine.ErrNotFound
	}
	resolved, e := filepath.EvalSymlinks(bin)
	if e != nil {
		return "", e
	}
	st, e := os.Stat(resolved)
	if e != nil {
		return "", e
	}
	if !st.Mode().IsRegular() {
		return "", engine.ErrDenied
	}
	return fmt.Sprintf("%s/%d/%d", resolved, st.Size(), st.ModTime().UnixNano()), nil
}

func invokeCapability(ctx context.Context, s *engine.Store, p engine.Principal, node string, v ExecArgs) (ToolReply, error) {
	if node != "local" || v.Capability != "cua-driver" || !p.AllowsNode(node) || !capabilityShell(s, p) || !slices.Contains(cuaOperations, v.Operation) {
		return ToolReply{}, engine.ErrDenied
	}
	if v.Command != "" || len(v.Argv) > 0 || v.PTY || v.KeepStdin || v.Background || v.Encoding != "" || v.Cwd != "" || len(v.Env) > 0 || v.Stdin != "" || v.StdinBase64 != "" || v.RequestID != "" {
		return ToolReply{}, errors.New("capability call cannot be combined with raw shell, encoding, streaming or idempotency options")
	}
	if v.Workspace != "" && !p.Allows(v.Workspace) {
		return ToolReply{}, engine.ErrDenied
	}
	views, e := capabilityViews(s, p)
	if e != nil {
		return ToolReply{}, e
	}
	allowed := false
	for _, x := range views {
		if x.Node == node && x.ID == v.Capability && x.ProxyAllowed {
			allowed = true
		}
	}
	if !allowed {
		return ToolReply{}, engine.ErrDenied
	}
	args := map[string]any{}
	for k, x := range v.Arguments {
		args[k] = x
	}
	// Deliberately restrict the local CUA adapter to known background operations.
	// This does not constrain a separately authorized unrestricted shell.

	for k := range args {
		if !slices.Contains(cuaAllowedArgs[v.Operation], k) {
			return ToolReply{}, fmt.Errorf("unsupported broker argument: %s", k)
		}
	}
	if mode, ok := args["delivery_mode"]; ok && mode != "background" {
		return ToolReply{}, errors.New("foreground delivery not supported by broker")
	}
	switch v.Operation {
	case "click", "type_text", "press_key", "set_value", "invoke_menu":
		args["delivery_mode"] = "background"
	}
	if v.Operation != "check_permissions" && v.Operation != "get_guide" && v.Operation != "list_windows" {
		if args["pid"] == nil || args["window_id"] == nil {
			return ToolReply{}, errors.New("explicit pid and window_id required")
		}
	}
	if v.Operation == "click" || v.Operation == "type_text" || v.Operation == "set_value" {
		if token, ok := args["element_token"].(string); !ok || token == "" {
			return ToolReply{}, errors.New("fresh AX element_token required")
		}
	}
	// CUA uses the same typed runtime lease and authorization lifecycle as
	// library MCP. Keep the stricter background broker contract above.
	bin := resolveCuaBinary()
	if bin == "" {
		return ToolReply{}, engine.ErrNotFound
	}
	identity, e := cuaExecutableIdentity(bin)
	if e != nil {
		return ToolReply{}, e
	}
	c, cancel := context.WithTimeout(ctx, 18*time.Second)
	defer cancel()
	authorize := func() error {
		fresh, e := s.CurrentCapabilityPrincipal(p)
		if e != nil {
			return e
		}
		now, e := capabilityViews(s, fresh)
		if e != nil {
			return e
		}
		for _, x := range now {
			if x.ID == v.Capability && x.Node == node && x.ProxyAllowed {
				current, e := cuaExecutableIdentity(resolveCuaBinary())
				if e != nil || current != identity {
					return engine.ErrDenied
				}
				return nil
			}
		}
		return engine.ErrDenied
	}
	var result *mcp.CallToolResult
	e = s.CapabilityRuntime.WithTransport(c, capability.Identity{Actor: p.Name, Resource: v.Capability, Node: node, Transport: "stdio", Revision: "builtin", Generation: identity}, func() (mcp.Transport, error) {
		return &mcp.CommandTransport{Command: exec.Command(bin, "mcp"), TerminateDuration: time.Second}, nil
	}, authorize, func(c context.Context, cs *mcp.ClientSession) error {
		if e := s.Audit(p.Name, "capability.invoke", node+"/"+v.Capability+"/"+v.Operation); e != nil {
			return e
		}
		var er error
		result, er = cs.CallTool(c, &mcp.CallToolParams{Name: v.Operation, Arguments: args})
		return er
	})
	if e != nil {
		return ToolReply{}, e
	}
	if result == nil {
		return ToolReply{}, errors.New("empty capability result")
	}
	// Preserve the actual MCP content array and structured result, not a flattened
	// representation. Add honest fallback text for text-only hosts.
	var texts []string
	var types []string
	for _, x := range result.Content {
		switch z := x.(type) {
		case *mcp.TextContent:
			texts = append(texts, z.Text)
		case *mcp.ImageContent:
			types = append(types, "image")
		case *mcp.AudioContent:
			types = append(types, "audio")
		case *mcp.EmbeddedResource:
			types = append(types, "resource")
		case *mcp.ResourceLink:
			types = append(types, "resource_link")
		}
	}
	if len(types) > 0 {
		note := "Native MCP payload: " + strings.Join(types, ", ") + "; model receipt is unknown. If only this text is visible, report that limitation; use AX text when available."
		result.Content = append(result.Content, &mcp.TextContent{Text: note})
		texts = append(texts, note)
	}
	b, e := json.Marshal(result)
	if e != nil {
		return ToolReply{}, e
	}
	if len(b)+len(strings.Join(texts, "\n")) > 6<<20 {
		return ToolReply{}, errors.New("capability response exceeds 6 MiB; request a narrower window snapshot")
	}
	return ToolReply{Text: strings.Join(texts, "\n"), Native: result, IsError: result.IsError}, nil
}
func (s Server) registerCapabilities(mux *http.ServeMux) {
	admin := func(fn func(http.ResponseWriter, *http.Request, engine.Principal)) http.HandlerFunc {
		return s.auth(func(w http.ResponseWriter, r *http.Request, p engine.Principal) {
			if !p.Admin {
				fail(w, engine.ErrDenied)
				return
			}
			fn(w, r, p)
		})
	}
	mux.HandleFunc("GET /api/v1/capabilities", admin(func(w http.ResponseWriter, r *http.Request, p engine.Principal) {
		v, e := capabilityViews(s.Store, p)
		if e != nil {
			fail(w, e)
			return
		}
		ns, e := s.Store.Nodes()
		if e != nil {
			fail(w, e)
			return
		}
		names := []string{"local"}
		sshNames := []string{}
		for _, n := range ns {
			names = append(names, n.Name)
			if n.IsNativeSSH() {
				sshNames = append(sshNames, n.Name)
			}
		}
		cs, e := s.Store.Clients(p)
		if e != nil {
			fail(w, e)
			return
		}
		grants := map[string]bool{}
		eligible := map[string]bool{}
		eligibleNodes := map[string][]string{}
		for _, c := range cs {
			if !c.Revoked {
				grants[c.Name] = s.Store.CapabilityGrant(c.Name, "cua-driver", "local")
				cp := engine.Principal{Name: c.Name, Workspace: c.Workspace, Grants: c.Grants}
				eligible[c.Name] = cp.AllowsNode("local") && capabilityShell(s.Store, cp)
				if capabilityShell(s.Store, cp) {
					for _, n := range names {
						if cp.AllowsNode(n) {
							eligibleNodes[c.Name] = append(eligibleNodes[c.Name], n)
						}
					}
				}
			}
		}
		write(w, 200, map[string]any{"catalog": capabilityCatalog, "bindings": v, "nodes": names, "clients": cs, "grants": grants, "eligible": eligible, "eligible_nodes": eligibleNodes, "ssh_nodes": sshNames, "instructions": capabilityInstructions, "runtime": s.Store.CapabilityRuntime.Snapshot()})
	}))
	mux.HandleFunc("PUT /api/v1/capabilities/binding", admin(func(w http.ResponseWriter, r *http.Request, p engine.Principal) {
		var x engine.CapabilityBinding
		if e := decode(w, r, &x); e != nil {
			fail(w, e)
			return
		}
		if _, ok := descriptor(x.ID); !ok {
			fail(w, engine.ErrNotFound)
			return
		}
		e := s.Store.SetCapabilityBinding(p, x.ID, x.Node, x.Enabled)
		respond(w, map[string]bool{"ok": true}, e)
	}))
	mux.HandleFunc("POST /api/v1/capabilities/probe", admin(func(w http.ResponseWriter, r *http.Request, p engine.Principal) {
		var x engine.CapabilityBinding
		if e := decode(w, r, &x); e != nil {
			fail(w, e)
			return
		}
		d, ok := descriptor(x.ID)
		if !ok {
			fail(w, engine.ErrNotFound)
			return
		}
		bs, e := s.Store.CapabilityBindings()
		if e != nil {
			fail(w, e)
			return
		}
		bound := false
		for _, b := range bs {
			if b.ID == x.ID && b.Node == x.Node && b.Enabled {
				bound = true
			}
		}
		if !bound {
			fail(w, engine.ErrDenied)
			return
		}
		state, version := "unknown", ""
		if x.Node == "local" {
			bin := d.Program
			if d.ID == "cua-driver" {
				bin = resolveCuaBinary()
			} else if d.ID == "agent-browser" {
				bin = resolveBrowserBinary()
			}
			if bin == "" {
				state = "missing"
			} else if path, er := exec.LookPath(bin); er != nil {
				state = "missing"
			} else {
				ctx, cancel := context.WithTimeout(r.Context(), 3*time.Second)
				defer cancel()
				flag := "--version"
				if d.ID == "go" {
					flag = "version"
				}
				b, er := exec.CommandContext(ctx, path, flag).Output()
				if er == nil {
					state = "ready"
					version = strings.TrimSpace(string(b))
					if len(version) > 512 {
						version = version[:512]
					}
				} else {
					state = "unavailable"
				}
			}
		} else {
			n, er := s.Store.Node(x.Node)
			if er != nil {
				fail(w, er)
				return
			}
			if !n.IsNativeSSH() {
				fail(w, errors.New("remote probe currently supports native SSH nodes only"))
				return
			}
			flag := "--version"
			if d.ID == "go" {
				flag = "version"
			}
			ms := 4000
			sec := 5
			raw, _ := json.Marshal(ExecArgs{Node: x.Node, Argv: []string{d.Program, flag}, WaitMs: &ms, TimeoutS: &sec})
			rep, er := LocalWithBase(s.Store, p, s.BaseURL)(r.Context(), "exec", raw)
			if er != nil || rep.IsError || strings.HasPrefix(rep.Text, "state=running") {
				state = "unavailable"
			} else {
				state = "ready"
				_, version, _ = strings.Cut(rep.Text, "\n")
				version = strings.TrimSpace(version)
				if len(version) > 512 {
					version = version[:512]
				}
			}
		}
		e = s.Store.UpdateCapabilityProbe(p, x.ID, x.Node, state, version)
		respond(w, map[string]string{"state": state, "version": version}, e)
	}))
	mux.HandleFunc("PUT /api/v1/capabilities/grant", admin(func(w http.ResponseWriter, r *http.Request, p engine.Principal) {
		var x struct {
			Actor   string `json:"actor"`
			Enabled bool   `json:"enabled"`
		}
		if e := decode(w, r, &x); e != nil {
			fail(w, e)
			return
		}
		e := s.Store.SetCapabilityGrant(p, x.Actor, "cua-driver", "local", x.Enabled)
		respond(w, map[string]bool{"ok": true}, e)
	}))
	mux.HandleFunc("GET /api/v1/capabilities/compatibility", admin(func(w http.ResponseWriter, r *http.Request, p engine.Principal) {
		reports, e := s.Store.CompatibilityReports(p)
		if e != nil {
			fail(w, e)
			return
		}
		cs, e := s.Store.Clients(p)
		if e != nil {
			fail(w, e)
			return
		}
		obs := map[string]engine.MCPObservation{}
		protocols := map[string]ProtocolStatus{}
		for _, c := range cs {
			if !c.Revoked {
				obs[c.Name] = s.Store.MCP.Get(c.Name)
				protocols[c.Name] = protocolStatus(s.Store, c.Name, c.Grants.ConfirmBeforeExec)
			}
		}
		write(w, 200, map[string]any{"reports": reports, "observations": obs, "version": engine.Version, "protocols": protocols})
	}))
	mux.HandleFunc("PUT /api/v1/capabilities/compatibility", admin(func(w http.ResponseWriter, r *http.Request, p engine.Principal) {
		var v engine.CompatibilityReport
		if e := decode(w, r, &v); e != nil {
			fail(w, e)
			return
		}
		e := s.Store.SetCompatibilityReport(p, v)
		respond(w, map[string]bool{"ok": true}, e)
	}))
}
