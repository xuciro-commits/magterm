//go:build windows

package authinit

import (
	"errors"
	"golang.org/x/sys/windows"
	"magterm/internal/ptycore"
	"unsafe"
)

var (
	user32                   = windows.NewLazySystemDLL("user32.dll")
	gdi32                    = windows.NewLazySystemDLL("gdi32.dll")
	openInputDesktop         = user32.NewProc("OpenInputDesktop")
	closeDesktop             = user32.NewProc("CloseDesktop")
	getUserObjectInformation = user32.NewProc("GetUserObjectInformationW")
	getDC                    = user32.NewProc("GetDC")
	releaseDC                = user32.NewProc("ReleaseDC")
	createCompatibleDC       = gdi32.NewProc("CreateCompatibleDC")
	deleteDC                 = gdi32.NewProc("DeleteDC")
	createCompatibleBitmap   = gdi32.NewProc("CreateCompatibleBitmap")
	selectObject             = gdi32.NewProc("SelectObject")
	deleteObject             = gdi32.NewProc("DeleteObject")
	bitBlt                   = gdi32.NewProc("BitBlt")
)

func desktopAccess() bool {
	if !ptycore.VisibleAvailable() {
		return false
	}
	// DESKTOP_READOBJECTS | DESKTOP_WRITEOBJECTS; never switch desktop or elevate.
	h, _, _ := openInputDesktop.Call(0, 0, 0x81)
	if h == 0 {
		return false
	}
	defer closeDesktop.Call(h)
	var name [256]uint16
	var needed uint32
	ok, _, _ := getUserObjectInformation.Call(h, 2, uintptr(unsafe.Pointer(&name[0])), uintptr(len(name)*2), uintptr(unsafe.Pointer(&needed)))
	return ok != 0 && windows.UTF16ToString(name[:]) == "Default"
}
func probe() []Item {
	if !ptycore.VisibleAvailable() {
		return []Item{{ID: "desktop_session", Title: "桌面会话", State: "not_applicable", Detail: "当前没有交互式 Windows 会话"}}
	}
	state := "not_verified"
	if desktopAccess() {
		state = "granted"
	}
	return []Item{
		{ID: "desktop_session", Title: "普通交互桌面", State: state, Required: true, Detail: "检查当前会话的 Default 输入桌面；锁屏/UAC 安全桌面不适用"},
		{ID: "screen_capture", Title: "普通桌面截图", State: state, Required: true, Detail: "初始化时进行 GDI 像素采集自检；不上传画面"},
		{ID: "input_control", Title: "普通桌面输入权限", State: state, Required: true, Detail: "验证输入桌面对象访问权限；不保证对高完整性进程或UAC窗口注入输入"},
	}
}
func verifyItem(it Item) bool {
	if !desktopAccess() {
		return false
	}
	if it.ID != "screen_capture" {
		return true
	}
	// Real one-pixel GDI copy into memory only, no disk or user input.
	dc, _, _ := getDC.Call(0)
	if dc == 0 {
		return false
	}
	defer releaseDC.Call(0, dc)
	mem, _, _ := createCompatibleDC.Call(dc)
	if mem == 0 {
		return false
	}
	defer deleteDC.Call(mem)
	bm, _, _ := createCompatibleBitmap.Call(dc, 1, 1)
	if bm == 0 {
		return false
	}
	defer deleteObject.Call(bm)
	old, _, _ := selectObject.Call(mem, bm)
	if old == 0 || old == ^uintptr(0) {
		return false
	}
	defer selectObject.Call(mem, old)
	ok, _, _ := bitBlt.Call(mem, 0, 0, 1, 1, dc, 0, 0, 0x00CC0020)
	return ok != 0
}
func requestPermission(string) error {
	return errors.New("Windows 普通桌面无需通用系统授权；请登录并解锁当前桌面，不自动提升管理员权限")
}

func desktopSessionState() string {
	if !ptycore.VisibleAvailable() {
		return "unsupported"
	}
	if desktopAccess() {
		return "ready"
	}
	return "not_verified"
}
