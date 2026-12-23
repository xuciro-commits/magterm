//go:build darwin

package main

import (
	"cmp"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/ebitengine/purego/objc"
	"magterm/internal/engine"
	"magterm/internal/gateway"
)

const (
	trayPopoverWidth     = 376.0
	trayPadX             = 14.0
	trayInnerWidth       = trayPopoverWidth - 2*trayPadX
	desktopNavIntentFile = "desktop-nav.json"
	desktopNavIntentTTL  = 15 * time.Second
)

type desktopNavIntent struct {
	Panel string `json:"panel"`
	View  string `json:"view,omitempty"`
	AtMs  int64  `json:"at_ms"`
}

func savePendingDesktopNav(dir, panelName, viewName string, now time.Time) error {
	panelName = strings.TrimSpace(panelName)
	if dir == "" || panelName == "" {
		return nil
	}
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	raw, err := json.Marshal(desktopNavIntent{
		Panel: panelName,
		View:  strings.TrimSpace(viewName),
		AtMs:  now.UnixMilli(),
	})
	if err != nil {
		return err
	}
	p := filepath.Join(dir, desktopNavIntentFile)
	tmp := p + ".tmp"
	if err := os.WriteFile(tmp, raw, 0600); err != nil {
		return err
	}
	return os.Rename(tmp, p)
}

func consumePendingDesktopNav(dir string, now time.Time) (desktopNavIntent, bool) {
	if dir == "" {
		return desktopNavIntent{}, false
	}
	p := filepath.Join(dir, desktopNavIntentFile)
	raw, err := os.ReadFile(p)
	if err != nil {
		return desktopNavIntent{}, false
	}
	_ = os.Remove(p)
	var intent desktopNavIntent
	if json.Unmarshal(raw, &intent) != nil || strings.TrimSpace(intent.Panel) == "" {
		return desktopNavIntent{}, false
	}
	age := now.Sub(time.UnixMilli(intent.AtMs))
	if age < -5*time.Second || age > desktopNavIntentTTL {
		return desktopNavIntent{}, false
	}
	return intent, true
}

func localDashboardURLWithNav(dir string, now time.Time) string {
	u := localDashboardURL()
	intent, ok := consumePendingDesktopNav(dir, now)
	if !ok {
		return u
	}
	sep := "&"
	if !strings.Contains(u, "#") {
		sep = "#"
	}
	u += sep + "panel=" + url.QueryEscape(intent.Panel)
	if intent.View != "" {
		u += "&view=" + url.QueryEscape(intent.View)
	}
	return u
}

type traySnapshot struct {
	FetchedAt          time.Time
	DaemonReady        bool
	Version            string
	Gate               gateway.HumanGateStatus
	PendingAsks        int
	OwnerUnacked       int
	OwnerAwaitingReply int
	Workers            []engine.CollabWorker
	Runtime            engine.RuntimeSummary
	Bridges            []gateway.AgentBridgeView
	ActiveRemote       int
	TotalNodes         int
	OnlineNodes        int
	RemoteNodeLabels   []string
}

type trayWorkerItem struct {
	ID         string
	Actor      string
	Title      string
	Subtitle   string
	BadgeText  string
	Tone       string // "green" | "blue" | "amber" | "muted"
	Symbol     string
	LastSeenAt int64
	Priority   int
}

type trayTileModel struct {
	Tone     string // "green" | "amber" | "red" | "blue" | "teal"
	Symbol   string
	Title    string
	Subtitle string
	NextOp   string
}

type trayViewModel struct {
	Fingerprint      string
	VersionBadge     string
	TrayBadgeText    string
	TrayToolTip      string
	StatusTone       string // "green" | "amber" | "red"
	StatusText       string
	HasAlert         bool
	AlertTone        string // "amber" | "red"
	AlertSymbol      string
	AlertTitle       string
	AlertAction      string
	AlertOp          string // "start_daemon" or "nav"
	AlertPanel       string
	GateTile         trayTileModel
	NetTile          trayTileModel
	SectionTitle     string
	Workers          []trayWorkerItem
	ExtraWorkers     int
	RunningActive    bool
	RunningText      string
	PreferredMCPURL  string
	PreferredMCPKind string
	LocalMCPURL      string
	PublicMCPURL     string
	CopyCopied       bool
	CopyLabel        string
	StopButtonTitle  string
	StopButtonSymbol string
	StopButtonTone   string // "red" | "green"
	StopButtonOp     string // "stop" | "allow"
	TotalHeight      float64
}

func truncateTrayRunes(s string, maxRunes int) string {
	s = strings.Join(strings.Fields(strings.TrimSpace(s)), " ")
	if maxRunes <= 0 || utf8.RuneCountInString(s) <= maxRunes {
		return s
	}
	r := []rune(s)
	return string(r[:maxRunes]) + "…"
}

func firstNonEmptyTray(vals ...string) string {
	for _, v := range vals {
		if t := strings.TrimSpace(v); t != "" {
			return t
		}
	}
	return ""
}

func workerSymbolForActor(actor, state string) string {
	if state == "running" {
		return "bolt.fill"
	}
	if state == "listening" {
		return "waveform"
	}
	a := strings.ToLower(strings.TrimSpace(actor))
	switch {
	case strings.Contains(a, "gemini") || strings.Contains(a, "remote"):
		return "sparkles"
	case strings.Contains(a, "claude") || strings.Contains(a, "codex") || strings.Contains(a, "cursor") || strings.Contains(a, "code"):
		return "terminal.fill"
	case strings.Contains(a, "chat") || strings.Contains(a, "openai") || strings.Contains(a, "gpt"):
		return "bubble.left.and.bubble.right.fill"
	default:
		return "cpu"
	}
}

func projectTrayWorker(w engine.CollabWorker) (trayWorkerItem, bool) {
	if w.DismissedAt > 0 || w.State == "offline" || strings.TrimSpace(w.ID) == "" {
		return trayWorkerItem{}, false
	}
	role := firstNonEmptyTray(w.OwnerAlias, w.Role)
	title := w.ID
	if role != "" {
		title = w.ID + " · " + truncateTrayRunes(role, 20)
	} else if strings.TrimSpace(w.EngineerName) != "" {
		title = w.ID + " · " + strings.TrimSpace(w.EngineerName)
	} else if strings.TrimSpace(w.DisplayTitle) != "" {
		title = truncateTrayRunes(w.DisplayTitle, 28)
	}

	loc := firstNonEmptyTray(w.Node, "local")
	if c := strings.TrimSpace(w.Cwd); c != "" && c != "~" && c != "/" && c != "." {
		base := filepath.Base(c)
		if base != "" && base != "." && base != "/" {
			loc = base
		}
	}

	detail := ""
	switch {
	case w.State == "running" && strings.TrimSpace(w.LastCommand) != "":
		detail = "执行 " + truncateTrayRunes(w.LastCommand, 24)
	case strings.TrimSpace(w.Summary) != "" && !strings.Contains(title, strings.TrimSpace(w.Summary)):
		detail = truncateTrayRunes(w.Summary, 24)
	case w.DoneAt > 0 && strings.TrimSpace(w.DoneSummary) != "":
		detail = truncateTrayRunes(w.DoneSummary, 24)
	case strings.TrimSpace(w.ActivityDetail) != "":
		detail = truncateTrayRunes(w.ActivityDetail, 20)
	case w.Node != "" && w.Node != "local":
		detail = "节点 " + w.Node
	default:
		detail = "随时待命"
	}
	subtitle := loc + " · " + detail

	tone := "green"
	badge := "在岗"
	prio := 3
	switch {
	case w.State == "running":
		tone = "green"
		badge = "运行中"
		prio = 0
	case w.QueuedCount > 0:
		tone = "amber"
		badge = fmt.Sprintf("%d 待收", w.QueuedCount)
		prio = 1
	case w.State == "listening":
		tone = "blue"
		badge = "监听中"
		prio = 2
	case w.DoneAt > 0:
		tone = "muted"
		badge = "已完工"
		prio = 4
	case w.State == "idle":
		tone = "muted"
		badge = "闲置"
		prio = 5
	}

	return trayWorkerItem{
		ID:         w.ID,
		Actor:      w.Actor,
		Title:      title,
		Subtitle:   subtitle,
		BadgeText:  badge,
		Tone:       tone,
		Symbol:     workerSymbolForActor(w.Actor, w.State),
		LastSeenAt: w.LastSeenAt,
		Priority:   prio,
	}, true
}

func buildTrayViewModel(snap traySnapshot, now, copiedUntil time.Time) trayViewModel {
	ver := strings.TrimSpace(snap.Version)
	if ver == "" {
		ver = engine.Version
	}
	ver = strings.TrimPrefix(ver, "v")

	var vm trayViewModel
	vm.VersionBadge = "v" + ver
	vm.LocalMCPURL = fmt.Sprintf("http://127.0.0.1:%d/mcp", engine.DefaultScopedMCPPort)

	var relayBridge *gateway.AgentBridgeView
	var embeddedBridge *gateway.AgentBridgeView
	for i := range snap.Bridges {
		b := &snap.Bridges[i]
		switch b.Kind {
		case "relay":
			relayBridge = b
			if b.BaseURL != "" {
				vm.PublicMCPURL = b.BaseURL
			}
		case "embedded":
			embeddedBridge = b
			if vm.PublicMCPURL == "" && b.BaseURL != "" {
				vm.PublicMCPURL = b.BaseURL
			}
		case "local":
			if b.BaseURL != "" {
				vm.LocalMCPURL = b.BaseURL
			}
		}
	}

	if relayBridge != nil && relayBridge.Online && relayBridge.BaseURL != "" {
		vm.PreferredMCPURL = relayBridge.BaseURL
		vm.PreferredMCPKind = "公网 MCP"
	} else if embeddedBridge != nil && embeddedBridge.Online && embeddedBridge.BaseURL != "" {
		vm.PreferredMCPURL = embeddedBridge.BaseURL
		vm.PreferredMCPKind = "直连 MCP"
	} else {
		vm.PreferredMCPURL = vm.LocalMCPURL
		vm.PreferredMCPKind = "本机 MCP"
	}

	// Project workers
	projected := make([]trayWorkerItem, 0, len(snap.Workers))
	onDuty := 0
	for _, w := range snap.Workers {
		item, ok := projectTrayWorker(w)
		if !ok {
			continue
		}
		if w.State != "idle" && w.DoneAt == 0 {
			onDuty++
		}
		projected = append(projected, item)
	}
	slices.SortFunc(projected, func(a, b trayWorkerItem) int {
		if c := cmp.Compare(a.Priority, b.Priority); c != 0 {
			return c
		}
		if c := cmp.Compare(b.LastSeenAt, a.LastSeenAt); c != 0 {
			return c
		}
		return cmp.Compare(a.ID, b.ID)
	})
	const maxVisibleWorkers = 4
	if len(projected) > maxVisibleWorkers {
		vm.Workers = projected[:maxVisibleWorkers]
		vm.ExtraWorkers = len(projected) - maxVisibleWorkers
	} else {
		vm.Workers = projected
	}

	if len(projected) == 0 {
		vm.SectionTitle = "在岗 AI 会话"
	} else if onDuty > 0 {
		vm.SectionTitle = fmt.Sprintf("在岗 AI 会话 · %d 活跃", onDuty)
	} else {
		vm.SectionTitle = fmt.Sprintf("最近 AI 会话 · %d", len(projected))
	}

	runningSessions := max(0, snap.Runtime.ActiveSession)
	runningCmds := max(0, snap.Runtime.ActiveJobs-runningSessions)
	switch {
	case !snap.DaemonReady:
		vm.RunningActive = false
		vm.RunningText = "后台服务未连接 · 打开终端 ›"
	case runningCmds > 0 && runningSessions > 0:
		vm.RunningActive = true
		vm.RunningText = fmt.Sprintf("%d 条命令 · %d 个终端运行中 ›", runningCmds, runningSessions)
	case runningCmds > 0:
		vm.RunningActive = true
		vm.RunningText = fmt.Sprintf("%d 条后台命令正在运行 ›", runningCmds)
	case runningSessions > 0:
		vm.RunningActive = true
		vm.RunningText = fmt.Sprintf("%d 个持久终端在线 ›", runningSessions)
	default:
		vm.RunningActive = false
		vm.RunningText = "无运行中任务 · 命令与终端 ›"
	}

	// Header status & Gate tile
	switch {
	case !snap.DaemonReady:
		vm.StatusTone = "red"
		vm.StatusText = "后台网关未启动"
	case snap.Gate.Stopped:
		vm.StatusTone = "red"
		vm.StatusText = "已紧急熔断 · 拦截所有新指令"
	case snap.PendingAsks > 0:
		vm.StatusTone = "amber"
		vm.StatusText = fmt.Sprintf("有 %d 项操作等待确认", snap.PendingAsks)
	case snap.Gate.Paused:
		vm.StatusTone = "amber"
		vm.StatusText = "已临时暂停 AI 操作"
	case vm.RunningActive:
		vm.StatusTone = "green"
		vm.StatusText = "本机运行正常 · 防休眠护航中"
	default:
		vm.StatusTone = "green"
		vm.StatusText = "本机服务正常 · 锁屏不断连"
	}

	if snap.Gate.Stopped {
		vm.GateTile = trayTileModel{
			Tone:     "red",
			Symbol:   "xmark.octagon.fill",
			Title:    "已紧急熔断",
			Subtitle: "点击恢复允许",
			NextOp:   "allow",
		}
		vm.StopButtonTitle = "解除熔断"
		vm.StopButtonSymbol = "play.fill"
		vm.StopButtonTone = "green"
		vm.StopButtonOp = "allow"
	} else if snap.Gate.Paused {
		vm.GateTile = trayTileModel{
			Tone:     "amber",
			Symbol:   "pause.fill",
			Title:    "已暂停操作",
			Subtitle: "点击继续执行",
			NextOp:   "resume",
		}
		vm.StopButtonTitle = "停止全部任务"
		vm.StopButtonSymbol = "octagon.fill"
		vm.StopButtonTone = "red"
		vm.StopButtonOp = "stop"
	} else {
		vm.GateTile = trayTileModel{
			Tone:     "green",
			Symbol:   "checkmark.shield.fill",
			Title:    "允许 AI 操作",
			Subtitle: "动键鼠自动避让",
			NextOp:   "pause",
		}
		vm.StopButtonTitle = "停止全部任务"
		vm.StopButtonSymbol = "octagon.fill"
		vm.StopButtonTone = "red"
		vm.StopButtonOp = "stop"
	}

	totalNodes := max(1, snap.TotalNodes)
	onlineNodes := snap.OnlineNodes
	if snap.DaemonReady && onlineNodes == 0 {
		onlineNodes = 1
	}
	nodeSummary := fmt.Sprintf("%d/%d 台电脑在线 ›", onlineNodes, totalNodes)
	if totalNodes == 1 && snap.DaemonReady {
		nodeSummary = "本机就绪 · 添加电脑 ›"
	} else if totalNodes == 2 && onlineNodes == 2 && len(snap.RemoteNodeLabels) == 1 {
		nodeSummary = "本机 + " + truncateTrayRunes(snap.RemoteNodeLabels[0], 7) + " 在线"
	}

	switch {
	case !snap.DaemonReady:
		vm.NetTile = trayTileModel{
			Tone:     "amber",
			Symbol:   "network",
			Title:    "网关离线",
			Subtitle: "点击拉起服务",
		}
	case relayBridge != nil && relayBridge.Online:
		vm.NetTile = trayTileModel{
			Tone:     "blue",
			Symbol:   "globe",
			Title:    "公网中继在线",
			Subtitle: nodeSummary,
		}
	case relayBridge != nil && snap.ActiveRemote > 0 && !relayBridge.Online:
		vm.NetTile = trayTileModel{
			Tone:     "amber",
			Symbol:   "exclamationmark.triangle.fill",
			Title:    "公网中继重连中",
			Subtitle: nodeSummary,
		}
	case embeddedBridge != nil && embeddedBridge.Online:
		vm.NetTile = trayTileModel{
			Tone:     "blue",
			Symbol:   "network",
			Title:    "内置直连已开",
			Subtitle: nodeSummary,
		}
	default:
		vm.NetTile = trayTileModel{
			Tone:     "teal",
			Symbol:   "desktopcomputer",
			Title:    "本机直连就绪",
			Subtitle: nodeSummary,
		}
	}

	// Urgent conditional alert banner
	ownerInboxAttention := max(snap.OwnerUnacked, snap.OwnerAwaitingReply)
	switch {
	case !snap.DaemonReady:
		vm.HasAlert = true
		vm.AlertTone = "red"
		vm.AlertSymbol = "exclamationmark.triangle.fill"
		vm.AlertTitle = "后台网关未运行，AI 暂时无法连入"
		vm.AlertAction = "一键启动 ›"
		vm.AlertOp = "start_daemon"
	case snap.PendingAsks > 0:
		vm.HasAlert = true
		vm.AlertTone = "amber"
		vm.AlertSymbol = "bell.badge.fill"
		vm.AlertTitle = fmt.Sprintf("有 %d 项操作请求正在等你确认", snap.PendingAsks)
		vm.AlertAction = "立即确认 ›"
		vm.AlertOp = "nav"
		vm.AlertPanel = "clients"
	case ownerInboxAttention > 0:
		vm.HasAlert = true
		vm.AlertTone = "amber"
		vm.AlertSymbol = "bell.badge.fill"
		vm.AlertTitle = fmt.Sprintf("收件箱有 %d 条 AI 协作留言待查看", ownerInboxAttention)
		vm.AlertAction = "打开收件箱 ›"
		vm.AlertOp = "nav"
		vm.AlertPanel = "collab"
	}

	vm.CopyCopied = !copiedUntil.IsZero() && now.Before(copiedUntil)
	if vm.CopyCopied {
		vm.CopyLabel = "已复制地址"
	} else {
		vm.CopyLabel = "复制" + vm.PreferredMCPKind
	}

	if snap.PendingAsks > 0 {
		vm.TrayBadgeText = fmt.Sprintf(" %d", snap.PendingAsks)
	}
	tipParts := []string{"Magterm " + vm.VersionBadge, vm.StatusText}
	if len(projected) > 0 {
		tipParts = append(tipParts, fmt.Sprintf("%d 个会话在列", len(projected)))
	}
	vm.TrayToolTip = strings.Join(tipParts, " · ")

	// Exact dynamic height computation matching buildPopoverViews
	y := 58.0 // header + divider
	if vm.HasAlert {
		y += 10.0 + 36.0
	}
	y += 10.0 + 64.0 // 2-column Control Center tiles
	y += 12.0 + 22.0 // section header
	if len(vm.Workers) == 0 {
		y += 56.0
	} else {
		y += float64(len(vm.Workers)) * 48.0
		if vm.ExtraWorkers > 0 {
			y += 28.0
		}
	}
	y += 10.0 + 38.0 // terminal & copy MCP strip
	y += 10.0 + 50.0 // divider + footer bar
	vm.TotalHeight = y

	var fp strings.Builder
	fmt.Fprintf(&fp, "%s|%s|%s|%t|%s|%s|%s|%s|%s|%s|%t|%s|%t|%s|%s|%.0f",
		vm.VersionBadge, vm.StatusTone, vm.StatusText, vm.HasAlert, vm.AlertTitle,
		vm.GateTile.Tone, vm.GateTile.Title, vm.NetTile.Tone, vm.NetTile.Title, vm.NetTile.Subtitle,
		vm.RunningActive, vm.RunningText, vm.CopyCopied, vm.CopyLabel, vm.StopButtonOp, vm.TotalHeight)
	for _, w := range vm.Workers {
		fmt.Fprintf(&fp, "|%s:%s:%s:%s", w.ID, w.Title, w.Subtitle, w.BadgeText)
	}
	vm.Fingerprint = fp.String()
	return vm
}

func fetchTraySnapshot() traySnapshot {
	home := engine.DefaultDir()
	snap := traySnapshot{
		FetchedAt:  time.Now(),
		Version:    engine.Version,
		Gate:       gateway.LoadGateStatusFromDir(home),
		TotalNodes: 1,
	}
	ready, ver := daemonHealth()
	snap.DaemonReady = ready
	if ver != "" {
		snap.Version = ver
	}
	if !ready {
		return snap
	}
	snap.OnlineNodes = 1

	tokBytes, err := os.ReadFile(filepath.Join(home, "admin.token"))
	if err != nil {
		return snap
	}
	tok := strings.TrimSpace(string(tokBytes))
	if tok == "" {
		return snap
	}
	base := desktopBase()
	doAuthGet := func(path string, timeout time.Duration, dst any) bool {
		req, rErr := http.NewRequest(http.MethodGet, base+path, nil)
		if rErr != nil {
			return false
		}
		req.Header.Set("Authorization", "Bearer "+tok)
		client := http.Client{Timeout: timeout}
		resp, dErr := client.Do(req)
		if dErr != nil {
			return false
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			return false
		}
		return json.NewDecoder(resp.Body).Decode(dst) == nil
	}

	var (
		wg        sync.WaitGroup
		boardResp struct {
			Workers          []engine.CollabWorker   `json:"workers"`
			OwnerInboxCounts engine.OwnerInboxCounts `json:"owner_inbox_counts"`
		}
		asksResp struct {
			Asks []json.RawMessage `json:"asks"`
		}
		rtResp      engine.RuntimeSummary
		ingressResp gateway.MCPIngressStatus
		nodesResp   []engine.NodeView
		okBoard     bool
		okAsks      bool
		okRT        bool
		okIngress   bool
		okNodes     bool
	)

	wg.Add(5)
	go func() {
		defer wg.Done()
		okBoard = doAuthGet("/api/v1/collab/board?include_idle=1&limit=12", 550*time.Millisecond, &boardResp)
	}()
	go func() {
		defer wg.Done()
		okAsks = doAuthGet("/api/v1/human-asks", 500*time.Millisecond, &asksResp)
	}()
	go func() {
		defer wg.Done()
		okRT = doAuthGet("/api/v1/runtime", 450*time.Millisecond, &rtResp)
	}()
	go func() {
		defer wg.Done()
		okIngress = doAuthGet("/api/v1/mcp-ingress", 500*time.Millisecond, &ingressResp)
	}()
	go func() {
		defer wg.Done()
		okNodes = doAuthGet("/api/v1/nodes", 600*time.Millisecond, &nodesResp)
	}()
	wg.Wait()

	if okBoard {
		snap.Workers = boardResp.Workers
		snap.OwnerUnacked = boardResp.OwnerInboxCounts.OwnerUnacked
		snap.OwnerAwaitingReply = boardResp.OwnerInboxCounts.OwnerAwaitingReply
	}
	if okAsks {
		snap.PendingAsks = len(asksResp.Asks)
	}
	if okRT {
		snap.Runtime = rtResp
	}
	if okIngress {
		snap.Bridges = ingressResp.Bridges
		snap.ActiveRemote = ingressResp.ActiveClients
	}
	if okNodes && len(nodesResp) > 0 {
		snap.TotalNodes = len(nodesResp)
		online := 0
		var remLabels []string
		for _, n := range nodesResp {
			if n.Online {
				online++
				if !n.IsLocal {
					lbl := strings.TrimSpace(n.Label)
					if lbl == "" {
						lbl = n.Name
					}
					remLabels = append(remLabels, lbl)
				}
			}
		}
		snap.OnlineNodes = online
		snap.RemoteNodeLabels = remLabels
	}
	return snap
}

// --- Native AppKit Controls & Styling ---

type trayCardBinding struct {
	bgBox       objc.ID
	restFill    objc.ID
	hoverFill   objc.ID
	pressFill   objc.ID
	restBorder  objc.ID
	hoverBorder objc.ID
	hovered     bool
	pressed     bool
	onClick     func(anchor objc.ID)
}

func (c *trayCardBinding) applyVisualState() {
	if c == nil || c.bgBox == 0 {
		return
	}
	fill := c.restFill
	border := c.restBorder
	if c.pressed && c.pressFill != 0 {
		fill = c.pressFill
		if c.hoverBorder != 0 {
			border = c.hoverBorder
		}
	} else if c.hovered {
		if c.hoverFill != 0 {
			fill = c.hoverFill
		}
		if c.hoverBorder != 0 {
			border = c.hoverBorder
		}
	}
	if fill != 0 {
		c.bgBox.Send(sel("setFillColor:"), fill)
	}
	if border != 0 {
		c.bgBox.Send(sel("setBorderColor:"), border)
	}
}

var activeTrayHost *desktopHost

func registerTrayViewClasses(h *desktopHost) error {
	activeTrayHost = h
	flippedCls, err := objc.RegisterClass("MagtermFlippedView", objc.GetClass("NSView"), nil, nil, []objc.MethodDef{
		{Cmd: sel("isFlipped"), Fn: func(_ objc.ID, _ objc.SEL) bool { return true }},
	})
	if err != nil {
		return err
	}
	h.flippedViewClass = flippedCls

	hitCls, err := objc.RegisterClass("MagtermHitOverlayView", objc.GetClass("NSView"), nil, nil, []objc.MethodDef{
		{Cmd: sel("isFlipped"), Fn: func(_ objc.ID, _ objc.SEL) bool { return true }},
		{Cmd: sel("acceptsFirstMouse:"), Fn: func(_ objc.ID, _ objc.SEL, _ objc.ID) bool { return true }},
		{Cmd: sel("resetCursorRects"), Fn: func(view objc.ID, _ objc.SEL) {
			if activeTrayHost == nil || activeTrayHost.cards[view] == nil {
				return
			}
			b := objc.Send[nativeRect](view, sel("bounds"))
			view.Send(sel("addCursorRect:cursor:"), b, cls("NSCursor").Send(sel("pointingHandCursor")))
		}},
		{Cmd: sel("updateTrackingAreas"), Fn: func(view objc.ID, _ objc.SEL) {
			pool := cls("NSAutoreleasePool").Send(sel("new"))
			defer pool.Send(sel("drain"))
			areas := view.Send(sel("trackingAreas"))
			if areas != 0 {
				cp := areas.Send(sel("copy"))
				n := int(cp.Send(sel("count")))
				for i := 0; i < n; i++ {
					ta := cp.Send(sel("objectAtIndex:"), uint64(i))
					view.Send(sel("removeTrackingArea:"), ta)
				}
				cp.Send(sel("release"))
			}
			// NSTrackingMouseEnteredAndExited | NSTrackingActiveAlways | NSTrackingInVisibleRect
			ta := cls("NSTrackingArea").Send(sel("alloc")).Send(
				sel("initWithRect:options:owner:userInfo:"),
				rect(0, 0, 0, 0), uint64(0x01|0x80|0x200), view, objc.ID(0),
			)
			view.Send(sel("addTrackingArea:"), ta)
			ta.Send(sel("release"))
		}},
		{Cmd: sel("mouseEntered:"), Fn: func(view objc.ID, _ objc.SEL, _ objc.ID) {
			pool := cls("NSAutoreleasePool").Send(sel("new"))
			defer pool.Send(sel("drain"))
			if activeTrayHost == nil {
				return
			}
			if card := activeTrayHost.cards[view]; card != nil {
				card.hovered = true
				card.applyVisualState()
			}
		}},
		{Cmd: sel("mouseExited:"), Fn: func(view objc.ID, _ objc.SEL, _ objc.ID) {
			pool := cls("NSAutoreleasePool").Send(sel("new"))
			defer pool.Send(sel("drain"))
			if activeTrayHost == nil {
				return
			}
			if card := activeTrayHost.cards[view]; card != nil {
				card.hovered = false
				card.pressed = false
				card.applyVisualState()
			}
		}},
		{Cmd: sel("mouseDown:"), Fn: func(view objc.ID, _ objc.SEL, _ objc.ID) {
			pool := cls("NSAutoreleasePool").Send(sel("new"))
			defer pool.Send(sel("drain"))
			if activeTrayHost == nil {
				return
			}
			if card := activeTrayHost.cards[view]; card != nil {
				card.pressed = true
				card.applyVisualState()
			}
		}},
		{Cmd: sel("mouseUp:"), Fn: func(view objc.ID, _ objc.SEL, event objc.ID) {
			pool := cls("NSAutoreleasePool").Send(sel("new"))
			defer pool.Send(sel("drain"))
			if activeTrayHost == nil {
				return
			}
			card := activeTrayHost.cards[view]
			if card == nil {
				return
			}
			wasPressed := card.pressed
			card.pressed = false
			b := objc.Send[nativeRect](view, sel("bounds"))
			winPt := objc.Send[nativePoint](event, sel("locationInWindow"))
			pt := objc.Send[nativePoint](view, sel("convertPoint:fromView:"), winPt, objc.ID(0))
			inside := pt.X >= 0 && pt.Y >= 0 && pt.X <= b.Size.W && pt.Y <= b.Size.H
			card.hovered = inside
			card.applyVisualState()
			if wasPressed && inside && card.onClick != nil {
				card.onClick(view)
			}
		}},
	})
	if err != nil {
		return err
	}
	h.hitOverlayClass = hitCls
	return nil
}

func nsColor(selector string) objc.ID {
	return cls("NSColor").Send(sel(selector))
}

func nsColorAlpha(base objc.ID, alpha float64) objc.ID {
	if base == 0 {
		return 0
	}
	return base.Send(sel("colorWithAlphaComponent:"), alpha)
}

func tonePrimaryColor(tone string) objc.ID {
	switch tone {
	case "green":
		return nsColor("systemGreenColor")
	case "amber":
		return nsColor("systemOrangeColor")
	case "red":
		return nsColor("systemRedColor")
	case "blue":
		return nsColor("systemBlueColor")
	case "teal":
		return nsColor("systemTealColor")
	default:
		return nsColor("secondaryLabelColor")
	}
}

func nsFont(size, weight float64) objc.ID {
	return cls("NSFont").Send(sel("systemFontOfSize:weight:"), size, weight)
}

func nsMonoFont(size, weight float64) objc.ID {
	return cls("NSFont").Send(sel("monospacedSystemFontOfSize:weight:"), size, weight)
}

func makeCustomBox(r nativeRect, radius, borderW float64, fill, border objc.ID) objc.ID {
	box := cls("NSBox").Send(sel("alloc")).Send(sel("initWithFrame:"), r)
	box.Send(sel("setBoxType:"), uint64(4)) // NSBoxCustom
	box.Send(sel("setTitlePosition:"), uint64(0))
	box.Send(sel("setContentViewMargins:"), nativeSize{W: 0, H: 0})
	box.Send(sel("setTransparent:"), false)
	if borderW > 0 && border != 0 {
		box.Send(sel("setBorderType:"), uint64(1)) // NSLineBorder
		box.Send(sel("setBorderWidth:"), borderW)
		box.Send(sel("setBorderColor:"), border)
	} else {
		box.Send(sel("setBorderType:"), uint64(0)) // NSNoBorder
		box.Send(sel("setBorderWidth:"), float64(0))
	}
	box.Send(sel("setCornerRadius:"), radius)
	if fill != 0 {
		box.Send(sel("setFillColor:"), fill)
	} else {
		box.Send(sel("setFillColor:"), nsColor("clearColor"))
	}
	return box
}

func addOwnedSubview(parent, child objc.ID) {
	parent.Send(sel("addSubview:"), child)
	child.Send(sel("release"))
}

func addLabel(parent objc.ID, r nativeRect, text string, font, color objc.ID) objc.ID {
	tf := cls("NSTextField").Send(sel("labelWithString:"), str(text))
	tf.Send(sel("setFrame:"), r)
	if font != 0 {
		tf.Send(sel("setFont:"), font)
	}
	if color != 0 {
		tf.Send(sel("setTextColor:"), color)
	}
	tf.Send(sel("setLineBreakMode:"), uint64(4)) // NSLineBreakByTruncatingTail
	tf.Send(sel("setMaximumNumberOfLines:"), int64(1))
	tf.Send(sel("setUsesSingleLineMode:"), true)
	parent.Send(sel("addSubview:"), tf)
	return tf
}

func measureLabelSize(text string, font objc.ID) nativeSize {
	tf := cls("NSTextField").Send(sel("labelWithString:"), str(text))
	if font != 0 {
		tf.Send(sel("setFont:"), font)
	}
	tf.Send(sel("sizeToFit"))
	return objc.Send[nativeRect](tf, sel("frame")).Size
}

func makeSymbolImage(symbol string, ptSize, weight float64) objc.ID {
	img := cls("NSImage").Send(sel("imageWithSystemSymbolName:accessibilityDescription:"), str(symbol), objc.ID(0))
	if img == 0 && symbol != "circle.fill" {
		img = cls("NSImage").Send(sel("imageWithSystemSymbolName:accessibilityDescription:"), str("circle.fill"), objc.ID(0))
	}
	if img == 0 {
		return 0
	}
	cfg := cls("NSImageSymbolConfiguration").Send(sel("configurationWithPointSize:weight:"), ptSize, weight)
	if cfg != 0 {
		configured := img.Send(sel("imageWithSymbolConfiguration:"), cfg)
		if configured != 0 {
			return configured
		}
	}
	return img
}

func addSymbolView(parent objc.ID, r nativeRect, symbol string, ptSize, weight float64, tint objc.ID) objc.ID {
	iv := cls("NSImageView").Send(sel("alloc")).Send(sel("initWithFrame:"), r)
	img := makeSymbolImage(symbol, ptSize, weight)
	if img != 0 {
		iv.Send(sel("setImage:"), img)
	}
	iv.Send(sel("setImageScaling:"), uint64(0)) // NSImageScaleProportionallyDown
	if tint != 0 {
		iv.Send(sel("setContentTintColor:"), tint)
	}
	addOwnedSubview(parent, iv)
	return iv
}

func (h *desktopHost) newFlippedContainer(r nativeRect) objc.ID {
	return objc.ID(h.flippedViewClass).Send(sel("alloc")).Send(sel("initWithFrame:"), r)
}

func (h *desktopHost) attachHitOverlay(container objc.ID, w, ht float64, tooltip string, binding trayCardBinding) objc.ID {
	overlay := objc.ID(h.hitOverlayClass).Send(sel("alloc")).Send(sel("initWithFrame:"), rect(0, 0, w, ht))
	if tooltip != "" {
		overlay.Send(sel("setToolTip:"), str(tooltip))
	}
	cp := binding
	cp.restFill.Send(sel("retain"))
	cp.hoverFill.Send(sel("retain"))
	cp.pressFill.Send(sel("retain"))
	if cp.restBorder != 0 {
		cp.restBorder.Send(sel("retain"))
	}
	if cp.hoverBorder != 0 {
		cp.hoverBorder.Send(sel("retain"))
	}
	h.cards[overlay] = &cp
	addOwnedSubview(container, overlay)
	return overlay
}

func (h *desktopHost) clearCardBindings() {
	for _, c := range h.cards {
		if c == nil {
			continue
		}
		for _, col := range []objc.ID{c.restFill, c.hoverFill, c.pressFill, c.restBorder, c.hoverBorder} {
			if col != 0 {
				col.Send(sel("release"))
			}
		}
	}
	clear(h.cards)
}

func (h *desktopHost) ensurePopoverCreated() {
	if h.panel != 0 {
		return
	}
	h.cards = map[objc.ID]*trayCardBinding{}
	h.panel = cls("NSPopover").Send(sel("new"))
	h.panel.Send(sel("setBehavior:"), uint64(1)) // NSPopoverBehaviorTransient
	h.panel.Send(sel("setAnimates:"), true)
	h.panel.Send(sel("setDelegate:"), h.target)
	initH := 360.0
	h.panel.Send(sel("setContentSize:"), nativeSize{W: trayPopoverWidth, H: initH})
	vc := cls("NSViewController").Send(sel("new"))
	h.popoverRoot = h.newFlippedContainer(rect(0, 0, trayPopoverWidth, initH))
	vc.Send(sel("setView:"), h.popoverRoot)
	h.panel.Send(sel("setContentViewController:"), vc)
	h.popoverRoot.Send(sel("release"))
	vc.Send(sel("release"))
}

func (h *desktopHost) rebuildPopoverViews(vm trayViewModel) {
	h.ensurePopoverCreated()
	if vm.Fingerprint == h.lastVMFingerprint && h.lastVMFingerprint != "" {
		return
	}
	h.lastVMFingerprint = vm.Fingerprint

	// Tear down previous subviews & retained palette objects cleanly
	subs := h.popoverRoot.Send(sel("subviews"))
	if subs != 0 {
		cp := subs.Send(sel("copy"))
		cnt := int(cp.Send(sel("count")))
		for i := 0; i < cnt; i++ {
			cp.Send(sel("objectAtIndex:"), uint64(i)).Send(sel("removeFromSuperview"))
		}
		cp.Send(sel("release"))
	}
	h.clearCardBindings()

	h.popoverRoot.Send(sel("setFrame:"), rect(0, 0, trayPopoverWidth, vm.TotalHeight))
	h.panel.Send(sel("setContentSize:"), nativeSize{W: trayPopoverWidth, H: vm.TotalHeight})

	lblCol := nsColor("labelColor")
	secCol := nsColor("secondaryLabelColor")
	terCol := nsColor("tertiaryLabelColor")
	sepCol := nsColor("separatorColor")
	clearCol := nsColor("clearColor")

	neutralRest := nsColorAlpha(lblCol, 0.045)
	neutralHover := nsColorAlpha(lblCol, 0.095)
	neutralPress := nsColorAlpha(lblCol, 0.14)
	neutralBorder := nsColorAlpha(lblCol, 0.09)
	neutralHoverBorder := nsColorAlpha(lblCol, 0.16)

	// 1. Header Bar (y = 12..50)
	brandBox := makeCustomBox(rect(trayPadX, 13, 34, 34), 9, 1, nsColorAlpha(lblCol, 0.055), neutralBorder)
	addOwnedSubview(h.popoverRoot, brandBox)
	birdImg := cls("NSImage").Send(sel("imageNamed:"), str("TrayBird"))
	if birdImg != 0 {
		iv := cls("NSImageView").Send(sel("alloc")).Send(sel("initWithFrame:"), rect(trayPadX+8, 13+8, 18, 18))
		birdImg.Send(sel("setTemplate:"), true)
		iv.Send(sel("setImage:"), birdImg)
		iv.Send(sel("setContentTintColor:"), lblCol)
		addOwnedSubview(h.popoverRoot, iv)
	} else {
		addSymbolView(h.popoverRoot, rect(trayPadX+7, 13+7, 20, 20), "bird.fill", 14, 0.3, lblCol)
	}

	titleFont := nsFont(14.5, 0.4) // Bold
	titleSz := measureLabelSize("Magterm", titleFont)
	addLabel(h.popoverRoot, rect(56, 12, titleSz.W+4, 19), "Magterm", titleFont, lblCol)

	verFont := nsMonoFont(10.5, 0.23) // Medium monospaced
	verSz := measureLabelSize(vm.VersionBadge, verFont)
	verPillW := verSz.W + 10
	verX := 56 + titleSz.W + 6
	verPill := makeCustomBox(rect(verX, 13.5, verPillW, 17), 5, 0, nsColorAlpha(lblCol, 0.065), 0)
	addOwnedSubview(h.popoverRoot, verPill)
	addLabel(h.popoverRoot, rect(verX+5, 14.5, verSz.W+4, 15), vm.VersionBadge, verFont, secCol)

	// Glowing live status LED + subtitle
	stColor := tonePrimaryColor(vm.StatusTone)
	halo := makeCustomBox(rect(55, 33.5, 13, 13), 6.5, 0, nsColorAlpha(stColor, 0.22), 0)
	addOwnedSubview(h.popoverRoot, halo)
	dot := makeCustomBox(rect(58, 36.5, 7, 7), 3.5, 0, stColor, 0)
	addOwnedSubview(h.popoverRoot, dot)
	addLabel(h.popoverRoot, rect(71, 32, 168, 16), vm.StatusText, nsFont(11.5, 0.0), secCol)

	// Header right quick icon toolbar (4 buttons: Refresh, Mobile QR, Browser, Settings)
	type hdrAction struct {
		symbol  string
		tooltip string
		fn      func(objc.ID)
	}
	hdrBtns := []hdrAction{
		{"arrow.clockwise", "立即刷新状态", func(_ objc.ID) { h.triggerAsyncRefresh() }},
		{"qrcode", "手机 / iPad 扫码随身遥控", func(_ objc.ID) { h.openWindowAt("gateway", "") }},
		{"safari", "在浏览器中打开控制台", func(_ objc.ID) {
			if h.panel != 0 {
				h.panel.Send(sel("performClose:"), objc.ID(0))
			}
			h.openBrowser()
		}},
		{"gearshape", "系统权限与扩展设置", func(_ objc.ID) { h.openWindowAt("capabilities", "system") }},
	}
	hx := trayPopoverWidth - trayPadX - float64(len(hdrBtns))*28 - float64(len(hdrBtns)-1)*4
	for _, b := range hdrBtns {
		fn := b.fn
		wrap := h.newFlippedContainer(rect(hx, 16, 28, 28))
		bg := makeCustomBox(rect(0, 0, 28, 28), 7, 0, clearCol, 0)
		addOwnedSubview(wrap, bg)
		addSymbolView(wrap, rect(4, 4, 20, 20), b.symbol, 12.5, 0.23, secCol)
		h.attachHitOverlay(wrap, 28, 28, b.tooltip, trayCardBinding{
			bgBox:     bg,
			restFill:  clearCol,
			hoverFill: neutralHover,
			pressFill: neutralPress,
			onClick:   fn,
		})
		addOwnedSubview(h.popoverRoot, wrap)
		hx += 32
	}

	// Hairline divider
	divTop := makeCustomBox(rect(trayPadX, 57, trayInnerWidth, 1), 0, 0, sepCol, 0)
	addOwnedSubview(h.popoverRoot, divTop)
	y := 58.0

	// 2. Conditional Urgent Alert Banner
	if vm.HasAlert {
		y += 10
		alCol := tonePrimaryColor(vm.AlertTone)
		alWrap := h.newFlippedContainer(rect(trayPadX, y, trayInnerWidth, 36))
		alBg := makeCustomBox(rect(0, 0, trayInnerWidth, 36), 10, 1, nsColorAlpha(alCol, 0.14), nsColorAlpha(alCol, 0.36))
		addOwnedSubview(alWrap, alBg)
		addSymbolView(alWrap, rect(10, 8, 20, 20), vm.AlertSymbol, 13, 0.3, alCol)

		actFont := nsFont(11.5, 0.3)
		actSz := measureLabelSize(vm.AlertAction, actFont)
		actX := trayInnerWidth - actSz.W - 12
		addLabel(alWrap, rect(34, 9.5, actX-38, 17), vm.AlertTitle, nsFont(12, 0.23), lblCol)
		addLabel(alWrap, rect(actX, 10, actSz.W+4, 16), vm.AlertAction, actFont, alCol)

		alertOp := vm.AlertOp
		alertPanel := vm.AlertPanel
		h.attachHitOverlay(alWrap, trayInnerWidth, 36, vm.AlertTitle, trayCardBinding{
			bgBox:       alBg,
			restFill:    nsColorAlpha(alCol, 0.14),
			hoverFill:   nsColorAlpha(alCol, 0.22),
			pressFill:   nsColorAlpha(alCol, 0.28),
			restBorder:  nsColorAlpha(alCol, 0.36),
			hoverBorder: nsColorAlpha(alCol, 0.55),
			onClick: func(_ objc.ID) {
				if alertOp == "start_daemon" {
					go func() {
						ensureDesktopDaemon()
						time.Sleep(450 * time.Millisecond)
						h.triggerAsyncRefresh()
					}()
					return
				}
				h.openWindowAt(alertPanel, "")
			},
		})
		addOwnedSubview(h.popoverRoot, alWrap)
		y += 36
	}

	// 3. Control Center 2-Column Bento Tiles (height = 64)
	y += 10
	tileW := (trayInnerWidth - 10) / 2
	buildBentoTile := func(x float64, tm trayTileModel, emphasized bool, tooltip string, onClick func(objc.ID)) {
		tCol := tonePrimaryColor(tm.Tone)
		rFill := neutralRest
		hFill := neutralHover
		pFill := neutralPress
		rBdr := neutralBorder
		hBdr := neutralHoverBorder
		if emphasized {
			rFill = nsColorAlpha(tCol, 0.14)
			hFill = nsColorAlpha(tCol, 0.22)
			pFill = nsColorAlpha(tCol, 0.28)
			rBdr = nsColorAlpha(tCol, 0.38)
			hBdr = nsColorAlpha(tCol, 0.55)
		}
		card := h.newFlippedContainer(rect(x, y, tileW, 64))
		bg := makeCustomBox(rect(0, 0, tileW, 64), 12, 1, rFill, rBdr)
		addOwnedSubview(card, bg)

		// Circular Control-Center icon badge (30x30)
		badge := makeCustomBox(rect(11, 17, 30, 30), 15, 0, tCol, 0)
		addOwnedSubview(card, badge)
		addSymbolView(card, rect(15, 21, 22, 22), tm.Symbol, 13, 0.3, nsColor("whiteColor"))

		addLabel(card, rect(49, 14, tileW-57, 17), tm.Title, nsFont(12.5, 0.3), lblCol)
		addLabel(card, rect(49, 33, tileW-57, 15), tm.Subtitle, nsFont(11, 0.0), secCol)

		h.attachHitOverlay(card, tileW, 64, tooltip, trayCardBinding{
			bgBox:       bg,
			restFill:    rFill,
			hoverFill:   hFill,
			pressFill:   pFill,
			restBorder:  rBdr,
			hoverBorder: hBdr,
			onClick:     onClick,
		})
		addOwnedSubview(h.popoverRoot, card)
	}

	nextGateOp := vm.GateTile.NextOp
	buildBentoTile(trayPadX, vm.GateTile, snapGateEmphasized(vm.GateTile.Tone), "点击切换暂停或恢复本机 AI 操作", func(_ objc.ID) {
		go func() {
			controlLocalHumanGate(nextGateOp)
			h.triggerAsyncRefresh()
		}()
	})
	buildBentoTile(trayPadX+tileW+10, vm.NetTile, false, "查看我的电脑与跨网连接拓扑", func(_ objc.ID) {
		if !strings.Contains(vm.StatusText, "未启动") {
			h.openWindowAt("workspaces", "")
			return
		}
		go func() {
			ensureDesktopDaemon()
			time.Sleep(450 * time.Millisecond)
			h.triggerAsyncRefresh()
		}()
	})
	y += 64

	// 4. Active AI Workers Section
	y += 12
	addLabel(h.popoverRoot, rect(trayPadX+2, y+3, 220, 16), vm.SectionTitle, nsFont(11.5, 0.3), secCol)

	boardLinkFont := nsFont(11.5, 0.23)
	boardLinkText := "协作看板 ›"
	blSz := measureLabelSize(boardLinkText, boardLinkFont)
	blW := blSz.W + 12
	blWrap := h.newFlippedContainer(rect(trayPopoverWidth-trayPadX-blW, y, blW, 22))
	blBg := makeCustomBox(rect(0, 0, blW, 22), 6, 0, clearCol, 0)
	addOwnedSubview(blWrap, blBg)
	addLabel(blWrap, rect(6, 3, blSz.W+4, 16), boardLinkText, boardLinkFont, nsColor("controlAccentColor"))
	h.attachHitOverlay(blWrap, blW, 22, "打开 AI 对话与协作看板", trayCardBinding{
		bgBox:     blBg,
		restFill:  clearCol,
		hoverFill: neutralHover,
		pressFill: neutralPress,
		onClick:   func(_ objc.ID) { h.openWindowAt("collab", "") },
	})
	addOwnedSubview(h.popoverRoot, blWrap)
	y += 22

	if len(vm.Workers) == 0 {
		emptyWrap := h.newFlippedContainer(rect(trayPadX, y, trayInnerWidth, 56))
		emptyBg := makeCustomBox(rect(0, 0, trayInnerWidth, 56), 12, 1, neutralRest, neutralBorder)
		addOwnedSubview(emptyWrap, emptyBg)

		icSq := makeCustomBox(rect(12, 14, 28, 28), 8, 0, nsColorAlpha(lblCol, 0.06), 0)
		addOwnedSubview(emptyWrap, icSq)
		addSymbolView(emptyWrap, rect(16, 18, 20, 20), "sparkles", 13, 0.23, secCol)

		addLabel(emptyWrap, rect(49, 11, trayInnerWidth-62, 17), "当前暂无 AI 会话在岗", nsFont(12.5, 0.23), lblCol)
		addLabel(emptyWrap, rect(49, 29, trayInnerWidth-62, 15), "在 Claude、Gemini、Codex 执行命令自动挂牌 · 管理 AI ›", nsFont(11, 0.0), secCol)

		h.attachHitOverlay(emptyWrap, trayInnerWidth, 56, "打开「我的 AI」配置软件接入", trayCardBinding{
			bgBox:       emptyBg,
			restFill:    neutralRest,
			hoverFill:   neutralHover,
			pressFill:   neutralPress,
			restBorder:  neutralBorder,
			hoverBorder: neutralHoverBorder,
			onClick:     func(_ objc.ID) { h.openWindowAt("clients", "") },
		})
		addOwnedSubview(h.popoverRoot, emptyWrap)
		y += 56
	} else {
		listH := float64(len(vm.Workers)) * 48.0
		if vm.ExtraWorkers > 0 {
			listH += 28.0
		}
		listCard := h.newFlippedContainer(rect(trayPadX, y, trayInnerWidth, listH))
		listBg := makeCustomBox(rect(0, 0, trayInnerWidth, listH), 12, 1, neutralRest, neutralBorder)
		addOwnedSubview(listCard, listBg)

		rowY := 0.0
		pillFont := nsFont(10.5, 0.3)
		for i, w := range vm.Workers {
			if i > 0 {
				sep := makeCustomBox(rect(48, rowY, trayInnerWidth-58, 1), 0, 0, nsColorAlpha(lblCol, 0.065), 0)
				addOwnedSubview(listCard, sep)
			}
			rowWrap := h.newFlippedContainer(rect(0, rowY, trayInnerWidth, 48))
			rowBg := makeCustomBox(rect(2, 2, trayInnerWidth-4, 44), 9, 0, clearCol, 0)
			addOwnedSubview(rowWrap, rowBg)

			wCol := tonePrimaryColor(w.Tone)
			avFill := nsColorAlpha(wCol, 0.16)
			if w.Tone == "muted" {
				avFill = nsColorAlpha(lblCol, 0.065)
			}
			avBox := makeCustomBox(rect(11, 10, 28, 28), 8, 0, avFill, 0)
			addOwnedSubview(rowWrap, avBox)
			addSymbolView(rowWrap, rect(15, 14, 20, 20), w.Symbol, 12.5, 0.25, wCol)

			pSz := measureLabelSize(w.BadgeText, pillFont)
			pillW := pSz.W + 12
			pillX := trayInnerWidth - pillW - 11
			pillFill := nsColorAlpha(wCol, 0.15)
			if w.Tone == "muted" {
				pillFill = nsColorAlpha(lblCol, 0.065)
			}
			pillBox := makeCustomBox(rect(pillX, 15, pillW, 18), 6, 0, pillFill, 0)
			addOwnedSubview(rowWrap, pillBox)
			addLabel(rowWrap, rect(pillX+6, 16.5, pSz.W+4, 15), w.BadgeText, pillFont, wCol)

			textMaxW := pillX - 54
			addLabel(rowWrap, rect(48, 8, textMaxW, 17), w.Title, nsFont(12.5, 0.23), lblCol)
			addLabel(rowWrap, rect(48, 25.5, textMaxW, 15), w.Subtitle, nsFont(11, 0.0), secCol)

			h.attachHitOverlay(rowWrap, trayInnerWidth, 48, w.Title+"（点击打开协作看板）", trayCardBinding{
				bgBox:     rowBg,
				restFill:  clearCol,
				hoverFill: nsColorAlpha(lblCol, 0.065),
				pressFill: nsColorAlpha(lblCol, 0.11),
				onClick:   func(_ objc.ID) { h.openWindowAt("collab", "") },
			})
			addOwnedSubview(listCard, rowWrap)
			rowY += 48
		}

		if vm.ExtraWorkers > 0 {
			sep := makeCustomBox(rect(12, rowY, trayInnerWidth-24, 1), 0, 0, nsColorAlpha(lblCol, 0.065), 0)
			addOwnedSubview(listCard, sep)
			moreWrap := h.newFlippedContainer(rect(0, rowY, trayInnerWidth, 28))
			moreBg := makeCustomBox(rect(2, 2, trayInnerWidth-4, 24), 7, 0, clearCol, 0)
			addOwnedSubview(moreWrap, moreBg)
			moreTxt := fmt.Sprintf("还有 %d 个会话在列 · 查看全部 ›", vm.ExtraWorkers)
			addLabel(moreWrap, rect(14, 6.5, trayInnerWidth-28, 15), moreTxt, nsFont(11, 0.23), terCol)
			h.attachHitOverlay(moreWrap, trayInnerWidth, 28, "查看全部 AI 会话", trayCardBinding{
				bgBox:     moreBg,
				restFill:  clearCol,
				hoverFill: nsColorAlpha(lblCol, 0.06),
				pressFill: nsColorAlpha(lblCol, 0.10),
				onClick:   func(_ objc.ID) { h.openWindowAt("collab", "") },
			})
			addOwnedSubview(listCard, moreWrap)
		}

		addOwnedSubview(h.popoverRoot, listCard)
		y += listH
	}

	// 5. Terminal Activity & 1-Click Copy MCP Strip (height = 38)
	y += 10
	copyW := 116.0
	termW := trayInnerWidth - copyW - 8

	termWrap := h.newFlippedContainer(rect(trayPadX, y, termW, 38))
	termBg := makeCustomBox(rect(0, 0, termW, 38), 10, 1, neutralRest, neutralBorder)
	addOwnedSubview(termWrap, termBg)
	termTint := secCol
	if vm.RunningActive {
		termTint = nsColor("systemGreenColor")
	}
	addSymbolView(termWrap, rect(10, 9, 20, 20), "terminal.fill", 12, 0.25, termTint)
	addLabel(termWrap, rect(33, 11, termW-41, 16), vm.RunningText, nsFont(11.5, 0.23), lblCol)
	h.attachHitOverlay(termWrap, termW, 38, "打开「命令与终端」查看实时输出", trayCardBinding{
		bgBox:       termBg,
		restFill:    neutralRest,
		hoverFill:   neutralHover,
		pressFill:   neutralPress,
		restBorder:  neutralBorder,
		hoverBorder: neutralHoverBorder,
		onClick:     func(_ objc.ID) { h.openWindowAt("jobs", "") },
	})
	addOwnedSubview(h.popoverRoot, termWrap)

	copyWrap := h.newFlippedContainer(rect(trayPadX+termW+8, y, copyW, 38))
	cpRest := neutralRest
	cpHover := neutralHover
	cpBdr := neutralBorder
	cpSym := "doc.on.doc"
	cpCol := lblCol
	if vm.CopyCopied {
		gCol := nsColor("systemGreenColor")
		cpRest = nsColorAlpha(gCol, 0.15)
		cpHover = nsColorAlpha(gCol, 0.22)
		cpBdr = nsColorAlpha(gCol, 0.38)
		cpSym = "checkmark"
		cpCol = gCol
	}
	copyBg := makeCustomBox(rect(0, 0, copyW, 38), 10, 1, cpRest, cpBdr)
	addOwnedSubview(copyWrap, copyBg)
	addSymbolView(copyWrap, rect(9, 10, 18, 18), cpSym, 11.5, 0.3, cpCol)
	addLabel(copyWrap, rect(29, 11, copyW-35, 16), vm.CopyLabel, nsFont(11.5, 0.23), cpCol)
	mcpURL := vm.PreferredMCPURL
	h.attachHitOverlay(copyWrap, copyW, 38, "复制 "+mcpURL, trayCardBinding{
		bgBox:       copyBg,
		restFill:    cpRest,
		hoverFill:   cpHover,
		pressFill:   neutralPress,
		restBorder:  cpBdr,
		hoverBorder: neutralHoverBorder,
		onClick:     func(_ objc.ID) { h.copyMCPToPasteboard(mcpURL) },
	})
	addOwnedSubview(h.popoverRoot, copyWrap)
	y += 38

	// 6. Bottom Footer Action Bar (divider + 3 sculpted action pills)
	y += 10
	divBot := makeCustomBox(rect(trayPadX, y, trayInnerWidth, 1), 0, 0, sepCol, 0)
	addOwnedSubview(h.popoverRoot, divBot)
	btnY := y + 10

	// Primary button: 打开主控制台
	accent := nsColor("controlAccentColor")
	openW := 152.0
	openWrap := h.newFlippedContainer(rect(trayPadX, btnY, openW, 30))
	openBg := makeCustomBox(rect(0, 0, openW, 30), 8, 0, accent, 0)
	addOwnedSubview(openWrap, openBg)
	white := nsColor("whiteColor")
	addSymbolView(openWrap, rect(16, 6, 18, 18), "macwindow", 12, 0.3, white)
	addLabel(openWrap, rect(38, 6.5, openW-46, 17), "打开主控制台", nsFont(12.5, 0.3), white)
	h.attachHitOverlay(openWrap, openW, 30, "打开 Magterm 桌面主控制台窗口", trayCardBinding{
		bgBox:     openBg,
		restFill:  accent,
		hoverFill: nsColorAlpha(accent, 0.86),
		pressFill: nsColorAlpha(accent, 0.74),
		onClick:   func(_ objc.ID) { h.openWindowAt("", "") },
	})
	addOwnedSubview(h.popoverRoot, openWrap)

	// Middle button: 停止全部任务 / 解除熔断
	stopW := 120.0
	stopX := trayPadX + openW + 8
	stopCol := tonePrimaryColor(vm.StopButtonTone)
	stopWrap := h.newFlippedContainer(rect(stopX, btnY, stopW, 30))
	stopRest := nsColorAlpha(stopCol, 0.13)
	stopBdr := nsColorAlpha(stopCol, 0.34)
	stopBg := makeCustomBox(rect(0, 0, stopW, 30), 8, 1, stopRest, stopBdr)
	addOwnedSubview(stopWrap, stopBg)
	addSymbolView(stopWrap, rect(10, 6, 18, 18), vm.StopButtonSymbol, 11.5, 0.3, stopCol)
	addLabel(stopWrap, rect(30, 6.5, stopW-36, 17), vm.StopButtonTitle, nsFont(12, 0.3), stopCol)
	stopOp := vm.StopButtonOp
	h.attachHitOverlay(stopWrap, stopW, 30, "立即终止所有正在执行的 AI 任务并切换熔断锁", trayCardBinding{
		bgBox:       stopBg,
		restFill:    stopRest,
		hoverFill:   nsColorAlpha(stopCol, 0.22),
		pressFill:   nsColorAlpha(stopCol, 0.30),
		restBorder:  stopBdr,
		hoverBorder: nsColorAlpha(stopCol, 0.55),
		onClick: func(_ objc.ID) {
			go func() {
				controlLocalHumanGate(stopOp)
				h.triggerAsyncRefresh()
			}()
		},
	})
	addOwnedSubview(h.popoverRoot, stopWrap)

	// Right button: 更多 ▾ (pops up native NSMenu)
	moreW := trayInnerWidth - openW - stopW - 16
	moreX := stopX + stopW + 8
	moreWrap := h.newFlippedContainer(rect(moreX, btnY, moreW, 30))
	moreBg := makeCustomBox(rect(0, 0, moreW, 30), 8, 1, neutralRest, neutralBorder)
	addOwnedSubview(moreWrap, moreBg)
	addSymbolView(moreWrap, rect(8, 6, 18, 18), "ellipsis.circle", 12, 0.23, secCol)
	addLabel(moreWrap, rect(28, 6.5, moreW-32, 17), "更多", nsFont(12, 0.23), lblCol)
	h.attachHitOverlay(moreWrap, moreW, 30, "更多快捷操作与退出菜单", trayCardBinding{
		bgBox:       moreBg,
		restFill:    neutralRest,
		hoverFill:   neutralHover,
		pressFill:   neutralPress,
		restBorder:  neutralBorder,
		hoverBorder: neutralHoverBorder,
		onClick: func(anchor objc.ID) {
			h.syncContextMenu(vm)
			h.menu.Send(sel("popUpMenuPositioningItem:atLocation:inView:"), objc.ID(0), nativePoint{X: 0, Y: 34}, anchor)
		},
	})
	addOwnedSubview(h.popoverRoot, moreWrap)
}

func snapGateEmphasized(tone string) bool {
	return tone == "amber" || tone == "red"
}

func (h *desktopHost) copyMCPToPasteboard(rawURL string) {
	rawURL = strings.TrimSpace(rawURL)
	if rawURL == "" {
		return
	}
	pb := cls("NSPasteboard").Send(sel("generalPasteboard"))
	pb.Send(sel("clearContents"))
	pb.Send(sel("setString:forType:"), str(rawURL), str("public.utf8-plain-text"))

	h.snapMu.Lock()
	h.copiedUntil = time.Now().Add(1800 * time.Millisecond)
	h.snapMu.Unlock()
	h.applyLatestSnapshotOnMain()

	time.AfterFunc(1850*time.Millisecond, func() {
		h.scheduleApplyOnMain()
	})
}

func (h *desktopHost) scheduleApplyOnMain() {
	if h.target == 0 {
		return
	}
	pool := cls("NSAutoreleasePool").Send(sel("new"))
	defer pool.Send(sel("drain"))
	h.target.Send(sel("performSelectorOnMainThread:withObject:waitUntilDone:"), sel("applyPendingTraySnapshot:"), objc.ID(0), false)
}

func (h *desktopHost) triggerAsyncRefresh() {
	if !h.refreshInFlight.CompareAndSwap(false, true) {
		return
	}
	go func() {
		defer h.refreshInFlight.Store(false)
		snap := fetchTraySnapshot()
		h.snapMu.Lock()
		h.latestSnap = snap
		h.hasSnap = true
		h.snapMu.Unlock()
		h.scheduleApplyOnMain()
	}()
}

func (h *desktopHost) startPopoverPolling() {
	h.stopPopoverPolling()
	stopCh := make(chan struct{})
	h.pollStop = stopCh
	h.triggerAsyncRefresh()
	go func() {
		tk := time.NewTicker(2500 * time.Millisecond)
		defer tk.Stop()
		for {
			select {
			case <-stopCh:
				return
			case <-tk.C:
				h.triggerAsyncRefresh()
			}
		}
	}()
}

func (h *desktopHost) stopPopoverPolling() {
	if h.pollStop != nil {
		close(h.pollStop)
		h.pollStop = nil
	}
}

func (h *desktopHost) applyLatestSnapshotOnMain() {
	pool := cls("NSAutoreleasePool").Send(sel("new"))
	defer pool.Send(sel("drain"))

	h.snapMu.Lock()
	snap := h.latestSnap
	has := h.hasSnap
	copiedUntil := h.copiedUntil
	h.snapMu.Unlock()

	if !has {
		snap = traySnapshot{
			DaemonReady: true,
			Version:     engine.Version,
			Gate:        gateway.LoadGateStatusFromDir(engine.DefaultDir()),
			TotalNodes:  1,
			OnlineNodes: 1,
		}
	}
	vm := buildTrayViewModel(snap, time.Now(), copiedUntil)
	h.syncStatusButton(vm)
	h.syncContextMenu(vm)
	if h.panel != 0 {
		h.rebuildPopoverViews(vm)
	}
}

func (h *desktopHost) syncStatusButton(vm trayViewModel) {
	if h.button == 0 {
		return
	}
	h.button.Send(sel("setToolTip:"), str(vm.TrayToolTip))
	if h.hasStatusIcon {
		h.button.Send(sel("setTitle:"), str(vm.TrayBadgeText))
	}
}

func (h *desktopHost) syncContextMenu(vm trayViewModel) {
	pauseTitle := "暂停 AI 操作"
	if vm.GateTile.NextOp == "allow" {
		pauseTitle = "重新允许 AI 操作"
	} else if vm.GateTile.NextOp == "resume" {
		pauseTitle = "恢复 AI 操作"
	}
	if h.pauseMenuItem != 0 {
		h.pauseMenuItem.Send(sel("setTitle:"), str(pauseTitle))
	}
	if h.publicMCPMenuItem != 0 {
		h.publicMCPMenuItem.Send(sel("setHidden:"), vm.PublicMCPURL == "")
	}
}

func (h *desktopHost) reloadDaemonAsync() {
	if h.panel != 0 {
		h.panel.Send(sel("performClose:"), objc.ID(0))
	}
	go func() {
		exe, err := preferredServiceExecutable()
		if err != nil || exe == "" {
			return
		}
		cmd := exec.Command(exe, "reload")
		cmd.Env = append(os.Environ(), "MAGTERM_HOME="+engine.DefaultDir())
		_ = cmd.Run()
	}()
}
