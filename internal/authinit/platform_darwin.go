//go:build darwin

package authinit

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"time"

	"magterm/internal/ptycore"
	"magterm/internal/tcc"
)

func actualScreen() bool {
	d, e := os.MkdirTemp("", "magterm-screen-check-")
	if e != nil {
		return false
	}
	defer os.RemoveAll(d)
	file := filepath.Join(d, "probe.png")
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if exec.CommandContext(ctx, "/usr/sbin/screencapture", "-x", "-t", "png", file).Run() == nil {
		if st, e := os.Stat(file); e == nil && st.Size() > 32 {
			return true
		}
	}
	return false
}
func probe() []Item {
	desktop := ptycore.VisibleAvailable()
	st, e := tcc.Inspect(false)
	result := []Item{{ID: "accessibility", Title: "辅助功能（键鼠控制）", State: "unknown", Required: desktop, CanRequest: desktop}, {ID: "screen_capture", Title: "屏幕录制（截图）", State: "unknown", Required: desktop, CanRequest: desktop}, {ID: "full_disk_access", Title: "完全磁盘访问（可选）", State: "unknown", CanRequest: desktop}}
	if !desktop {
		for i := range result {
			result[i].State = "not_applicable"
			result[i].Detail = "当前没有同用户登录桌面"
		}
		return result
	}
	if e != nil {
		return result
	}
	result[0].State = st.AccessibilityState
	if st.Accessibility && !tcc.InputPostReady() {
		result[0].State = "not_verified"
	}
	result[0].Detail = "常驻进程 AX 与原生输入事件权限预检；不向用户窗口注入测试事件"
	result[1].State = st.ScreenCaptureState
	result[1].Detail = "常驻进程系统预检；初始化或重申请时执行本地截图自检，不上传截图"
	result[2].State = st.FullDiskAccessState
	result[2].Detail = "仅按需申请；不代表所有受保护文件均可访问"
	return result
}
func requestPermission(id string) error {
	if !ptycore.VisibleAvailable() {
		return errors.New("当前没有登录桌面")
	}
	return tcc.RequestItem(id)
}

func verifyItem(it Item) bool {
	if it.ID == "screen_capture" {
		return actualScreen()
	}
	return it.State == "granted"
}

func desktopSessionState() string {
	if !ptycore.VisibleAvailable() {
		return "unsupported"
	}
	return tcc.ConsoleSessionState()
}
