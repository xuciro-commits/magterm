package gateway

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"magterm/internal/capability"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"magterm/internal/engine"
	"magterm/internal/mcp"
)

const cuaGuide = "Native proxy: exec(node=NODE, capability=\"cua-driver\", operation=OP, arguments={...}, request_id=..., yield_ms=...). Prefer run_steps with observe:{} to batch actions + waits + structural AX diff in one round-trip, and agent_display(action=\"create\") for off-screen background work without touching the physical monitor. Password fields are protected from plaintext read/write. Discover full tool catalog via nodes(action=\"describe\", node=NODE, capability=\"cua-driver\") and single-tool schema via operation=NAME."

const capabilityInstructions = "Use nodes(action=discover|describe) for desktop/browser/MCP/skills discovery. Cua Driver prefers run_steps(observe:{}) and AX/agent_display background delivery. " + browserGuide

type CapabilityDescriptor struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	Kind        string `json:"kind"`
	Description string `json:"description"`
	Program     string `json:"program"`
	Guide       string `json:"guide"`
}

const browserGuide = "Browser Use: on the approved node use exec argv=[agent-browser,skills,get,core] to load the installed CLI guide. Use a dedicated session and authorized browser identity; exec argv=[agent-browser,--session,NAME,snapshot,-i]."

const humanGuide = `Resumable Human Handoff (no extra MCP tools needed): exec(node=NODE, capability="human", operation="ask"|"confirm"|"handoff", arguments={"prompt":"...","choices":[...],"allow_input":true,"ttl_s":1800}, request_id=..., yield_ms=15000). If unanswered within yield_ms, returns state=waiting_for_human + job=mcpjob-...; resume via io(id="mcpjob-...") or check jobs().`

var capabilityCatalog = []CapabilityDescriptor{
	{"agent-browser", "自动操作网页浏览器", "cli", "让 AI 打开网页、查资料、填表，并复用你已登录的网站状态", "agent-browser", browserGuide},
	{"cua-driver", "操控电脑桌面软件", "mcp", "让 AI 在后台查看窗口、截图和点按桌面软件，默认不抢你的鼠标", "cua-driver", cuaGuide},
	{"human", "遇到问题向你发通知确认", "builtin", "遇到验证码、扫码登录或重要操作时先停下发通知，等你拍板后再继续", "", humanGuide},
	{"collab", "多智能体协同与顺风捎话", "builtin", "查看同场在岗 AI 工牌动态、互发协作口信或挂起待命接单", "", collabGuide},
	{"glass", "远程画面亲自接管", "cli", "遇到滑块、扫码或人脸验证时，生成一次性网页画面让你亲自点按几秒钟", "glass", glassGuide},
}

var cuaDeprecatedOps = []string{
	"get_accessibility_tree",
	"install_ffmpeg",
	"replay_trajectory",
}

const remoteCuaShellCmd = `for b in /opt/homebrew/bin/cua-driver /usr/local/bin/cua-driver "/Applications/CuaDriver.app/Contents/MacOS/cua-driver" "$(command -v cua-driver 2>/dev/null)"; do if [ -n "$b" ] && [ -x "$b" ]; then exec "$b" mcp; fi; done; echo "cua-driver not found" >&2; exit 127`

type TrackedVirtualDisplay struct {
	Actor     string `json:"actor"`
	Node      string `json:"node"`
	DisplayID int    `json:"display_id"`
	Name      string `json:"name,omitempty"`
	Session   string `json:"session,omitempty"`
	CreatedAt int64  `json:"created_at"`
}

var (
	cuaStateMu            sync.Mutex
	secureTokensByNode    = map[string][]string{}
	trackedDisplaysByNode = map[string][]TrackedVirtualDisplay{}

	reSnapID       = regexp.MustCompile(`\bs[0-9a-f]{8}\b`)
	reExplicitTok  = regexp.MustCompile(`\b(s[0-9a-f]{8}:[0-9]+)\b`)
	reBracketedRow = regexp.MustCompile(`\[(\d+)\]`)
	reQuotedValue  = regexp.MustCompile(`(?i)(\bvalue\s*[:=]\s*)"([^"]*)"`)
)

func recordSecureToken(node, tok string) {
	if tok == "" {
		return
	}
	cuaStateMu.Lock()
	defer cuaStateMu.Unlock()
	list := secureTokensByNode[node]
	if slices.Contains(list, tok) {
		return
	}
	if len(list) >= 512 {
		list = list[len(list)-511:]
	}
	secureTokensByNode[node] = append(list, tok)
}

func isSecureToken(node, tok string) bool {
	if tok == "" {
		return false
	}
	cuaStateMu.Lock()
	defer cuaStateMu.Unlock()
	return slices.Contains(secureTokensByNode[node], tok)
}

func isPasswordRole(role string) bool {
	r := strings.ToLower(strings.TrimSpace(role))
	r = strings.ReplaceAll(r, "_", "")
	r = strings.ReplaceAll(r, "-", "")
	return strings.Contains(r, "securetextfield") || r == "password" || r == "axpasswordfield"
}

func lineLooksSecureField(line string) bool {
	lower := strings.ToLower(line)
	return strings.Contains(lower, "securetextfield") ||
		strings.Contains(lower, "secure_text_field") ||
		strings.Contains(lower, `role="password"`) ||
		strings.Contains(lower, `"role":"password"`) ||
		strings.Contains(lower, `type="password"`)
}

var reJSONFieldVal = regexp.MustCompile(`(?i)("(?:value|axvalue|raw_value|password|secret_value)"\s*:\s*)"([^"]*)"`)

func mapRepresentsPasswordField(m map[string]any) bool {
	if m == nil {
		return false
	}
	for _, k := range []string{"role", "subrole", "ax_role", "ax_subrole", "type", "input_type", "field_type", "control_type"} {
		if s, ok := m[k].(string); ok && (isPasswordRole(s) || strings.EqualFold(strings.TrimSpace(s), "password") || lineLooksSecureField(s)) {
			return true
		}
	}
	for _, k := range []string{"secure", "is_password", "password_field", "protected"} {
		if b, ok := m[k].(bool); ok && b {
			return true
		}
	}
	return false
}

func scrubStructuredCuaNode(node string, snapID *string, v any) any {
	switch x := v.(type) {
	case map[string]any:
		for _, k := range []string{"snapshot_id", "capture_id", "snap_id"} {
			if s, ok := x[k].(string); ok {
				if m := reSnapID.FindString(s); m != "" {
					*snapID = m
				}
			}
		}
		isSecure := mapRepresentsPasswordField(x)
		if isSecure {
			for _, tk := range []string{"element_token", "token", "ref", "id"} {
				if s, ok := x[tk].(string); ok && strings.TrimSpace(s) != "" {
					recordSecureToken(node, strings.TrimSpace(s))
				}
			}
			if *snapID != "" {
				for _, ik := range []string{"index", "row", "element_index"} {
					if idx := toInt(x[ik]); idx > 0 || x[ik] == 0 || x[ik] == float64(0) {
						recordSecureToken(node, fmt.Sprintf("%s:%d", *snapID, idx))
					}
				}
			}
		}
		out := make(map[string]any, len(x))
		for k, val := range x {
			lk := strings.ToLower(strings.TrimSpace(k))
			if isSecure && (lk == "value" || lk == "axvalue" || lk == "raw_value" || lk == "text" || lk == "current_value" || lk == "typed_value") {
				if s, ok := val.(string); ok && s != "" {
					out[k] = "[REDACTED]"
					continue
				}
			}
			out[k] = scrubStructuredCuaNode(node, snapID, val)
		}
		return out
	case []any:
		out := make([]any, len(x))
		for i, item := range x {
			out[i] = scrubStructuredCuaNode(node, snapID, item)
		}
		return out
	default:
		return v
	}
}

func sanitizeCuaResult(node string, res *mcp.CallToolResult) {
	if res == nil {
		return
	}
	snapID := ""
	findSnap := func(s string) {
		if m := reSnapID.FindString(s); m != "" {
			snapID = m
		}
	}
	if res.StructuredContent != nil {
		if b, err := json.Marshal(res.StructuredContent); err == nil {
			findSnap(string(b))
			var generic any
			if json.Unmarshal(b, &generic) == nil {
				res.StructuredContent = scrubStructuredCuaNode(node, &snapID, generic)
			}
		}
	}
	for _, c := range res.Content {
		tc, ok := c.(*mcp.TextContent)
		if !ok || tc.Text == "" {
			continue
		}
		findSnap(tc.Text)
		trimmed := strings.TrimSpace(tc.Text)
		if (strings.HasPrefix(trimmed, "{") && strings.HasSuffix(trimmed, "}")) || (strings.HasPrefix(trimmed, "[") && strings.HasSuffix(trimmed, "]")) {
			var generic any
			if json.Unmarshal([]byte(trimmed), &generic) == nil {
				scrubbed := scrubStructuredCuaNode(node, &snapID, generic)
				if b, mErr := json.Marshal(scrubbed); mErr == nil {
					tc.Text = string(b)
					continue
				}
			}
		}
		lines := strings.Split(tc.Text, "\n")
		changed := false
		for i, line := range lines {
			if m := reSnapID.FindString(line); m != "" {
				snapID = m
			}
			if !lineLooksSecureField(line) {
				continue
			}
			for _, m := range reExplicitTok.FindAllStringSubmatch(line, -1) {
				recordSecureToken(node, m[1])
			}
			if snapID != "" {
				if m := reBracketedRow.FindStringSubmatch(line); len(m) == 2 {
					recordSecureToken(node, snapID+":"+m[1])
				}
			}
			redacted := reQuotedValue.ReplaceAllString(line, `$1"[REDACTED]"`)
			redacted = reJSONFieldVal.ReplaceAllString(redacted, `$1"[REDACTED]"`)
			if redacted != line {
				lines[i] = redacted
				changed = true
			}
		}
		if changed {
			tc.Text = strings.Join(lines, "\n")
		}
	}
}

func mergeCapabilityRequestID(topReqID string, args map[string]any) (string, error) {
	top := strings.TrimSpace(topReqID)
	var sub string
	if args != nil {
		if raw, ok := args["request_id"]; ok && raw != nil {
			s, okStr := raw.(string)
			if !okStr {
				return "", engine.WithEffect(errors.New("invalid arguments.request_id"), engine.EffectNone)
			}
			sub = strings.TrimSpace(s)
		}
	}
	if top != "" && sub != "" && top != sub {
		return "", engine.WithEffect(errors.New("conflicting top-level request_id and arguments.request_id"), engine.EffectNone)
	}
	if top != "" {
		return top, nil
	}
	return sub, nil
}

func checkStepPasswordGuard(node, op string, args map[string]any) error {
	switch op {
	case "set_value", "type_text", "browser_type":
		if role, _ := args["role"].(string); isPasswordRole(role) {
			return errors.New("refused plaintext write to password field (effect=none); ask the user to enter credentials")
		}
		if tok, _ := args["element_token"].(string); isSecureToken(node, tok) {
			return errors.New("refused plaintext write to password element_token (effect=none); ask the user to enter credentials")
		}
	}
	return nil
}

func checkCuaPasswordGuard(node, op string, args map[string]any) error {
	if err := checkStepPasswordGuard(node, op, args); err != nil {
		return err
	}
	if op != "run_steps" || args == nil {
		return nil
	}
	rawSteps, ok := args["steps"].([]any)
	if !ok {
		return nil
	}
	for _, item := range rawSteps {
		stepMap, ok := item.(map[string]any)
		if !ok {
			continue
		}
		if toolName, ok := stepMap["tool"].(string); ok {
			stepArgs, _ := stepMap["args"].(map[string]any)
			if err := checkStepPasswordGuard(node, toolName, stepArgs); err != nil {
				return err
			}
			continue
		}
		for k, v := range stepMap {
			if k == "wait_for" || k == "expect" || k == "timeout_ms" {
				continue
			}
			if stepArgs, ok := v.(map[string]any); ok {
				if err := checkStepPasswordGuard(node, k, stepArgs); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

func ActiveVirtualDisplays() []TrackedVirtualDisplay {
	cuaStateMu.Lock()
	defer cuaStateMu.Unlock()
	var out []TrackedVirtualDisplay
	for _, list := range trackedDisplaysByNode {
		out = append(out, list...)
	}
	return out
}

func recordAgentDisplayOp(actor, node string, args map[string]any, res *mcp.CallToolResult) {
	if res == nil || res.IsError {
		return
	}
	action, _ := args["action"].(string)
	switch action {
	case "create":
		id := extractDisplayID(res)
		if id <= 0 {
			return
		}
		name, _ := args["name"].(string)
		session, _ := args["session"].(string)
		cuaStateMu.Lock()
		list := trackedDisplaysByNode[node]
		list = slices.DeleteFunc(list, func(d TrackedVirtualDisplay) bool { return d.DisplayID == id })
		list = append(list, TrackedVirtualDisplay{
			Actor:     actor,
			Node:      node,
			DisplayID: id,
			Name:      name,
			Session:   session,
			CreatedAt: time.Now().UnixMilli(),
		})
		trackedDisplaysByNode[node] = list
		cuaStateMu.Unlock()
	case "remove":
		id := toInt(args["display_id"])
		if id <= 0 {
			return
		}
		cuaStateMu.Lock()
		trackedDisplaysByNode[node] = slices.DeleteFunc(trackedDisplaysByNode[node], func(d TrackedVirtualDisplay) bool {
			return d.DisplayID == id
		})
		cuaStateMu.Unlock()
	}
}

func toInt(v any) int {
	switch x := v.(type) {
	case int:
		return x
	case int64:
		return int(x)
	case float64:
		return int(x)
	case json.Number:
		n, _ := x.Int64()
		return int(n)
	}
	return 0
}

func extractDisplayID(res *mcp.CallToolResult) int {
	parseMap := func(m map[string]any) int {
		if id := toInt(m["display_id"]); id > 0 {
			return id
		}
		if id := toInt(m["id"]); id > 0 {
			return id
		}
		if d, ok := m["display"].(map[string]any); ok {
			if id := toInt(d["display_id"]); id > 0 {
				return id
			}
			if id := toInt(d["id"]); id > 0 {
				return id
			}
		}
		return 0
	}
	if m, ok := res.StructuredContent.(map[string]any); ok {
		if id := parseMap(m); id > 0 {
			return id
		}
	}
	for _, c := range res.Content {
		if tc, ok := c.(*mcp.TextContent); ok {
			var m map[string]any
			if json.Unmarshal([]byte(tc.Text), &m) == nil {
				if id := parseMap(m); id > 0 {
					return id
				}
			}
		}
	}
	return 0
}

func takeDisplaysForCleanup(actor, node string) []TrackedVirtualDisplay {
	cuaStateMu.Lock()
	defer cuaStateMu.Unlock()
	var victims []TrackedVirtualDisplay
	for n, list := range trackedDisplaysByNode {
		if node != "" && n != node {
			continue
		}
		var keep []TrackedVirtualDisplay
		for _, d := range list {
			if actor == "" || d.Actor == actor {
				victims = append(victims, d)
			} else {
				keep = append(keep, d)
			}
		}
		if len(keep) == 0 {
			delete(trackedDisplaysByNode, n)
		} else {
			trackedDisplaysByNode[n] = keep
		}
	}
	return victims
}

func cleanupCuaResources(s *engine.Store, actor, node string) {
	victims := takeDisplaysForCleanup(actor, node)
	for _, d := range victims {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		if d.Node == "local" {
			if bin := resolveCuaBinary(); bin != "" {
				raw, _ := json.Marshal(map[string]any{"action": "remove", "display_id": d.DisplayID})
				_ = exec.CommandContext(ctx, bin, "agent_display", string(raw)).Run()
			}
		} else if n, err := s.Node(d.Node); err == nil && n.IsNativeSSH() {
			raw, _ := json.Marshal(map[string]any{"action": "remove", "display_id": d.DisplayID})
			if cmd, cErr := s.MCPCommandConfig(n, "cua-driver", []string{"agent_display", string(raw)}, "", nil); cErr == nil {
				_ = cmd.Run()
			}
		}
		cancel()
	}
	if s != nil {
		s.CapabilityRuntime.Invalidate(actor, "cua-driver")
	}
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
	_, e := s.Workspace(p, p.Workspace)
	return e == nil
}

func capabilityViews(s *engine.Store, p engine.Principal) ([]capabilityView, error) {
	bindings, e := s.CapabilityBindings()
	if e != nil {
		return nil, e
	}
	shell := capabilityShell(s, p)
	seenCuaNode := map[string]bool{}
	out := []capabilityView{}
	for _, b := range bindings {
		if b.ID == "cua-driver" {
			seenCuaNode[b.Node] = true
		}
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
		proxyOK := b.Enabled && b.ID == "cua-driver" && (p.Admin || s.CapabilityGrant(p.Name, b.ID, b.Node))
		out = append(out, capabilityView{Descriptor: d, CapabilityBinding: b, ShellAllowed: shell, ProxyAllowed: proxyOK})
	}
	if p.Admin {
		if d, ok := descriptor("cua-driver"); ok {
			if ns, err := s.Nodes(); err == nil {
				for _, n := range ns {
					if seenCuaNode[n.Name] || !p.AllowsNode(n.Name) {
						continue
					}
					out = append(out, capabilityView{
						Descriptor: d,
						CapabilityBinding: engine.CapabilityBinding{
							ID:      "cua-driver",
							Node:    n.Name,
							Enabled: true,
							State:   "unknown",
						},
						ShellAllowed: true,
						ProxyAllowed: true,
					})
				}
			}
		}
	}
	if d, ok := descriptor("glass"); ok && (p.Admin || shell) && p.AllowsNode("local") && resolveGlassBinary() != "" {
		alreadyBound := false
		for _, x := range out {
			if x.ID == "glass" && x.Node == "local" {
				alreadyBound = true
				break
			}
		}
		if !alreadyBound {
			out = append(out, capabilityView{
				Descriptor: d,
				CapabilityBinding: engine.CapabilityBinding{
					ID:      "glass",
					Node:    "local",
					Enabled: true,
					State:   "ready",
				},
				ShellAllowed: shell,
				ProxyAllowed: false,
			})
		}
	}
	if d, ok := descriptor("human"); ok && (p.Admin || shell) && p.AllowsNode("local") {
		out = append(out, capabilityView{
			Descriptor: d,
			CapabilityBinding: engine.CapabilityBinding{
				ID:      "human",
				Node:    "local",
				Enabled: true,
				State:   "ready",
			},
			ShellAllowed: shell,
			ProxyAllowed: false,
		})
	}
	if d, ok := descriptor("collab"); ok && (p.Admin || (shell && p.AllowsCollab())) && p.AllowsNode("local") {
		out = append(out, capabilityView{
			Descriptor: d,
			CapabilityBinding: engine.CapabilityBinding{
				ID:      "collab",
				Node:    "local",
				Enabled: true,
				State:   "ready",
			},
			ShellAllowed: shell,
			ProxyAllowed: false,
		})
	}
	return out, nil
}

func cuaNodeAccess(s *engine.Store, p engine.Principal, node string) error {
	if node == "" {
		node = "local"
	}
	fresh, e := s.CurrentPrincipal(p)
	if e != nil {
		return e
	}
	if !fresh.AllowsNode(node) || !capabilityShell(s, fresh) {
		return engine.ErrDenied
	}
	if node != "local" {
		if _, err := s.Node(node); err != nil {
			return err
		}
	}
	bindings, e := s.CapabilityBindings()
	if e != nil {
		return e
	}
	found := false
	enabled := false
	for _, b := range bindings {
		if b.ID == "cua-driver" && b.Node == node {
			found = true
			enabled = b.Enabled
			break
		}
	}
	if found && !enabled {
		return engine.ErrDenied
	}
	if !found && !fresh.Admin {
		return engine.ErrDenied
	}
	if !fresh.Admin && !s.CapabilityGrant(fresh.Name, "cua-driver", node) {
		return engine.ErrDenied
	}
	return nil
}

func withCuaSession(ctx context.Context, s *engine.Store, p engine.Principal, node string, fn func(context.Context, *mcp.ClientSession) error) error {
	if e := cuaNodeAccess(s, p, node); e != nil {
		return e
	}
	if node == "local" {
		bin := resolveCuaBinary()
		if bin == "" {
			return engine.ErrNotFound
		}
		identity, e := cuaExecutableIdentity(bin)
		if e != nil {
			return e
		}
		authorize := func() error {
			if err := cuaNodeAccess(s, p, "local"); err != nil {
				return err
			}
			cur, err := cuaExecutableIdentity(resolveCuaBinary())
			if err != nil || cur != identity {
				return engine.ErrDenied
			}
			return nil
		}
		key := capability.Identity{Actor: p.Name, Resource: "cua-driver", Node: "local", Transport: "stdio", Revision: "builtin", Generation: identity}
		return s.CapabilityRuntime.WithTransport(ctx, key, func() (mcp.Transport, error) {
			cmd := exec.Command(bin, "mcp")
			cmd.Env = engine.LoginEnv()
			return &mcp.CommandTransport{Command: cmd, TerminateDuration: time.Second}, nil
		}, authorize, fn)
	}

	target, e := s.Node(node)
	if e != nil {
		return e
	}
	if !target.IsNativeSSH() {
		return errors.New("non-SSH remote CUA session must dispatch via remote endpoint")
	}
	rawTarget, _ := json.Marshal(target)
	gen := fmt.Sprintf("%x", sha256.Sum256(rawTarget))
	authorize := func() error {
		if err := cuaNodeAccess(s, p, node); err != nil {
			return err
		}
		cur, err := s.Node(node)
		if err != nil || !reflect.DeepEqual(cur, target) {
			return engine.ErrDenied
		}
		return nil
	}
	key := capability.Identity{Actor: p.Name, Resource: "cua-driver", Node: node, Transport: "ssh", Revision: "builtin", Generation: gen}
	return s.CapabilityRuntime.WithTransport(ctx, key, func() (mcp.Transport, error) {
		cmd, err := s.MCPCommandConfig(target, "/bin/sh", []string{"-lc", remoteCuaShellCmd}, "", nil)
		if err != nil {
			return nil, err
		}
		return &mcp.CommandTransport{Command: cmd, TerminateDuration: time.Second}, nil
	}, authorize, fn)
}

func isRemoteDaemonCuaNode(s *engine.Store, node string) (engine.Node, bool, error) {
	if node == "" || node == "local" {
		return engine.Node{}, false, nil
	}
	n, err := s.Node(node)
	if err != nil {
		return engine.Node{}, false, err
	}
	return n, !n.IsNativeSSH(), nil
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
				lines = append(lines, fmt.Sprintf("desktop node=%s state=%s: prefer exec(node=%q,capability=\"cua-driver\",operation=\"run_steps\",arguments={...}) and agent_display virtual screens.", c.Node, c.State, c.Node))
			case "glass":
				lines = append(lines, fmt.Sprintf("visual_takeover node=%s state=%s: exec(node=%q,capability=\"glass\",operation=\"request_takeover\",arguments={\"prompt\":\"...\"}) sends a private one-time browser takeover link to the owner.", c.Node, c.State, c.Node))
			case "collab":
				lines = append(lines, fmt.Sprintf("collab node=%s state=%s: exec(capability=\"collab\",operation=\"board\"|\"checkin\"|\"send\"|\"reply\"|\"ack\"|\"inbox\"|\"wait\"|\"wake\",arguments={...}) inspects peer workers and exchanges out-of-band messages (From auto-derived; quote-reply via reply_to).", c.Node, c.State))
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
	AckIDs     []string `json:"ack_ids,omitempty" jsonschema:"explicitly acknowledge received collab message IDs in this conversation"`
	Handle     string   `json:"handle,omitempty" jsonschema:"conversation handle from this chat"`
	URI        string   `json:"uri,omitempty"`
	Cursor     string   `json:"cursor,omitempty"`
	Action     string   `json:"action,omitempty" jsonschema:"omit for node status; discover/describe for capabilities; skills/list, skills/get, skills/read for assigned skills"`
	Node       string   `json:"node,omitempty"`
	Capability string   `json:"capability,omitempty"`
	Operation  string   `json:"operation,omitempty"`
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
	if x.ID == "glass" {
		schema := map[string]any{
			"type": "object",
			"properties": map[string]any{
				"prompt":    map[string]any{"type": "string", "description": "Reason the owner needs to visually inspect or take over"},
				"anywhere":  map[string]any{"type": "boolean", "description": "Allow browser connection from outside tailnet/LAN (default true)"},
				"view_only": map[string]any{"type": "boolean", "description": "Read-only screen viewing without input"},
				"duration":  map[string]any{"type": "string", "description": "Bounded pass duration: 15m, 30m, 1h, 2h, 4h, 24h"},
				"ttl_s":     map[string]any{"type": "integer", "description": "Handoff wait window in seconds (default 1800)"},
			},
		}
		out["operations"] = []string{"status", "request_takeover"}
		out["input_schema"] = schema
		out["broker_schema"] = schema
		return ToolReply{Text: text, Structured: out}, nil
	}
	if x.ID == "human" {
		schema := map[string]any{
			"type": "object",
			"properties": map[string]any{
				"prompt":      map[string]any{"type": "string", "description": "Question, 2FA prompt, or risky action summary shown to the owner"},
				"choices":     map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": "Optional quick-reply buttons"},
				"allow_input": map[string]any{"type": "boolean", "description": "Allow free-text / verification code input"},
				"ttl_s":       map[string]any{"type": "integer", "description": "Expiration seconds (default 1800)"},
			},
			"required": []string{"prompt"},
		}
		out["operations"] = []string{"ask", "confirm", "handoff"}
		out["input_schema"] = schema
		out["broker_schema"] = schema
		return ToolReply{Text: text, Structured: out}, nil
	}
	if x.ID == "collab" {
		schema := map[string]any{
			"type": "object",
			"properties": map[string]any{
				"handle":       map[string]any{"type": "string", "description": "Conversation handle (ch_...) echoed on prior call in this chat"},
				"role":         map[string]any{"type": "string", "description": "Short role label for checkin (e.g. 前端开发 / 后端审计)"},
				"summary":      map[string]any{"type": "string", "description": "Brief status summary for checkin"},
				"claims":       map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": "Advisory file paths currently being edited"},
				"to":           map[string]any{"type": "string", "description": "Target worker (e.g. chatgpt#1), unambiguous client (chatgpt), owner, *, or cwd:/path; omit when reply_to is set"},
				"reply_to":     map[string]any{"type": "string", "description": "Message ID (cm_...) being replied to; auto-resolves recipient & links thread_id"},
				"kind":         map[string]any{"type": "string", "description": "Message kind: task, question, review, contract, reply, note"},
				"body":         map[string]any{"type": "string", "description": "Message content (From is strictly gateway-derived; never pass from)"},
				"thread_id":    map[string]any{"type": "string", "description": "Optional thread identifier"},
				"timeout_s":    map[string]any{"type": "integer", "description": "Optional standby wait seconds for wait operation"},
				"worker":       map[string]any{"type": "string", "description": "Exact recipient worker for wake"},
				"message_id":   map[string]any{"type": "string", "description": "Existing pending message sent by this conversation; for wake"},
				"host_kind":    map[string]any{"type": "string", "enum": []string{"chatgpt-web", "gemini-macos", "codex-cli", "claude-cli", "gemini-cli"}, "description": "Optional proposed host locator for checkin"},
				"host_locator": map[string]any{"type": "string", "description": "Proposed exact conversation URL, AX identifier, or CLI session UUID; requires owner confirmation"},
				"message_ids":  map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": "IDs explicitly received; for ack operation"},
				"listen":       map[string]any{"type": "boolean", "description": "checkin: true to renew work listening intent; false when finished"},
			},
		}
		out["operations"] = []string{"checkin", "board", "send", "reply", "ack", "inbox", "wait", "wake"}
		out["input_schema"] = schema
		out["broker_schema"] = schema
		return ToolReply{Text: text, Structured: out}, nil
	}
	if x.ID != "cua-driver" {
		return ToolReply{Text: text, Structured: out}, nil
	}
	if v.Operation != "" && slices.Contains(cuaDeprecatedOps, v.Operation) {
		return ToolReply{}, fmt.Errorf("operation %q is deprecated and disabled (effect=none)", v.Operation)
	}
	if !x.ProxyAllowed {
		return ToolReply{}, engine.ErrDenied
	}
	if n, remoteDaemon, err := isRemoteDaemonCuaNode(s, v.Node); err != nil {
		return ToolReply{}, err
	} else if remoteDaemon {
		rem, rErr := pinnedRemote(s, n, 20*time.Second)
		if rErr != nil {
			return ToolReply{}, rErr
		}
		fwd := v
		fwd.Node = "local"
		raw, _ := json.Marshal(fwd)
		rep, dErr := rem.Dispatch(ctx, "nodes", raw)
		if dErr != nil {
			return ToolReply{}, dErr
		}
		if capMap, ok := rep.Structured["capability"].(map[string]any); ok {
			capMap["node"] = v.Node
		}
		rep.Text = "node=" + v.Node + "\n" + rep.Text
		return rep, nil
	}

	cctx, cancel := context.WithTimeout(ctx, 12*time.Second)
	defer cancel()
	e = withCuaSession(cctx, s, p, v.Node, func(c context.Context, cs *mcp.ClientSession) error {
		if v.Operation == "" {
			var names []string
			var toolsSummary []map[string]string
			for t, err := range cs.Tools(c, nil) {
				if err != nil {
					return err
				}
				if slices.Contains(cuaDeprecatedOps, t.Name) {
					continue
				}
				names = append(names, t.Name)
				desc := []rune(t.Description)
				if len(desc) > 220 {
					desc = desc[:220]
				}
				toolsSummary = append(toolsSummary, map[string]string{"name": t.Name, "description": string(desc)})
			}
			out["operations"] = names
			out["tools"] = toolsSummary
			rawTools, _ := json.Marshal(names)
			text += "\noperations=" + string(rawTools)
			return nil
		}
		for t, err := range cs.Tools(c, nil) {
			if err != nil {
				return err
			}
			if t.Name == v.Operation {
				out["tool"] = t
				out["input_schema"] = t.InputSchema
				out["broker_schema"] = t.InputSchema
				schemaBytes, _ := json.MarshalIndent(t.InputSchema, "", "  ")
				text += "\n\n" + t.Name + ": " + t.Description + "\ninput_schema:\n" + string(schemaBytes)
				return nil
			}
		}
		return engine.ErrNotFound
	})
	if e != nil {
		return ToolReply{}, e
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

func invokeHumanCapability(ctx context.Context, s *engine.Store, p engine.Principal, node string, v ExecArgs) (ToolReply, error) {
	if v.Command != "" || len(v.Argv) > 0 || v.PTY || v.KeepStdin || v.Encoding != "" || v.Cwd != "" || len(v.Env) > 0 || v.Stdin != "" || v.StdinBase64 != "" {
		return ToolReply{}, engine.WithEffect(errors.New("human capability cannot be combined with shell or stdin options"), engine.EffectNone)
	}
	if IsHumanGateStopped(s) {
		return ToolReply{}, engine.WithEffect(errors.New("智能体已被主人紧急熔断停止"), engine.EffectNone)
	}
	if !p.Admin && !capabilityShell(s, p) {
		return ToolReply{}, engine.WithEffect(engine.ErrDenied, engine.EffectNone)
	}
	args := v.Arguments
	prompt, _ := args["prompt"].(string)
	if prompt == "" {
		prompt, _ = args["text"].(string)
	}
	allowInput := v.Operation != "confirm"
	if b, ok := args["allow_input"].(bool); ok {
		allowInput = b
	}
	var choices []string
	if rawC, ok := args["choices"].([]any); ok {
		for _, item := range rawC {
			if str, ok := item.(string); ok {
				choices = append(choices, str)
			}
		}
	}
	reqID, rErr := mergeCapabilityRequestID(v.RequestID, args)
	if rErr != nil {
		return ToolReply{}, rErr
	}
	ttlS := toInt(args["ttl_s"])
	started := time.Now()
	j, rec, reused, err := s.StartHumanAsk(p, engine.HumanAskSpec{
		Node:       node,
		Kind:       v.Operation,
		Prompt:     prompt,
		Choices:    choices,
		AllowInput: allowInput,
		TTLS:       ttlS,
		RequestID:  reqID,
	})
	if err != nil {
		return ToolReply{}, err
	}
	if !reused {
		notifyHumanAskCreated(s, rec)
	}
	wait := 0
	if !v.Background {
		wait = resolveYieldMs(v.YieldMs, v.WaitMs, DefaultYieldMs, started)
	}
	rep, err := awaitRPCLaunch(ctx, s, p, j, wait)
	if err != nil {
		return ToolReply{}, err
	}
	if node != "local" {
		rep.Text = attachNodeHeader(rep.Text, node)
	}
	return rep, nil
}

func invokeCapability(ctx context.Context, s *engine.Store, p engine.Principal, node string, v ExecArgs) (ToolReply, error) {
	if node == "" {
		node = "local"
	}
	if v.Capability == "human" {
		return invokeHumanCapability(ctx, s, p, node, v)
	}
	if v.Capability == "collab" {
		return invokeCollabCapability(ctx, s, p, node, v, time.Now())
	}
	if v.Capability == "glass" {
		return invokeGlassCapability(ctx, s, p, node, v)
	}
	if v.Capability != "cua-driver" || strings.TrimSpace(v.Operation) == "" {
		return ToolReply{}, engine.WithEffect(engine.ErrDenied, engine.EffectNone)
	}
	if slices.Contains(cuaDeprecatedOps, v.Operation) {
		return ToolReply{}, engine.WithEffect(fmt.Errorf("cua-driver operation %q is deprecated and disabled (effect=none)", v.Operation), engine.EffectNone)
	}
	if v.Command != "" || len(v.Argv) > 0 || v.PTY || v.KeepStdin || v.Encoding != "" || v.Cwd != "" || len(v.Env) > 0 || v.Stdin != "" || v.StdinBase64 != "" || v.Cols != 0 || v.Rows != 0 {
		return ToolReply{}, engine.WithEffect(errors.New("capability call cannot be combined with raw shell, encoding or process stdin options (effect=none)"), engine.EffectNone)
	}
	if v.Workspace != "" && !p.Allows(v.Workspace) {
		return ToolReply{}, engine.WithEffect(engine.ErrDenied, engine.EffectNone)
	}
	if err := cuaNodeAccess(s, p, node); err != nil {
		return ToolReply{}, engine.WithEffect(err, engine.EffectNone)
	}

	started := time.Now()
	args := map[string]any{}
	for k, x := range v.Arguments {
		args[k] = x
	}
	if err := checkCuaPasswordGuard(node, v.Operation, args); err != nil {
		return ToolReply{}, engine.WithEffect(err, engine.EffectNone)
	}
	if err := WaitCuaHumanGate(ctx, s, p, node, v, args, started); err != nil {
		return ToolReply{}, err
	}
	if v.Operation == "agent_display" {
		if act, _ := args["action"].(string); act == "create" {
			if sess, _ := args["session"].(string); strings.TrimSpace(sess) == "" {
				args["session"] = "magterm-" + p.Name
			}
		}
	}

	reqID, rErr := mergeCapabilityRequestID(v.RequestID, args)
	if rErr != nil {
		return ToolReply{}, rErr
	}
	remNode, remoteDaemon, err := isRemoteDaemonCuaNode(s, node)
	if err != nil {
		return ToolReply{}, engine.WithEffect(err, engine.EffectNone)
	}
	if !remoteDaemon && node == "local" && resolveCuaBinary() == "" {
		return ToolReply{}, engine.WithEffect(engine.ErrNotFound, engine.EffectNone)
	}

	timeout := 120 * time.Second
	if v.Background {
		timeout = 0
	}
	if v.TimeoutS != nil {
		if *v.TimeoutS < 0 || *v.TimeoutS > 86400 {
			return ToolReply{}, engine.WithEffect(errors.New("invalid timeout (effect=none)"), engine.EffectNone)
		}
		timeout = time.Duration(*v.TimeoutS) * time.Second
	}

	authorize := func() error {
		if IsHumanGateStopped(s) {
			return errors.New("stopped by owner")
		}
		return cuaNodeAccess(s, p, node)
	}
	cfg := engine.MCPServer{ID: "cua-driver", Node: node, Revision: 1}
	cleanArgs := map[string]any{}
	for k, val := range args {
		if k != "request_id" {
			cleanArgs[k] = val
		}
	}
	fingerprint := engine.InvocationFingerprint([]any{"cua-driver", node, v.Operation, cleanArgs, timeout})
	j, _, e := s.StartMCPJob(p, cfg, v.Operation, reqID, fingerprint, timeout, authorize, func(c context.Context) ([]byte, bool, error) {
		if remoteDaemon {
			if err := authorize(); err != nil {
				return nil, true, err
			}
			rem, rErr := pinnedRemote(s, remNode, 35*time.Second)
			if rErr != nil {
				return nil, true, rErr
			}
			if err := s.Audit(p.Name, "capability.invoke", node+"/cua-driver/"+v.Operation); err != nil {
				return nil, true, err
			}
			fwdWait := 15000
			fwd := ExecArgs{
				Capability: "cua-driver",
				Operation:  v.Operation,
				Arguments:  cleanArgs,
				WaitMs:     &fwdWait,
			}
			if timeout > 0 {
				ts := int(timeout.Seconds())
				if ts <= 0 {
					ts = 1
				}
				fwd.TimeoutS = &ts
			}
			if reqID != "" {
				sum := sha256.Sum256([]byte(p.Name + "\x00" + node + "\x00" + reqID))
				fwd.RequestID = fmt.Sprintf("cua-%x", sum)
			}
			rawFwd, _ := json.Marshal(fwd)

			rep, dErr := rem.Dispatch(c, "exec", rawFwd)
			if dErr != nil {
				return nil, true, dErr
			}
			remJobID, _ := rep.Structured["job"].(string)
			remState, _ := rep.Structured["state"].(string)
			for remJobID != "" && (remState == "running" || strings.HasPrefix(rep.Text, "state=running ")) {
				if err := authorize(); err != nil {
					killCtx, kCancel := context.WithTimeout(context.Background(), 2*time.Second)
					rawKill, _ := json.Marshal(map[string]any{"id": remJobID, "signal": "SIGTERM"})
					_, _ = rem.Dispatch(killCtx, "io", rawKill)
					kCancel()
					return nil, true, err
				}
				rawPoll, _ := json.Marshal(map[string]any{"id": remJobID, "yield_ms": 1500})
				nextRep, pErr := rem.Dispatch(c, "io", rawPoll)
				if pErr != nil {
					if c.Err() != nil {
						killCtx, kCancel := context.WithTimeout(context.Background(), 2*time.Second)
						rawKill, _ := json.Marshal(map[string]any{"id": remJobID, "signal": "SIGTERM"})
						_, _ = rem.Dispatch(killCtx, "io", rawKill)
						kCancel()
					}
					return nil, true, pErr
				}
				rep = nextRep
				remState, _ = rep.Structured["state"].(string)
				if remState == "" && !strings.HasPrefix(rep.Text, "state=running ") {
					break
				}
			}
			if remState == "timed_out" || remState == "cancelled" || remState == "interrupted" {
				return nil, true, fmt.Errorf("remote cua job %s: %s", remState, rep.Text)
			}
			var result mcp.CallToolResult
			if rep.Native != nil {
				result = *rep.Native
			} else {
				result = mcp.CallToolResult{
					Content:           []mcp.Content{&mcp.TextContent{Text: rep.Text}},
					StructuredContent: rep.Structured,
					IsError:           rep.IsError,
				}
			}
			sanitizeCuaResult(node, &result)
			if v.Operation == "agent_display" {
				recordAgentDisplayOp(p.Name, node, cleanArgs, &result)
			}
			raw, mErr := json.Marshal(&result)
			if mErr != nil {
				return nil, true, mErr
			}
			return raw, result.IsError, nil
		}

		var raw []byte
		var failed bool
		err := withCuaSession(c, s, p, node, func(c context.Context, cs *mcp.ClientSession) error {
			if err := authorize(); err != nil {
				return err
			}
			if err := s.Audit(p.Name, "capability.invoke", node+"/cua-driver/"+v.Operation); err != nil {
				return err
			}
			result, err := cs.CallTool(c, &mcp.CallToolParams{Name: v.Operation, Arguments: cleanArgs})
			if err != nil {
				return err
			}
			if result == nil {
				return errors.New("empty capability result")
			}
			sanitizeCuaResult(node, result)
			if v.Operation == "agent_display" {
				recordAgentDisplayOp(p.Name, node, cleanArgs, result)
			}
			var types []string
			for _, x := range result.Content {
				switch x.(type) {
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
			}
			raw, err = json.Marshal(result)
			if err != nil {
				return err
			}
			if len(raw) > 4<<20 {
				return errors.New("capability response exceeds 4 MiB transport limit; request a narrower window snapshot")
			}
			failed = result.IsError
			return nil
		})
		return raw, failed, err
	})
	if e != nil {
		if errors.Is(e, engine.ErrRequestConflict) || errors.Is(e, engine.ErrDenied) || errors.Is(e, engine.ErrCapacity) {
			return ToolReply{}, engine.WithEffect(e, engine.EffectNone)
		}
		return ToolReply{}, e
	}
	wait := 0
	if !v.Background {
		wait = resolveYieldMs(v.YieldMs, v.WaitMs, DefaultYieldMs, started)
	}
	rep, e := awaitRPCLaunch(ctx, s, p, j, wait)
	if e != nil {
		return ToolReply{}, e
	}
	if node != "local" {
		rep.Text = attachNodeHeader(rep.Text, node)
	}
	return rep, nil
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
		grantsByNode := map[string]map[string]bool{}
		eligible := map[string]bool{}
		eligibleNodes := map[string][]string{}
		for _, c := range cs {
			if !c.Revoked {
				grants[c.Name] = s.Store.CapabilityGrant(c.Name, "cua-driver", "local")
				grantsByNode[c.Name] = map[string]bool{}
				for _, n := range names {
					if s.Store.CapabilityGrant(c.Name, "cua-driver", n) {
						grantsByNode[c.Name][n] = true
					}
				}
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
		write(w, 200, map[string]any{
			"catalog":         capabilityCatalog,
			"bindings":        v,
			"nodes":           names,
			"clients":         cs,
			"grants":          grants,
			"grants_by_node":  grantsByNode,
			"eligible":        eligible,
			"eligible_nodes":  eligibleNodes,
			"ssh_nodes":       sshNames,
			"virtual_screens": ActiveVirtualDisplays(),
			"instructions":    capabilityInstructions,
			"runtime":         s.Store.CapabilityRuntime.Snapshot(),
		})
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
		if e == nil && !x.Enabled && x.ID == "cua-driver" {
			cleanupCuaResources(s.Store, "", x.Node)
		}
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
			if _, er := s.Store.Node(x.Node); er != nil {
				fail(w, er)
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
				lines := strings.Split(strings.TrimSpace(rep.Text), "\n")
				if len(lines) > 1 {
					version = strings.TrimSpace(strings.Join(lines[1:], "\n"))
				} else if len(lines) == 1 {
					version = strings.TrimSpace(lines[0])
				}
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
			Node    string `json:"node"`
			Enabled bool   `json:"enabled"`
		}
		if e := decode(w, r, &x); e != nil {
			fail(w, e)
			return
		}
		targetNode := strings.TrimSpace(x.Node)
		if targetNode == "" {
			targetNode = "local"
		}
		e := s.Store.SetCapabilityGrant(p, x.Actor, "cua-driver", targetNode, x.Enabled)
		if e == nil && !x.Enabled {
			cleanupCuaResources(s.Store, x.Actor, targetNode)
		}
		respond(w, map[string]bool{"ok": true}, e)
	}))
}
