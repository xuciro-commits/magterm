package gateway

import (
	"context"
	"fmt"
	"strings"
	"time"

	"magterm/internal/authinit"
	"magterm/internal/engine"
)

// Project existing execution scope and endpoint observations. These are
// guidance, not authorization: exec still validates every invocation.
type discoveryFact struct {
	state  string
	detail string
}

const (
	discoveryReady       = "ready"
	discoveryAbsent      = "absent"
	discoveryUnsupported = "unsupported"
	discoveryPermission  = "permission_missing"
	discoveryUnverified  = "not_verified"
	discoveryStale       = "stale"
	discoveryOffline     = "offline"
)

type discoveryNode struct {
	runtime *engine.RuntimeSummary
	state   string
}

func observeDiscoveryNode(ctx context.Context, s *engine.Store, p engine.Principal, node string) (discoveryNode, error) {
	if node == "" {
		node = "local"
	}
	fresh, e := s.CurrentPrincipalContext(ctx, p)
	if e != nil {
		return discoveryNode{}, e
	}
	if p.Delegated || !p.AllowsNode(node) || !fresh.AllowsNode(node) || !capabilityShell(s, fresh) {
		return discoveryNode{}, engine.ErrDenied
	}
	if node == "local" {
		r := s.RuntimeInfo()
		return discoveryNode{&r, discoveryReady}, nil
	}
	n, e := s.Node(node)
	if e != nil {
		return discoveryNode{}, engine.ErrNotFound
	}
	// No fleet scan: one selected node, sharing the existing observation cache.
	c, cancel := context.WithTimeout(ctx, 4500*time.Millisecond)
	defer cancel()
	v := s.ObserveNode(c, n)
	fresh, e = s.CurrentPrincipalContext(ctx, p)
	if e != nil || !fresh.AllowsNode(node) || !capabilityShell(s, fresh) {
		return discoveryNode{}, engine.ErrDenied
	}
	if v.Stale {
		return discoveryNode{nil, discoveryStale}, nil
	}
	if !v.Online {
		return discoveryNode{nil, discoveryOffline}, nil
	}
	if v.Runtime == nil {
		return discoveryNode{nil, discoveryUnverified}, nil
	}
	return discoveryNode{v.Runtime, discoveryReady}, nil
}

func permissionFact(a *authinit.Status, id string) discoveryFact {
	if a == nil {
		return discoveryFact{discoveryUnverified, "旧端或 SSH 未报告系统授权；请在目标端验证"}
	}
	it, ok := authinit.Find(a.Items, id)
	if !ok {
		if a.State == "not_applicable" {
			return discoveryFact{discoveryUnsupported, "无交互桌面；仅保留命令执行"}
		}
		return discoveryFact{discoveryUnverified, "该权限未被探测"}
	}
	switch it.State {
	case "granted":
		return discoveryFact{discoveryReady, "系统前置检查通过；具体窗口/应用仍需实际验证"}
	case "not_applicable":
		return discoveryFact{discoveryUnsupported, it.Detail}
	case "not_verified":
		if it.CanRequest && it.LastResult != "selfcheck_failed" {
			return discoveryFact{discoveryPermission, "系统预检未通过；在设备卡片申请权限，用户可拒绝"}
		}
		return discoveryFact{discoveryUnverified, it.Detail}
	case "pending_restart":
		return discoveryFact{discoveryUnverified, "用户已确认，仍待重启生效并复检"}
	default:
		return discoveryFact{discoveryUnverified, it.Detail}
	}
}

// Native alternatives are derived in the same catalog from fixed OS
// facilities and authinit; they are NOT registered as executable proxies.
type nativeGuide struct {
	id, title, terms, permission string
	available                    func(*authinit.NativeTools) bool
}

var nativeGuides = []nativeGuide{
	{"native-screen", "系统原生截图", "截图 屏幕画面 screenshot screen capture", "screen_capture", func(t *authinit.NativeTools) bool { return t.Capture }},
	{"native-input", "系统原生窗口与键鼠", "操作窗口 鼠标 点击 键盘 desktop window click input", "input_control", func(t *authinit.NativeTools) bool { return t.Input }},
	{"native-launch", "系统原生应用与服务生命周期", "启动应用 启动软件 常驻服务 application launch service lifecycle", "", func(t *authinit.NativeTools) bool { return t.Launch }},
}

func nativeGuideByID(id string) (nativeGuide, bool) {
	for _, g := range nativeGuides {
		if g.id == id {
			return g, true
		}
	}
	return nativeGuide{}, false
}
func (n discoveryNode) unavailableFact() discoveryFact {
	switch n.state {
	case discoveryOffline:
		return discoveryFact{n.state, "目标设备当前无法连接。连接恢复后再检查。"}
	case discoveryStale:
		return discoveryFact{n.state, "节点观测已过期。请重新查询设备状态。"}
	default:
		return discoveryFact{n.state, "旧受控端或 SSH 未报告实时能力。请核验目标端的版本、工具和权限。"}
	}
}

func nativeFact(n discoveryNode, g nativeGuide) discoveryFact {
	if n.state != discoveryReady {
		return n.unavailableFact()
	}
	r := n.runtime
	if r == nil || r.NativeTools == nil {
		return discoveryFact{discoveryUnverified, "旧受控端或 SSH 未报告工具存在性；先用目标端只读检查"}
	}
	if r.OS != "darwin" && r.OS != "windows" && r.OS != "linux" {
		return discoveryFact{discoveryUnsupported, "该平台无已验证的原生路径"}
	}
	id := g.permission
	if id == "input_control" && r.OS == "darwin" {
		id = "accessibility"
	}
	if id != "" {
		switch r.NativeTools.Desktop {
		case "locked":
			return discoveryFact{discoveryUnsupported, "系统报告屏幕锁定；等待用户解锁，不绕过"}
		case "unsupported":
			return discoveryFact{discoveryUnsupported, "无交互式桌面"}
		case "wayland":
			return discoveryFact{discoveryUnsupported, "Wayland 需桌面门户会话授权；XWayland 工具不等于全桌面能力"}
		}
		f := permissionFact(r.Authorization, id)
		if f.state == discoveryUnsupported || f.state == discoveryPermission {
			return f
		}
		if !g.available(r.NativeTools) {
			return discoveryFact{discoveryAbsent, "目标端缺少候选原生工具；不得自动安装"}
		}
		if id == "accessibility" && f.state == discoveryReady {
			return discoveryFact{discoveryUnverified, "AX/输入权限预检通过；AppleEvents/具体窗口仍需只读验证"}
		}
		if f.state == discoveryReady && r.NativeTools.Desktop != "ready" {
			f.state = discoveryUnverified
			f.detail += "；锁屏状态未独立确认，操作前检查当前桌面，不操作安全/登录界面"
		}
		return f
	}
	if !g.available(r.NativeTools) {
		return discoveryFact{discoveryAbsent, "未检测到系统启动器；不自动安装"}
	}
	return discoveryFact{discoveryUnverified, "启动器存在；应用归属、会话与服务管理器须逐项验证"}
}

func nativeCall(node, os, id string) string {
	if os == "darwin" && id == "native-screen" {
		command := `umask 077; f=$(mktemp /tmp/magterm-screen.XXXXXX) || exit 1; trap 'rm -f "$f"' EXIT; /usr/sbin/screencapture -x -t png "$f" && cat "$f"`
		return fmt.Sprintf(`exec(node=%q,command=%q,encoding="image",task="按授权截图")`, node, command)
	}
	return fmt.Sprintf(`nodes(action="inspect",id=%q)`, catalogID("builtin", node, id))
}
func nativeGuideText(node string, n discoveryNode, g nativeGuide, f discoveryFact) string {
	base := fmt.Sprintf("node=%s capability=%s state=%s\n%s\n只在当前授权范围执行；不自动安装、不自动申请系统权限。", node, g.id, f.state, f.detail)
	if n.runtime == nil || f.state == discoveryPermission || f.state == discoveryUnsupported || f.state == discoveryAbsent {
		return base
	}
	switch g.id {
	case "native-launch":
		return base + "\n" + nativeLaunchGuide(n.runtime.OS)
	case "native-screen":
		switch n.runtime.OS {
		case "darwin":
			if f.state == discoveryReady {
				return base + "\n" + nativeCall(node, "darwin", g.id) + "\n截图成功与宿主能看见图片是不同事实。"
			}
			return base + "\n先确认屏幕录制及已解锁桌面；通过后才使用候选入口：\n" + nativeCall(node, "darwin", g.id)
		case "windows":
			return base + "\n普通登录桌面可用 PowerShell/System.Drawing CopyFromScreen；保存 PNG 到获准临时路径，encoding=image 交付并清理。UAC/锁屏不支持。"
		case "linux":
			return base + "\nX11 使用 xwd -root -silent；XWD 非 PNG，须验证转换工具存在后才交付图片。Wayland 依赖门户授权，不绕过。"
		}
	case "native-input":
		switch n.runtime.OS {
		case "darwin":
			return base + "\n可用 osascript 查询 System Events 窗口；AppleEvents 自动化权限是独立项，先只读查询，不凭 AX 预检承诺可点击。"
		case "windows":
			return base + "\n仅普通交互桌面及同完整性窗口；使用已验证的 Windows UI Automation/输入接口，不模拟 UAC 安全桌面。"
		case "linux":
			return base + "\nX11 可用 xdotool 查询/操控明确目标窗口；Wayland 不把 XWayland 权限等同全桌面。"
		}
	}
	return base
}

func nativeCatalogItems(node string, n discoveryNode) []*catalogItem {
	if node == "" {
		node = "local"
	}
	out := make([]*catalogItem, 0, len(nativeGuides))
	for _, g := range nativeGuides {
		f := nativeFact(n, g)
		os := ""
		if n.runtime != nil {
			os = n.runtime.OS
		}
		call := fmt.Sprintf("nodes(action=\"inspect\",id=%q)", catalogID("builtin", node, g.id))
		if f.state == discoveryReady && g.id == "native-screen" && os == "darwin" {
			call = nativeCall(node, os, g.id)
		}
		out = append(out, &catalogItem{Kind: "builtin", ID: catalogID("builtin", node, g.id), Title: g.title, Summary: catalogShort(f.detail, 95), Node: node, State: f.state, Call: call, Terms: g.terms, Layer: "environment"})
	}
	return out
}

func inspectNative(ctx context.Context, s *engine.Store, p engine.Principal, node, id string) (ToolReply, bool, error) {
	g, ok := nativeGuideByID(id)
	if !ok {
		return ToolReply{}, false, nil
	}
	n, e := observeDiscoveryNode(ctx, s, p, node)
	if e != nil {
		return ToolReply{}, true, e
	}
	f := nativeFact(n, g)
	scope, e := ownExecutionScope(ctx, s, p, node)
	if e != nil {
		return ToolReply{}, true, e
	}
	return ToolReply{Text: nativeGuideText(node, n, g, f), Structured: map[string]any{"id": id, "node": node, "state": f.state, "execution_scope": scope}}, true, nil
}

// Existing capability binding is installation evidence only, not proof of
// another executable's TCC permission. In particular CUA is distinct from
// the daemon's own permission subject.
func projectCapabilityState(v capabilityView, n *discoveryNode) discoveryFact {
	if v.ID == "cua-driver" && !v.ProxyAllowed {
		return discoveryFact{discoveryPermission, "缺少 CUA 代理调用授权；向主人申请，不通过其它通道绕过"}
	}
	if v.ID == "collab" || v.ID == "human" {
		return discoveryFact{discoveryReady, "内置能力"}
	}
	if n != nil && n.state != discoveryReady {
		return n.unavailableFact()
	}
	if v.State == "stale" {
		// A binding's cached version probe is not a lease on the actor's
		// existing proxy grant. Fresh CUA executable/proxy observation can
		// recover discovery without rewriting the administrator's probe or
		// claiming that the separate CUA permission subject is ready.
		if v.ID != "cua-driver" || n == nil || n.runtime == nil || n.runtime.NativeTools == nil {
			return discoveryFact{discoveryStale, "旧探测已过期；在已授权节点 inspect 重新检查，缺少实时探测时由管理员在 Library 能力卡片刷新"}
		}
	}
	if v.State == "missing" {
		return discoveryFact{discoveryAbsent, "未发现程序"}
	}
	if n != nil && n.runtime != nil && n.runtime.NativeTools != nil {
		t := n.runtime.NativeTools
		if v.ID == "cua-driver" {
			if !t.CUA && n.runtime.OS != "darwin" && v.Node != "local" {
				return discoveryFact{discoveryUnsupported, "CUA Driver 适用于 macOS"}
			}
			if !t.CUA && v.Node != "local" {
				return discoveryFact{discoveryAbsent, "目标端未发现 CUA Driver；尝试系统原生路径"}
			}
			if !t.CUAProxy {
				return discoveryFact{discoveryUnsupported, "纯受控端未提供 CUA MCP 代理；可按权限使用原生命令"}
			}
			return discoveryFact{discoveryUnverified, "CUA Driver 有独立授权主体；Magterm 授权不等于 CUA 已就绪"}
		}
		if v.ID == "agent-browser" && !t.Browser && v.Node != "local" {
			return discoveryFact{discoveryAbsent, "目标端未发现浏览器工具"}
		}
	}
	if v.State == "ready" && v.ID != "cua-driver" && (n == nil || (n.runtime != nil && n.runtime.NativeTools != nil)) {
		return discoveryFact{discoveryReady, "已有工具探测；调用时仍需实时授权"}
	}
	return discoveryFact{discoveryUnverified, "尚无足够证据确认工具及前置权限"}
}

func discoveryLayer(kind, id string) string {
	if kind == "asset" {
		return "environment"
	}
	if kind == "skill" || kind == "tool" || kind == "mcp" {
		return "domain"
	}
	if strings.HasPrefix(id, "process.") || strings.HasPrefix(id, "job.") || strings.HasPrefix(id, "node.") || strings.HasPrefix(id, "catalog.") || strings.HasPrefix(id, "session.") {
		return "foundation"
	}
	return "general"
}

// Contextual disclosure is explicit search only. No background scanning or
// unsolicited recurring HUD prompts.
func wantsNativeDiscovery(query, node string) bool {
	if node != "" {
		return true
	}
	q := strings.ToLower(query)
	for _, g := range nativeGuides {
		for _, term := range strings.Fields(g.terms) {
			if len(term) > 2 && strings.Contains(q, term) {
				return true
			}
		}
	}
	return false
}

// catalogItemsForQuery uses the existing registry and live grant lookup, then
// adds a derived native guide projection only for a relevant search/target.
func catalogItemsForQuery(ctx context.Context, s *engine.Store, p engine.Principal, r catalogRequest) ([]*catalogItem, error) {
	node := r.Node
	if node == "" {
		node = "local"
	}
	active := (r.Kind == "" || r.Kind == "builtin") && wantsNativeDiscovery(r.Query, r.Node)
	var observation *discoveryNode
	if active {
		fresh, e := s.CurrentPrincipalContext(ctx, p)
		if e != nil {
			return nil, e
		}
		if p.AllowsNode(node) && fresh.AllowsNode(node) && capabilityShell(s, fresh) && !p.Delegated {
			n, e := observeDiscoveryNode(ctx, s, p, node)
			if e != nil {
				return nil, e
			}
			observation = &n
		} else if r.Node != "" {
			return nil, engine.ErrDenied
		}
	}
	items, e := catalogLocalBase(s, p, r.Node, false)
	if e != nil {
		return nil, e
	}
	if observation == nil {
		return items, nil
	}
	fresh, e := s.CurrentPrincipalContext(ctx, p)
	if e != nil || !fresh.AllowsNode(node) || !capabilityShell(s, fresh) {
		return nil, engine.ErrDenied
	}
	views, e := capabilityViews(s, fresh)
	if e != nil {
		return nil, e
	}
	visible := map[string]capabilityView{}
	for _, v := range views {
		if v.Node == node && v.Enabled && v.ShellAllowed && (v.ID != "cua-driver" || v.ProxyAllowed) {
			visible[catalogID("builtin", node, v.ID)] = v
		}
	}
	out := items[:0]
	for _, it := range items {
		if it.Kind == "builtin" && it.Node == node {
			v, ok := visible[it.ID]
			if !ok {
				continue
			}
			f := projectCapabilityState(v, observation)
			it.State = f.state
			if f.state == discoveryReady {
				it.Call = builtinReadyCall(v)
			} else {
				it.Summary = catalogShort(f.detail, 100)
				it.Call = fmt.Sprintf(`nodes(action="inspect",id=%q)`, it.ID)
			}
		}
		out = append(out, it)
	}
	return append(out, nativeCatalogItems(node, *observation)...), nil
}
