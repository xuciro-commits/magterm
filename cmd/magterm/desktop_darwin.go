//go:build darwin

package main

import (
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"strconv"
	"strings"
	"structs"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/ebitengine/purego"
	"github.com/ebitengine/purego/objc"
	"magterm/internal/engine"
	"magterm/internal/gateway"
)

func init() { runtime.LockOSThread() }

type nativePoint struct {
	_    structs.HostLayout
	X, Y float64
}
type nativeSize struct {
	_    structs.HostLayout
	W, H float64
}
type nativeRect struct {
	_      structs.HostLayout
	Origin nativePoint
	Size   nativeSize
}

func rect(x, y, w, h float64) nativeRect {
	return nativeRect{Origin: nativePoint{X: x, Y: y}, Size: nativeSize{W: w, H: h}}
}
func sel(s string) objc.SEL { return objc.RegisterName(s) }
func cls(s string) objc.ID  { return objc.ID(objc.GetClass(s)) }
func str(s string) objc.ID  { return cls("NSString").Send(sel("stringWithUTF8String:"), s) }

type desktopHost struct {
	app, target, item, button, menu, panel, titleLabel, label, window, web objc.ID
	gateLabel, pauseBtn, stopBtn, pauseMenuItem                            objc.ID
	dragViewClass                                                          objc.Class
	dragViews                                                              []objc.ID
	container                                                              objc.ID
	windowOnly                                                             bool
	hiddenSeq                                                              atomic.Uint64
	hiddenTimer                                                            *time.Timer
}

// The desktop shell only trusts a loopback gateway with its local admin token.
func desktopBase() string {
	base, err := parseBase()
	if err != nil {
		return defaultURL
	}
	u, err := url.Parse(base)
	if err != nil {
		return defaultURL
	}
	ip := net.ParseIP(u.Hostname())
	if u.Hostname() != "localhost" && (ip == nil || !ip.IsLoopback()) {
		return defaultURL
	}
	return base
}
func localDashboardURL() string {
	u := desktopBase()
	if b, e := os.ReadFile(filepath.Join(engine.DefaultDir(), "admin.token")); e == nil {
		if token := strings.TrimSpace(string(b)); token != "" {
			u += "/#token=" + url.PathEscape(token)
		}
	}
	return u
}
func controlLocalHumanGate(op string) {
	home := engine.DefaultDir()
	b, err := os.ReadFile(filepath.Join(home, "admin.token"))
	if err == nil {
		tok := strings.TrimSpace(string(b))
		if tok != "" {
			req, rErr := http.NewRequest(http.MethodPost, desktopBase()+"/api/v1/human-gate", strings.NewReader(`{"op":"`+op+`"}`))
			if rErr == nil {
				req.Header.Set("Authorization", "Bearer "+tok)
				req.Header.Set("Content-Type", "application/json")
				c := http.Client{Timeout: 1500 * time.Millisecond}
				if resp, dErr := c.Do(req); dErr == nil {
					resp.Body.Close()
					if resp.StatusCode == http.StatusOK {
						return
					}
				}
			}
		}
	}
	cur := gateway.LoadGateStatusFromDir(home)
	switch op {
	case "pause":
		if !cur.Stopped {
			_ = gateway.SaveGateStatusToDir(home, gateway.HumanGateStatus{Paused: true})
		}
	case "resume":
		if !cur.Stopped {
			_ = gateway.SaveGateStatusToDir(home, gateway.HumanGateStatus{})
		}
	case "stop":
		_ = gateway.SaveGateStatusToDir(home, gateway.HumanGateStatus{Stopped: true})
	case "allow":
		_ = gateway.SaveGateStatusToDir(home, gateway.HumanGateStatus{})
	}
}

func pendingHumanAsksCount() int {
	b, err := os.ReadFile(filepath.Join(engine.DefaultDir(), "admin.token"))
	if err != nil {
		return 0
	}
	tok := strings.TrimSpace(string(b))
	if tok == "" {
		return 0
	}
	req, err := http.NewRequest(http.MethodGet, desktopBase()+"/api/v1/human-asks", nil)
	if err != nil {
		return 0
	}
	req.Header.Set("Authorization", "Bearer "+tok)
	c := http.Client{Timeout: 600 * time.Millisecond}
	resp, err := c.Do(req)
	if err != nil {
		return 0
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return 0
	}
	var payload struct {
		Asks []any `json:"asks"`
	}
	if json.NewDecoder(resp.Body).Decode(&payload) != nil {
		return 0
	}
	return len(payload.Asks)
}

func daemonHealth() (bool, string) {
	c := http.Client{Timeout: 450 * time.Millisecond}
	r, e := c.Get(desktopBase() + "/healthz")
	if e != nil {
		return false, ""
	}
	defer r.Body.Close()
	if r.StatusCode != http.StatusOK {
		return false, ""
	}
	var h struct {
		Version string `json:"version"`
	}
	_ = json.NewDecoder(r.Body).Decode(&h)
	return true, strings.TrimSpace(h.Version)
}
func daemonReady() bool {
	ok, _ := daemonHealth()
	return ok
}
func activeWorkersCount() int {
	b, err := os.ReadFile(filepath.Join(engine.DefaultDir(), "admin.token"))
	if err != nil {
		return 0
	}
	tok := strings.TrimSpace(string(b))
	if tok == "" {
		return 0
	}
	req, err := http.NewRequest(http.MethodGet, desktopBase()+"/api/v1/collab/board?limit=1", nil)
	if err != nil {
		return 0
	}
	req.Header.Set("Authorization", "Bearer "+tok)
	c := http.Client{Timeout: 500 * time.Millisecond}
	resp, err := c.Do(req)
	if err != nil {
		return 0
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return 0
	}
	var snap struct {
		Workers []struct {
			State string `json:"state"`
		} `json:"workers"`
	}
	if json.NewDecoder(resp.Body).Decode(&snap) != nil {
		return 0
	}
	n := 0
	for _, w := range snap.Workers {
		if w.State != "offline" {
			n++
		}
	}
	return n
}
func ensureDesktopDaemon() {
	if daemonReady() || desktopBase() != defaultURL {
		return
	}
	if exec.Command("launchctl", "kickstart", domain()+"/"+label).Run() == nil {
		return
	}
	// A directly opened bundle can start its own daemon if no LaunchAgent is installed.
	exe, e := os.Executable()
	if e != nil {
		return
	}
	home := engine.DefaultDir()
	if os.MkdirAll(home, 0700) != nil {
		return
	}
	f, e := os.OpenFile(filepath.Join(home, "service.log"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600)
	if e != nil {
		return
	}
	defer f.Close()
	cmd := exec.Command(exe, "serve")
	cmd.Stdout = f
	cmd.Stderr = f
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if cmd.Start() == nil {
		go func() { _ = cmd.Wait() }()
	}
}

// A separate short-lived renderer process is the resource boundary. The tray
// never loads WebKit, and quitting the renderer releases its XPC processes.
func desktopLaunch(args []string) error {
	if len(args) > 1 || (len(args) == 1 && args[0] != "--tray" && args[0] != "--window") {
		return fmt.Errorf("desktop [--tray|--window]")
	}
	windowOnly := len(args) == 1 && args[0] == "--window"
	if windowOnly {
		debug.SetGCPercent(50)
		debug.SetMemoryLimit(16 << 20)
	} else {
		debug.SetGCPercent(30)
		debug.SetMemoryLimit(8 << 20)
	}
	if err := os.MkdirAll(engine.DefaultDir(), 0700); err != nil {
		return err
	}
	lockName := "desktop.lock"
	if windowOnly {
		lockName = "desktop-window.lock"
	}
	lock, err := os.OpenFile(filepath.Join(engine.DefaultDir(), lockName), os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return err
	}
	defer lock.Close()
	if err = syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		if !windowOnly && len(args) == 0 {
			return launchDesktopWindow()
		}
		return nil
	}
	defer syscall.Flock(int(lock.Fd()), syscall.LOCK_UN)
	_ = lock.Truncate(0)
	_, _ = lock.Seek(0, 0)
	_, _ = fmt.Fprint(lock, os.Getpid())
	frameworks := []string{"/System/Library/Frameworks/AppKit.framework/AppKit"}
	if windowOnly {
		frameworks = append(frameworks, "/System/Library/Frameworks/WebKit.framework/WebKit")
	}
	for _, p := range frameworks {
		if _, err := purego.Dlopen(p, purego.RTLD_GLOBAL|purego.RTLD_LAZY); err != nil {
			return err
		}
	}
	go ensureDesktopDaemon()
	pool := cls("NSAutoreleasePool").Send(sel("new"))
	defer pool.Send(sel("drain"))
	h := &desktopHost{app: cls("NSApplication").Send(sel("sharedApplication")), windowOnly: windowOnly}
	h.app.Send(sel("setActivationPolicy:"), 1) // accessory: no Dock icon
	dragViewClass, err := objc.RegisterClass("MagtermDragView", objc.GetClass("NSView"), nil, nil, []objc.MethodDef{
		{Cmd: sel("acceptsFirstMouse:"), Fn: func(_ objc.ID, _ objc.SEL, _ objc.ID) bool { return true }},
		{Cmd: sel("mouseDown:"), Fn: func(view objc.ID, _ objc.SEL, event objc.ID) {
			window := view.Send(sel("window"))
			if window != 0 && window.Send(sel("isMovable")) != 0 && uint64(window.Send(sel("styleMask")))&(1<<14) == 0 {
				window.Send(sel("performWindowDragWithEvent:"), event)
			}
		}},
	})
	if err != nil {
		return err
	}
	h.dragViewClass = dragViewClass
	methods := []objc.MethodDef{
		{Cmd: sel("userContentController:didReceiveScriptMessage:"), Fn: func(_ objc.ID, _ objc.SEL, _ objc.ID, message objc.ID) {
			if message.Send(sel("webView")) != h.web || message.Send(sel("frameInfo")).Send(sel("isMainFrame")) == 0 {
				return
			}
			name := message.Send(sel("name"))
			if name.Send(sel("isEqualToString:"), str("magtermOpenBrowser")) != 0 {
				h.openBrowser()
				return
			}
			h.setDragRegions(message)
		}},
		{Cmd: sel("windowWillClose:"), Fn: func(_ objc.ID, _ objc.SEL, _ objc.ID) {
			if h.windowOnly {
				h.app.Send(sel("terminate:"), objc.ID(0))
				return
			}
		}},
		{Cmd: sel("windowDidMiniaturize:"), Fn: func(_ objc.ID, _ objc.SEL, _ objc.ID) { h.scheduleIdleReclaim() }},
		{Cmd: sel("windowDidDeminiaturize:"), Fn: func(_ objc.ID, _ objc.SEL, _ objc.ID) { h.cancelIdleReclaim() }},
		{Cmd: sel("applicationDidHide:"), Fn: func(_ objc.ID, _ objc.SEL, _ objc.ID) { h.scheduleIdleReclaim() }},
		{Cmd: sel("applicationDidUnhide:"), Fn: func(_ objc.ID, _ objc.SEL, _ objc.ID) { h.cancelIdleReclaim() }},
		{Cmd: sel("applicationShouldTerminateAfterLastWindowClosed:"), Fn: func(_ objc.ID, _ objc.SEL, _ objc.ID) bool { return h.windowOnly }},
		{Cmd: sel("applicationShouldHandleReopen:hasVisibleWindows:"), Fn: func(_ objc.ID, _ objc.SEL, _ objc.ID, _ bool) bool { h.openWindow(); return true }},
		{Cmd: sel("trayClicked:"), Fn: func(_ objc.ID, _ objc.SEL, _ objc.ID) { h.trayClicked() }},
		{Cmd: sel("openDashboard:"), Fn: func(_ objc.ID, _ objc.SEL, _ objc.ID) { h.openWindow() }},
		{Cmd: sel("openBrowser:"), Fn: func(_ objc.ID, _ objc.SEL, _ objc.ID) {
			h.openBrowser()
		}},
		{Cmd: sel("togglePauseAgents:"), Fn: func(_ objc.ID, _ objc.SEL, _ objc.ID) {
			st := gateway.LoadGateStatusFromDir(engine.DefaultDir())
			op := "pause"
			if st.Stopped {
				op = "allow"
			} else if st.Paused {
				op = "resume"
			}
			controlLocalHumanGate(op)
			h.refresh()
		}},
		{Cmd: sel("stopAgents:"), Fn: func(_ objc.ID, _ objc.SEL, _ objc.ID) {
			controlLocalHumanGate("stop")
			h.refresh()
		}},
		{Cmd: sel("refreshStatus:"), Fn: func(_ objc.ID, _ objc.SEL, _ objc.ID) { h.refresh() }},
		{Cmd: sel("quitDesktop:"), Fn: func(_ objc.ID, _ objc.SEL, _ objc.ID) { h.app.Send(sel("terminate:"), objc.ID(0)) }},
	}
	c, err := objc.RegisterClass("MagtermNativeTarget", objc.GetClass("NSObject"), nil, nil, methods)
	if err != nil {
		return err
	}
	h.target = objc.ID(c).Send(sel("new"))
	h.app.Send(sel("setDelegate:"), h.target)
	h.installMainMenu()
	if windowOnly {
		bundle := cls("NSBundle").Send(sel("mainBundle"))
		iconPath := bundle.Send(sel("pathForResource:ofType:"), str("AppIcon"), str("icns"))
		if iconPath != 0 {
			icon := cls("NSImage").Send(sel("alloc")).Send(sel("initWithContentsOfFile:"), iconPath)
			if icon != 0 {
				h.app.Send(sel("setApplicationIconImage:"), icon)
				icon.Send(sel("release"))
			}
		}
	}
	if windowOnly {
		h.app.Send(sel("finishLaunching"))
		h.openWindow()
		h.app.Send(sel("run"))
		runtime.KeepAlive(h)
		return nil
	}
	h.menu = cls("NSMenu").Send(sel("new"))
	h.addMenu("打开 Magterm", "openDashboard:")
	h.addMenu("在浏览器中打开", "openBrowser:")
	h.menu.Send(sel("addItem:"), cls("NSMenuItem").Send(sel("separatorItem")))
	h.pauseMenuItem = cls("NSMenuItem").Send(sel("alloc")).Send(sel("initWithTitle:action:keyEquivalent:"), str("暂停 AI 操作"), sel("togglePauseAgents:"), str(""))
	h.pauseMenuItem.Send(sel("setTarget:"), h.target)
	h.menu.Send(sel("addItem:"), h.pauseMenuItem)
	h.addMenu("停止所有正在运行的任务", "stopAgents:")
	h.menu.Send(sel("addItem:"), cls("NSMenuItem").Send(sel("separatorItem")))
	h.addMenu("刷新连接状态", "refreshStatus:")
	h.menu.Send(sel("addItem:"), cls("NSMenuItem").Send(sel("separatorItem")))
	h.addMenu("关闭主窗口（后台保持运行）", "quitDesktop:")
	bar := cls("NSStatusBar").Send(sel("systemStatusBar"))
	h.item = bar.Send(sel("statusItemWithLength:"), float64(-1))
	h.item.Send(sel("retain"))
	h.button = h.item.Send(sel("button"))
	img := cls("NSImage").Send(sel("imageNamed:"), str("TrayBird"))
	if img == 0 {
		img = cls("NSImage").Send(sel("imageWithSystemSymbolName:accessibilityDescription:"), str("bird.fill"), str("Magterm"))
	}
	if img != 0 {
		img.Send(sel("setTemplate:"), true)
		img.Send(sel("setSize:"), nativeSize{W: 19, H: 19})
		h.button.Send(sel("setImage:"), img)
	} else {
		h.button.Send(sel("setTitle:"), str("MT"))
	}
	h.button.Send(sel("setToolTip:"), str("Magterm · 个人 AI 助手管家"))
	h.button.Send(sel("setTarget:"), h.target)
	h.button.Send(sel("setAction:"), sel("trayClicked:"))
	h.button.Send(sel("sendActionOn:"), uint64((1<<2)|(1<<4)))
	h.app.Send(sel("finishLaunching"))
	if len(args) == 0 {
		h.openWindow()
	}
	h.app.Send(sel("run"))
	runtime.KeepAlive(h)
	return nil
}

// Route standard edit actions through AppKit's responder chain to WKWebView.
func (h *desktopHost) installMainMenu() {
	main := cls("NSMenu").Send(sel("new"))
	add := func(menu objc.ID, title, action, key string, modifiers uint64) {
		item := cls("NSMenuItem").Send(sel("alloc")).Send(sel("initWithTitle:action:keyEquivalent:"), str(title), sel(action), str(key))
		item.Send(sel("setKeyEquivalentModifierMask:"), modifiers)
		menu.Send(sel("addItem:"), item)
		item.Send(sel("release"))
	}
	submenu := func(title string) objc.ID {
		item := cls("NSMenuItem").Send(sel("new"))
		item.Send(sel("setTitle:"), str(title))
		menu := cls("NSMenu").Send(sel("alloc")).Send(sel("initWithTitle:"), str(title))
		item.Send(sel("setSubmenu:"), menu)
		main.Send(sel("addItem:"), item)
		item.Send(sel("release"))
		menu.Send(sel("release"))
		return menu
	}
	const command = uint64(1 << 20)
	const shift = uint64(1 << 17)
	appMenu := submenu("Magterm")
	add(appMenu, "退出 Magterm", "terminate:", "q", command)
	edit := submenu("编辑")
	add(edit, "撤销", "undo:", "z", command)
	add(edit, "重做", "redo:", "z", command|shift)
	edit.Send(sel("addItem:"), cls("NSMenuItem").Send(sel("separatorItem")))
	add(edit, "剪切", "cut:", "x", command)
	add(edit, "复制", "copy:", "c", command)
	add(edit, "粘贴", "paste:", "v", command)
	add(edit, "全选", "selectAll:", "a", command)
	wm := submenu("窗口")
	add(wm, "关闭窗口", "performClose:", "w", command)
	add(wm, "最小化", "performMiniaturize:", "m", command)
	h.app.Send(sel("setMainMenu:"), main)
	main.Send(sel("release"))
}

func (h *desktopHost) addMenu(title, action string) {
	m := cls("NSMenuItem").Send(sel("alloc")).Send(sel("initWithTitle:action:keyEquivalent:"), str(title), sel(action), str(""))
	m.Send(sel("setTarget:"), h.target)
	h.menu.Send(sel("addItem:"), m)
	m.Send(sel("release"))
}
func (h *desktopHost) trayClicked() {
	pool := cls("NSAutoreleasePool").Send(sel("new"))
	defer pool.Send(sel("drain"))
	ev := h.app.Send(sel("currentEvent"))
	if ev != 0 && uint64(ev.Send(sel("type"))) == 4 {
		if h.panel != 0 {
			h.panel.Send(sel("performClose:"), objc.ID(0))
		}
		h.refresh()
		h.item.Send(sel("setMenu:"), h.menu)
		h.button.Send(sel("performClick:"), objc.ID(0))
		h.item.Send(sel("setMenu:"), objc.ID(0))
		return
	}
	if h.panel == 0 {
		h.createPanel()
	}
	if h.panel.Send(sel("isShown")) != 0 {
		h.panel.Send(sel("performClose:"), objc.ID(0))
		return
	}
	h.refresh()
	bounds := objc.Send[nativeRect](h.button, sel("bounds"))
	h.panel.Send(sel("showRelativeToRect:ofView:preferredEdge:"), bounds, h.button, uint64(1))
}
func (h *desktopHost) refresh() {
	pool := cls("NSAutoreleasePool").Send(sel("new"))
	defer pool.Send(sel("drain"))
	st := gateway.LoadGateStatusFromDir(engine.DefaultDir())
	pauseTitle := "暂停 AI 操作"
	btnTitle := "暂停 AI 操作"
	gateText := "✓  允许 AI 操作（你动键鼠时自动避让）"
	if st.Stopped {
		pauseTitle = "重新允许 AI 操作"
		btnTitle = "重新允许 AI 操作"
		gateText = "⛔  已停用全部 AI（需手动重新开启）"
	} else if st.Paused {
		pauseTitle = "恢复 AI 操作"
		btnTitle = "恢复 AI 操作"
		gateText = "⏸  已暂停 AI 操作"
	}
	if h.pauseMenuItem != 0 {
		h.pauseMenuItem.Send(sel("setTitle:"), str(pauseTitle))
	}
	if h.pauseBtn != 0 {
		h.pauseBtn.Send(sel("setTitle:"), str(btnTitle))
	}
	if h.gateLabel != 0 {
		h.gateLabel.Send(sel("setStringValue:"), str(gateText))
	}
	ready, daemonVer := daemonHealth()
	if h.titleLabel != 0 {
		v := daemonVer
		if v == "" {
			v = engine.Version
		}
		h.titleLabel.Send(sel("setStringValue:"), str("Magterm v"+v+" · 个人 AI 助手管家"))
	}
	if h.label == 0 {
		return
	}
	text := "●  后台服务未启动"
	if ready {
		wCnt := activeWorkersCount()
		if n := pendingHumanAsksCount(); n > 0 {
			text = fmt.Sprintf("🔔  有 %d 件事正在等你确认（点击打开）", n)
		} else if wCnt > 0 {
			text = fmt.Sprintf("●  本机服务运行正常 · %d 个 AI 会话在岗", wCnt)
		} else {
			text = "●  本机服务运行正常"
		}
	}
	h.label.Send(sel("setStringValue:"), str(text))
}
func (h *desktopHost) createPanel() {
	h.panel = cls("NSPopover").Send(sel("new"))
	h.panel.Send(sel("setBehavior:"), uint64(1)) // transient
	h.panel.Send(sel("setContentSize:"), nativeSize{W: 340, H: 232})
	vc := cls("NSViewController").Send(sel("new"))
	view := cls("NSView").Send(sel("alloc")).Send(sel("initWithFrame:"), rect(0, 0, 340, 232))
	h.titleLabel = cls("NSTextField").Send(sel("labelWithString:"), str("Magterm v"+engine.Version+" · 个人 AI 助手管家"))
	h.titleLabel.Send(sel("setFrame:"), rect(20, 188, 300, 24))
	h.titleLabel.Send(sel("setFont:"), cls("NSFont").Send(sel("boldSystemFontOfSize:"), float64(15)))
	view.Send(sel("addSubview:"), h.titleLabel)
	h.label = cls("NSTextField").Send(sel("labelWithString:"), str("正在检查…"))
	h.label.Send(sel("setFrame:"), rect(20, 156, 300, 22))
	view.Send(sel("addSubview:"), h.label)
	h.gateLabel = cls("NSTextField").Send(sel("labelWithString:"), str("✓  允许 AI 操作"))
	h.gateLabel.Send(sel("setFrame:"), rect(20, 128, 300, 22))
	view.Send(sel("addSubview:"), h.gateLabel)
	h.pauseBtn = cls("NSButton").Send(sel("buttonWithTitle:target:action:"), str("暂停 AI 操作"), h.target, sel("togglePauseAgents:"))
	h.pauseBtn.Send(sel("setFrame:"), rect(17, 74, 153, 32))
	view.Send(sel("addSubview:"), h.pauseBtn)
	h.stopBtn = cls("NSButton").Send(sel("buttonWithTitle:target:action:"), str("停止所有任务"), h.target, sel("stopAgents:"))
	h.stopBtn.Send(sel("setFrame:"), rect(180, 74, 143, 32))
	view.Send(sel("addSubview:"), h.stopBtn)
	open := cls("NSButton").Send(sel("buttonWithTitle:target:action:"), str("打开主界面"), h.target, sel("openDashboard:"))
	open.Send(sel("setFrame:"), rect(17, 24, 153, 34))
	view.Send(sel("addSubview:"), open)
	refresh := cls("NSButton").Send(sel("buttonWithTitle:target:action:"), str("刷新状态"), h.target, sel("refreshStatus:"))
	refresh.Send(sel("setFrame:"), rect(180, 24, 143, 34))
	view.Send(sel("addSubview:"), refresh)
	vc.Send(sel("setView:"), view)
	h.panel.Send(sel("setContentViewController:"), vc)
	view.Send(sel("release"))
	vc.Send(sel("release"))
}
func (h *desktopHost) openWindow() {
	if !h.windowOnly {
		if h.panel != 0 {
			h.panel.Send(sel("performClose:"), objc.ID(0))
		}
		// If already running, activate the existing renderer instead of spawning duplicates.
		if pid := desktopWindowPID(); pid > 0 {
			if os.Getenv("MAGTERM_DESKTOP_BACKGROUND") != "1" {
				app := cls("NSRunningApplication").Send(sel("runningApplicationWithProcessIdentifier:"), int32(pid))
				if app != 0 {
					app.Send(sel("activateWithOptions:"), uint64(1))
				}
			}
			return
		}
		_ = launchDesktopWindow()
		return
	}
	if h.panel != 0 {
		h.panel.Send(sel("performClose:"), objc.ID(0))
	}
	if h.window == 0 {
		h.window = cls("NSWindow").Send(sel("alloc")).Send(sel("initWithContentRect:styleMask:backing:defer:"), rect(0, 0, 1160, 760), uint64(15|(1<<15)), uint64(2), false)
		h.window.Send(sel("setReleasedWhenClosed:"), false)
		h.window.Send(sel("setDelegate:"), h.target)
		h.window.Send(sel("setTitle:"), str("Magterm"))
		h.window.Send(sel("setTitleVisibility:"), uint64(1))
		h.window.Send(sel("setTitlebarAppearsTransparent:"), true)
		h.window.Send(sel("setMovableByWindowBackground:"), false)
		// Keep AppKit's traffic lights and use a full-size content view.
		// A transparent toolbar gives the standard inset titlebar height.
		toolbar := cls("NSToolbar").Send(sel("alloc")).Send(sel("initWithIdentifier:"), str("magterm.titlebar"))
		toolbar.Send(sel("setShowsBaselineSeparator:"), false)
		h.window.Send(sel("setToolbar:"), toolbar)
		h.window.Send(sel("setToolbarStyle:"), uint64(3))
		h.window.Send(sel("setTitlebarSeparatorStyle:"), uint64(1))
		toolbar.Send(sel("release"))
		h.window.Send(sel("setMinSize:"), nativeSize{W: 760, H: 520})
		configuration := cls("WKWebViewConfiguration").Send(sel("new"))
		configuration.Send(sel("setApplicationNameForUserAgent:"), str("MagtermDesktop/1"))
		configuration.Send(sel("setWebsiteDataStore:"), cls("WKWebsiteDataStore").Send(sel("nonPersistentDataStore")))
		script := cls("WKUserScript").Send(sel("alloc")).Send(sel("initWithSource:injectionTime:forMainFrameOnly:"), str(gateway.DesktopChromeScript()), uint64(1), true)
		controller := configuration.Send(sel("userContentController"))
		controller.Send(sel("addScriptMessageHandler:name:"), h.target, str("magtermDragRegions"))
		controller.Send(sel("addScriptMessageHandler:name:"), h.target, str("magtermOpenBrowser"))
		controller.Send(sel("addUserScript:"), script)
		script.Send(sel("release"))
		h.web = cls("WKWebView").Send(sel("alloc")).Send(sel("initWithFrame:configuration:"), rect(0, 0, 1160, 760), configuration)
		configuration.Send(sel("release"))
		h.container = cls("NSView").Send(sel("alloc")).Send(sel("initWithFrame:"), rect(0, 0, 1160, 760))
		h.web.Send(sel("setAutoresizingMask:"), uint64(18))
		h.container.Send(sel("addSubview:"), h.web)
		h.window.Send(sel("setContentView:"), h.container)
		h.window.Send(sel("center"))
	}
	// Reload if opening after a previous daemon outage; existing window otherwise keeps UI state.
	loaded := h.web.Send(sel("URL")) != 0 && daemonReady()
	if !loaded {
		u := cls("NSURL").Send(sel("URLWithString:"), str(localDashboardURL()))
		req := cls("NSURLRequest").Send(sel("requestWithURL:"), u)
		h.web.Send(sel("loadRequest:"), req)
	}
	h.app.Send(sel("setActivationPolicy:"), 0)
	if os.Getenv("MAGTERM_DESKTOP_BACKGROUND") == "1" {
		// One-shot developer/automation launch: do not front the window.
		_ = os.Unsetenv("MAGTERM_DESKTOP_BACKGROUND")
		h.window.Send(sel("orderBack:"), objc.ID(0))
		return
	}
	h.app.Send(sel("activateIgnoringOtherApps:"), true)
	h.window.Send(sel("makeKeyAndOrderFront:"), objc.ID(0))
	// Existing WebViews keep their state when reopened. Ask the console to
	// check releases once on explicit reopen, not on a timer or every focus.
	if loaded {
		h.web.Send(sel("evaluateJavaScript:completionHandler:"), str("document.dispatchEvent(new Event('magterm:console-open'))"), objc.ID(0))
	}
}

// A locked PID file identifies a live tray or renderer without probing unrelated apps.
func lockedDesktopPID(lockFile string) int {
	f, err := os.OpenFile(filepath.Join(engine.DefaultDir(), lockFile), os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return 0
	}
	defer f.Close()
	if syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB) == nil {
		_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
		return 0
	}
	b, err := os.ReadFile(f.Name())
	if err != nil {
		return 0
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(b)))
	if err != nil || pid <= 0 {
		return 0
	}
	return pid
}
func desktopTrayPID() int   { return lockedDesktopPID("desktop.lock") }
func desktopWindowPID() int { return lockedDesktopPID("desktop-window.lock") }
func launchDesktopWindow() error {
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	if strings.Contains(exe, ".app.bak/") {
		if st, sErr := os.Stat(macAppExecutable); sErr == nil && !st.IsDir() {
			exe = macAppExecutable
		}
	}
	if desktopWindowPID() > 0 {
		return nil
	}
	background := os.Getenv("MAGTERM_DESKTOP_BACKGROUND") == "1"
	_ = os.Unsetenv("MAGTERM_DESKTOP_BACKGROUND")
	if i := strings.Index(exe, ".app/Contents/MacOS/"); i >= 0 {
		args := []string{"-n", "-a", exe[:i+4], "--env", "MAGTERM_HOME=" + engine.DefaultDir(), "--env", "MAGTERM_URL=" + desktopBase()}
		if background {
			args = append(args, "-g", "--env", "MAGTERM_DESKTOP_BACKGROUND=1")
		}
		args = append(args, "--args", "desktop", "--window")
		return exec.Command("/usr/bin/open", args...).Run()
	}
	cmd := exec.Command(exe, "desktop", "--window")
	cmd.Env = os.Environ()
	if background {
		cmd.Env = append(cmd.Env, "MAGTERM_DESKTOP_BACKGROUND=1")
	}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := cmd.Start(); err != nil {
		return err
	}
	go func() { _ = cmd.Wait() }()
	return nil
}

func (h *desktopHost) openBrowser() {
	go func() {
		exe, err := os.Executable()
		if err != nil {
			return
		}
		cmd := exec.Command(exe, "dashboard")
		cmd.Env = append(os.Environ(), "MAGTERM_URL="+desktopBase())
		_ = cmd.Run()
	}()
}

// The webview reports geometry only. The actual drag starts synchronously from
// a real AppKit mouse-down; buttons, links and editable content remain WebKit's.
func (h *desktopHost) setDragRegions(message objc.ID) {
	pool := cls("NSAutoreleasePool").Send(sel("new"))
	defer pool.Send(sel("drain"))
	if message.Send(sel("webView")) != h.web {
		return
	}
	if message.Send(sel("frameInfo")).Send(sel("isMainFrame")) == 0 {
		return
	}
	body := message.Send(sel("body"))
	if body == 0 || body.Send(sel("isKindOfClass:"), cls("NSArray")) == 0 {
		return
	}
	count := int(body.Send(sel("count")))
	if count > 4 {
		return
	}
	regions := make([]nativeRect, 0, count)
	for i := 0; i < count; i++ {
		item := body.Send(sel("objectAtIndex:"), uint64(i))
		if item.Send(sel("isKindOfClass:"), cls("NSArray")) == 0 || item.Send(sel("count")) != 4 {
			continue
		}
		var v [4]float64
		valid := true
		for j := range v {
			n := item.Send(sel("objectAtIndex:"), uint64(j))
			if n.Send(sel("isKindOfClass:"), cls("NSNumber")) == 0 {
				valid = false
				break
			}
			v[j] = objc.Send[float64](n, sel("doubleValue"))
		}
		if valid && v[0] >= 0 && v[1] >= 0 && v[2] > 0 && v[3] > 0 && v[1]+v[3] <= 52 && v[0]+v[2] < 10000 {
			regions = append(regions, rect(v[0], v[1], v[2], v[3]))
		}
	}
	for _, view := range h.dragViews {
		view.Send(sel("removeFromSuperview"))
		view.Send(sel("release"))
	}
	h.dragViews = nil
	if h.container == 0 {
		return
	}
	bounds := objc.Send[nativeRect](h.container, sel("bounds"))
	for _, r := range regions {
		if r.Origin.X+r.Size.W > bounds.Size.W+1 || r.Origin.Y+r.Size.H > bounds.Size.H {
			continue
		}
		if h.container.Send(sel("isFlipped")) == 0 {
			r.Origin.Y = bounds.Size.H - r.Origin.Y - r.Size.H
		}
		view := objc.ID(h.dragViewClass).Send(sel("alloc")).Send(sel("initWithFrame:"), r)
		view.Send(sel("setAutoresizingMask:"), uint64(8))
		h.container.Send(sel("addSubview:positioned:relativeTo:"), view, int64(1), h.web)
		h.dragViews = append(h.dragViews, view)
	}
}

func (h *desktopHost) scheduleIdleReclaim() {
	if !h.windowOnly {
		return
	}
	seq := h.hiddenSeq.Add(1)
	if h.hiddenTimer != nil {
		h.hiddenTimer.Stop()
	}
	h.hiddenTimer = time.AfterFunc(2*time.Minute, func() {
		if h.hiddenSeq.Load() == seq {
			os.Exit(0)
		}
	})
}

func (h *desktopHost) cancelIdleReclaim() {
	h.hiddenSeq.Add(1)
	if h.hiddenTimer != nil {
		h.hiddenTimer.Stop()
		h.hiddenTimer = nil
	}
}
