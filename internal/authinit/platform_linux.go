//go:build linux

package authinit

import (
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"strings"
	"sync"
	"time"
)

var xCache struct {
	sync.Mutex
	at           time.Time
	display      string
	state, xTest string
}

func xProbe() (state, xTest string) {
	xCache.Lock()
	defer xCache.Unlock()
	display := os.Getenv("DISPLAY")
	if xCache.display == display && time.Since(xCache.at) < 5*time.Second {
		return xCache.state, xCache.xTest
	}
	state, xTest = "unknown", "unknown"
	if bin, e := exec.LookPath("xdpyinfo"); e == nil {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		if b, e := exec.CommandContext(ctx, bin, "-queryExtensions").Output(); e == nil {
			state = "granted"
			xTest = "not_verified"
			if strings.Contains(string(b), "XTEST") {
				xTest = "granted"
			}
		} else {
			state = "not_verified"
		}
	}
	xCache.at = time.Now()
	xCache.display = display
	xCache.state = state
	xCache.xTest = xTest
	return
}
func probe() []Item {
	if os.Getenv("WAYLAND_DISPLAY") != "" || os.Getenv("XDG_SESSION_TYPE") == "wayland" {
		detail := "Wayland 屏幕及输入由桌面门户会话授权；尚无通用持久授权，不能把 XWayland 当完整桌面"
		return []Item{{ID: "screen_capture", Title: "Wayland 屏幕采集", State: "unknown", Required: true, Detail: detail}, {ID: "input_control", Title: "Wayland 键鼠控制", State: "unknown", Required: true, Detail: detail}}
	}
	if os.Getenv("DISPLAY") == "" {
		return []Item{{ID: "desktop_session", Title: "桌面会话", State: "not_applicable", Detail: "常驻进程无 X11/Wayland 桌面上下文；保留命令执行"}}
	}
	state, xtest := xProbe()
	screen := state
	if _, e := exec.LookPath("xwd"); e != nil {
		screen = "unknown"
	}
	return []Item{{ID: "desktop_session", Title: "X11 桌面连接", State: state, Required: true, Detail: "通过 X11 服务查询验证访问权限"}, {ID: "screen_capture", Title: "X11 屏幕采集", State: screen, Required: true, Detail: "初始化使用 xwd 实测，输出丢弃，不上传"}, {ID: "input_control", Title: "X11 输入权限", State: xtest, Required: true, Detail: "验证 XTEST 扩展可用；不向用户窗口注入测试事件"}}
}
func verifyItem(it Item) bool {
	if it.State != "granted" {
		return false
	}
	if it.ID != "screen_capture" {
		return true
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "xwd", "-root", "-silent")
	cmd.Stdout = io.Discard
	return cmd.Run() == nil
}
func requestPermission(string) error {
	return errors.New("Linux 桌面授权由登录会话和桌面门户控制；不自动修改 Xauthority 或系统安全策略")
}

func desktopSessionState() string {
	if os.Getenv("WAYLAND_DISPLAY") != "" || os.Getenv("XDG_SESSION_TYPE") == "wayland" {
		return "wayland"
	}
	if os.Getenv("DISPLAY") == "" {
		return "unsupported"
	}
	return "not_verified"
}
