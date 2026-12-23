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
	"sync"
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
	app, target, item, button, menu, panel, window, web objc.ID
	popoverRoot, pauseMenuItem, publicMCPMenuItem       objc.ID
	dragViewClass, flippedViewClass, hitOverlayClass    objc.Class
	dragViews                                           []objc.ID
	container                                           objc.ID
	cards                                               map[objc.ID]*trayCardBinding
	lastVMFingerprint                                   string
	hasStatusIcon                                       bool
	windowOnly                                          bool
	hiddenSeq                                           atomic.Uint64
	hiddenTimer                                         *time.Timer

	snapMu          sync.Mutex
	latestSnap      traySnapshot
	hasSnap         bool
	copiedUntil     time.Time
	refreshInFlight atomic.Bool
	pollStop        chan struct{}
}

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

func ensureDesktopDaemon() {
	if daemonReady() || desktopBase() != defaultURL {
		return
	}
	if exec.Command("launchctl", "kickstart", domain()+"/"+label).Run() == nil {
		return
	}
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
		debug.SetMemoryLimit(12 << 20)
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
	h := &desktopHost{
		app:        cls("NSApplication").Send(sel("sharedApplication")),
		windowOnly: windowOnly,
		cards:      map[objc.ID]*trayCardBinding{},
	}
	h.app.Send(sel("setActivationPolicy:"), 1)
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
	if !windowOnly {
		if err := registerTrayViewClasses(h); err != nil {
			return err
		}
	}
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
		{Cmd: sel("applicationDidBecomeActive:"), Fn: func(_ objc.ID, _ objc.SEL, _ objc.ID) {
			if h.windowOnly {
				h.applyPendingDesktopNavOnMain()
			}
		}},
		{Cmd: sel("applicationShouldTerminateAfterLastWindowClosed:"), Fn: func(_ objc.ID, _ objc.SEL, _ objc.ID) bool { return h.windowOnly }},
		{Cmd: sel("applicationShouldHandleReopen:hasVisibleWindows:"), Fn: func(_ objc.ID, _ objc.SEL, _ objc.ID, _ bool) bool { h.openWindow(); return true }},
		{Cmd: sel("popoverDidClose:"), Fn: func(_ objc.ID, _ objc.SEL, _ objc.ID) { h.stopPopoverPolling() }},
		{Cmd: sel("applyPendingTraySnapshot:"), Fn: func(_ objc.ID, _ objc.SEL, _ objc.ID) { h.applyLatestSnapshotOnMain() }},
		{Cmd: sel("trayClicked:"), Fn: func(_ objc.ID, _ objc.SEL, _ objc.ID) { h.trayClicked() }},
		{Cmd: sel("openDashboard:"), Fn: func(_ objc.ID, _ objc.SEL, _ objc.ID) { h.openWindowAt("", "") }},
		{Cmd: sel("openMobileQR:"), Fn: func(_ objc.ID, _ objc.SEL, _ objc.ID) { h.openWindowAt("gateway", "") }},
		{Cmd: sel("openCollabBoard:"), Fn: func(_ objc.ID, _ objc.SEL, _ objc.ID) { h.openWindowAt("collab", "") }},
		{Cmd: sel("openBrowser:"), Fn: func(_ objc.ID, _ objc.SEL, _ objc.ID) { h.openBrowser() }},
		{Cmd: sel("copyLocalMCP:"), Fn: func(_ objc.ID, _ objc.SEL, _ objc.ID) {
			h.snapMu.Lock()
			snap := h.latestSnap
			h.snapMu.Unlock()
			vm := buildTrayViewModel(snap, time.Now(), time.Time{})
			h.copyMCPToPasteboard(vm.LocalMCPURL)
		}},
		{Cmd: sel("copyPublicMCP:"), Fn: func(_ objc.ID, _ objc.SEL, _ objc.ID) {
			h.snapMu.Lock()
			snap := h.latestSnap
			h.snapMu.Unlock()
			vm := buildTrayViewModel(snap, time.Now(), time.Time{})
			if vm.PublicMCPURL != "" {
				h.copyMCPToPasteboard(vm.PublicMCPURL)
			}
		}},
		{Cmd: sel("reloadGateway:"), Fn: func(_ objc.ID, _ objc.SEL, _ objc.ID) { h.reloadDaemonAsync() }},
		{Cmd: sel("togglePauseAgents:"), Fn: func(_ objc.ID, _ objc.SEL, _ objc.ID) {
			st := gateway.LoadGateStatusFromDir(engine.DefaultDir())
			op := "pause"
			if st.Stopped {
				op = "allow"
			} else if st.Paused {
				op = "resume"
			}
			go func() {
				controlLocalHumanGate(op)
				h.triggerAsyncRefresh()
			}()
		}},
		{Cmd: sel("stopAgents:"), Fn: func(_ objc.ID, _ objc.SEL, _ objc.ID) {
			go func() {
				controlLocalHumanGate("stop")
				h.triggerAsyncRefresh()
			}()
		}},
		{Cmd: sel("refreshStatus:"), Fn: func(_ objc.ID, _ objc.SEL, _ objc.ID) { h.triggerAsyncRefresh() }},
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
	h.addMenu("打开主控制台", "openDashboard:")
	h.addMenu("AI 协作看板", "openCollabBoard:")
	h.addMenu("手机 / iPad 扫码遥控…", "openMobileQR:")
	h.addMenu("在浏览器中打开", "openBrowser:")
	h.menu.Send(sel("addItem:"), cls("NSMenuItem").Send(sel("separatorItem")))
	h.pauseMenuItem = cls("NSMenuItem").Send(sel("alloc")).Send(sel("initWithTitle:action:keyEquivalent:"), str("暂停 AI 操作"), sel("togglePauseAgents:"), str(""))
	h.pauseMenuItem.Send(sel("setTarget:"), h.target)
	h.menu.Send(sel("addItem:"), h.pauseMenuItem)
	h.addMenu("紧急停止所有正在运行的任务", "stopAgents:")
	h.menu.Send(sel("addItem:"), cls("NSMenuItem").Send(sel("separatorItem")))
	h.addMenu("复制本机 MCP 接口地址", "copyLocalMCP:")
	h.publicMCPMenuItem = cls("NSMenuItem").Send(sel("alloc")).Send(sel("initWithTitle:action:keyEquivalent:"), str("复制公网中继 MCP 地址"), sel("copyPublicMCP:"), str(""))
	h.publicMCPMenuItem.Send(sel("setTarget:"), h.target)
	h.publicMCPMenuItem.Send(sel("setHidden:"), true)
	h.menu.Send(sel("addItem:"), h.publicMCPMenuItem)
	h.addMenu("重载后台网关服务", "reloadGateway:")
	h.menu.Send(sel("addItem:"), cls("NSMenuItem").Send(sel("separatorItem")))
	h.addMenu("退出状态栏图标（后台保持运行）", "quitDesktop:")

	bar := cls("NSStatusBar").Send(sel("systemStatusBar"))
	h.item = bar.Send(sel("statusItemWithLength:"), float64(-1))
	h.item.Send(sel("retain"))
	h.button = h.item.Send(sel("button"))
	img := cls("NSImage").Send(sel("imageNamed:"), str("TrayBird"))
	if img == 0 {
		img = cls("NSImage").Send(sel("imageWithSystemSymbolName:accessibilityDescription:"), str("bird.fill"), str("Magterm"))
	}
	if img != 0 {
		h.hasStatusIcon = true
		img.Send(sel("setTemplate:"), true)
		img.Send(sel("setSize:"), nativeSize{W: 19, H: 19})
		h.button.Send(sel("setImage:"), img)
		h.button.Send(sel("setImagePosition:"), uint64(2)) // NSImageLeft
	} else {
		h.button.Send(sel("setTitle:"), str("MT"))
	}
	h.button.Send(sel("setToolTip:"), str("Magterm · 个人 AI 助手管家"))
	h.button.Send(sel("setTarget:"), h.target)
	h.button.Send(sel("setAction:"), sel("trayClicked:"))
	h.button.Send(sel("sendActionOn:"), uint64((1<<2)|(1<<4)))
	h.app.Send(sel("finishLaunching"))
	h.triggerAsyncRefresh()
	if len(args) == 0 {
		h.openWindow()
	}
	h.app.Send(sel("run"))
	runtime.KeepAlive(h)
	return nil
}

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
		h.applyLatestSnapshotOnMain()
		h.item.Send(sel("setMenu:"), h.menu)
		h.button.Send(sel("performClick:"), objc.ID(0))
		h.item.Send(sel("setMenu:"), objc.ID(0))
		h.triggerAsyncRefresh()
		return
	}
	h.ensurePopoverCreated()
	if h.panel.Send(sel("isShown")) != 0 {
		h.panel.Send(sel("performClose:"), objc.ID(0))
		h.stopPopoverPolling()
		return
	}
	h.applyLatestSnapshotOnMain()
	bounds := objc.Send[nativeRect](h.button, sel("bounds"))
	h.panel.Send(sel("showRelativeToRect:ofView:preferredEdge:"), bounds, h.button, uint64(1))
	h.startPopoverPolling()
}

func (h *desktopHost) openWindowAt(panelName, viewName string) {
	if panelName != "" {
		_ = savePendingDesktopNav(engine.DefaultDir(), panelName, viewName, time.Now())
	}
	h.openWindow()
}

func (h *desktopHost) applyPendingDesktopNavOnMain() {
	if !h.windowOnly || h.web == 0 {
		return
	}
	intent, ok := consumePendingDesktopNav(engine.DefaultDir(), time.Now())
	if !ok {
		return
	}
	pBytes, _ := json.Marshal(intent.Panel)
	vBytes, _ := json.Marshal(intent.View)
	js := fmt.Sprintf("if(window.__magtermNavigate)window.__magtermNavigate(%s,%s);", string(pBytes), string(vBytes))
	h.web.Send(sel("evaluateJavaScript:completionHandler:"), str(js), objc.ID(0))
}

func (h *desktopHost) openWindow() {
	if !h.windowOnly {
		if h.panel != 0 {
			h.panel.Send(sel("performClose:"), objc.ID(0))
			h.stopPopoverPolling()
		}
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
	loaded := h.web.Send(sel("URL")) != 0 && daemonReady()
	if !loaded {
		targetURL := localDashboardURLWithNav(engine.DefaultDir(), time.Now())
		u := cls("NSURL").Send(sel("URLWithString:"), str(targetURL))
		req := cls("NSURLRequest").Send(sel("requestWithURL:"), u)
		h.web.Send(sel("loadRequest:"), req)
	}
	h.app.Send(sel("setActivationPolicy:"), 0)
	if os.Getenv("MAGTERM_DESKTOP_BACKGROUND") == "1" {
		_ = os.Unsetenv("MAGTERM_DESKTOP_BACKGROUND")
		h.window.Send(sel("orderBack:"), objc.ID(0))
		return
	}
	h.app.Send(sel("activateIgnoringOtherApps:"), true)
	h.window.Send(sel("makeKeyAndOrderFront:"), objc.ID(0))
	if loaded {
		h.web.Send(sel("evaluateJavaScript:completionHandler:"), str("document.dispatchEvent(new Event('magterm:console-open'))"), objc.ID(0))
		h.applyPendingDesktopNavOnMain()
	}
}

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
