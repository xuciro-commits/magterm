//go:build darwin

package tcc

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"runtime"
	"sync"
	"time"
	"unsafe"

	"github.com/ebitengine/purego"
)

const (
	defaultAppBundle         = "/Applications/Magterm.app"
	procPIDPathInfoMaxSize   = 4096
	kCFStringEncodingUTF8    = 0x08000100
	kSecCSDefaultFlags       = 0
	kSecCSSigningInformation = 1 << 1
)

var (
	cgSessionCopyCurrentDictionary func() uintptr
	initOnce                       sync.Once
	initErr                        error

	responsibilityGetPID func(pid int32) int32
	procPIDPath          func(pid int32, buf *byte, bufSize uint32) int32

	cfDictionaryCreate func(allocator, keys, values uintptr, numValues int, keyCB, valCB uintptr) uintptr
	cfDictionaryGetVal func(dict, key uintptr) uintptr
	cfStringCreateUTF8 func(allocator uintptr, cstr *byte, encoding uint32) uintptr
	cfStringGetCString func(str uintptr, buf *byte, bufSize int, encoding uint32) bool
	cfURLCreateFSPath  func(allocator, filePath uintptr, pathStyle int, isDir bool) uintptr
	cfRelease          func(cf uintptr)

	symCFBooleanTrue      uintptr
	symCFBooleanFalse     uintptr
	symCFDictKeyCallBacks uintptr
	symCFDictValCallBacks uintptr

	axIsProcessTrusted            func() bool
	axIsProcessTrustedWithOptions func(options uintptr) bool
	symAXTrustedCheckOptionPrompt uintptr

	cgPreflightScreenCaptureAccess func() bool
	cgRequestScreenCaptureAccess   func() bool
	cgPreflightPostEventAccess     func() bool

	secStaticCodeCreateWithPath   func(path uintptr, flags uint32, staticCode *uintptr) int32
	secCodeCopySigningInformation func(code uintptr, flags uint32, info *uintptr) int32
	symSecCodeInfoIdentifier      uintptr
	symSecCodeInfoTeamIdentifier  uintptr
)

func loadFrameworks() error {
	initOnce.Do(func() {
		libSys, err := purego.Dlopen("/usr/lib/libSystem.B.dylib", purego.RTLD_LAZY|purego.RTLD_GLOBAL)
		if err != nil {
			initErr = fmt.Errorf("dlopen libSystem: %w", err)
			return
		}
		purego.RegisterLibFunc(&responsibilityGetPID, libSys, "responsibility_get_pid_responsible_for_pid")
		purego.RegisterLibFunc(&procPIDPath, libSys, "proc_pidpath")

		cf, err := purego.Dlopen("/System/Library/Frameworks/CoreFoundation.framework/CoreFoundation", purego.RTLD_LAZY|purego.RTLD_GLOBAL)
		if err != nil {
			initErr = fmt.Errorf("dlopen CoreFoundation: %w", err)
			return
		}
		purego.RegisterLibFunc(&cfDictionaryCreate, cf, "CFDictionaryCreate")
		purego.RegisterLibFunc(&cfDictionaryGetVal, cf, "CFDictionaryGetValue")
		purego.RegisterLibFunc(&cfStringCreateUTF8, cf, "CFStringCreateWithCString")
		purego.RegisterLibFunc(&cfStringGetCString, cf, "CFStringGetCString")
		purego.RegisterLibFunc(&cfURLCreateFSPath, cf, "CFURLCreateWithFileSystemPath")
		purego.RegisterLibFunc(&cfRelease, cf, "CFRelease")

		if symCFBooleanTrue, err = purego.Dlsym(cf, "kCFBooleanTrue"); err != nil {
			initErr = err
			return
		}
		symCFBooleanFalse, _ = purego.Dlsym(cf, "kCFBooleanFalse")
		if symCFDictKeyCallBacks, err = purego.Dlsym(cf, "kCFTypeDictionaryKeyCallBacks"); err != nil {
			initErr = err
			return
		}
		if symCFDictValCallBacks, err = purego.Dlsym(cf, "kCFTypeDictionaryValueCallBacks"); err != nil {
			initErr = err
			return
		}

		appSvc, err := purego.Dlopen("/System/Library/Frameworks/ApplicationServices.framework/ApplicationServices", purego.RTLD_LAZY|purego.RTLD_GLOBAL)
		if err != nil {
			initErr = fmt.Errorf("dlopen ApplicationServices: %w", err)
			return
		}
		purego.RegisterLibFunc(&axIsProcessTrusted, appSvc, "AXIsProcessTrusted")
		purego.RegisterLibFunc(&axIsProcessTrustedWithOptions, appSvc, "AXIsProcessTrustedWithOptions")
		if symAXTrustedCheckOptionPrompt, err = purego.Dlsym(appSvc, "kAXTrustedCheckOptionPrompt"); err != nil {
			initErr = err
			return
		}

		cg, err := purego.Dlopen("/System/Library/Frameworks/CoreGraphics.framework/CoreGraphics", purego.RTLD_LAZY|purego.RTLD_GLOBAL)
		if err != nil {
			initErr = fmt.Errorf("dlopen CoreGraphics: %w", err)
			return
		}
		purego.RegisterLibFunc(&cgPreflightScreenCaptureAccess, cg, "CGPreflightScreenCaptureAccess")
		if sym, e := purego.Dlsym(cg, "CGSessionCopyCurrentDictionary"); e == nil {
			purego.RegisterFunc(&cgSessionCopyCurrentDictionary, sym)
		}
		purego.RegisterLibFunc(&cgRequestScreenCaptureAccess, cg, "CGRequestScreenCaptureAccess")
		if sym, e := purego.Dlsym(cg, "CGPreflightPostEventAccess"); e == nil {
			purego.RegisterFunc(&cgPreflightPostEventAccess, sym)
		}

		sec, err := purego.Dlopen("/System/Library/Frameworks/Security.framework/Security", purego.RTLD_LAZY|purego.RTLD_GLOBAL)
		if err == nil {
			purego.RegisterLibFunc(&secStaticCodeCreateWithPath, sec, "SecStaticCodeCreateWithPath")
			purego.RegisterLibFunc(&secCodeCopySigningInformation, sec, "SecCodeCopySigningInformation")
			symSecCodeInfoIdentifier, _ = purego.Dlsym(sec, "kSecCodeInfoIdentifier")
			symSecCodeInfoTeamIdentifier, _ = purego.Dlsym(sec, "kSecCodeInfoTeamIdentifier")
		}
	})
	return initErr
}

func derefPtr(sym uintptr) uintptr {
	if sym == 0 {
		return 0
	}
	return **(**uintptr)(unsafe.Pointer(&sym))
}

func pidExecutablePath(pid int32) string {
	buf := make([]byte, procPIDPathInfoMaxSize)
	n := procPIDPath(pid, &buf[0], uint32(len(buf)))
	runtime.KeepAlive(buf)
	if n <= 0 {
		return ""
	}
	if idx := bytes.IndexByte(buf[:n], 0); idx >= 0 {
		n = int32(idx)
	}
	return string(buf[:n])
}

func cfStringToGo(cfStr uintptr) string {
	if cfStr == 0 {
		return ""
	}
	var buf [512]byte
	if !cfStringGetCString(cfStr, &buf[0], len(buf), kCFStringEncodingUTF8) {
		return ""
	}
	idx := bytes.IndexByte(buf[:], 0)
	if idx < 0 {
		idx = len(buf)
	}
	return string(buf[:idx])
}

func inspectBundleSignature(bundlePath string) (identifier, teamID string) {
	if secStaticCodeCreateWithPath == nil || secCodeCopySigningInformation == nil {
		return "", ""
	}
	cpath := append([]byte(bundlePath), 0)
	cfPath := cfStringCreateUTF8(0, &cpath[0], kCFStringEncodingUTF8)
	runtime.KeepAlive(cpath)
	if cfPath == 0 {
		return "", ""
	}
	defer cfRelease(cfPath)

	cfURL := cfURLCreateFSPath(0, cfPath, 0, true)
	if cfURL == 0 {
		return "", ""
	}
	defer cfRelease(cfURL)

	var staticCode uintptr
	if rc := secStaticCodeCreateWithPath(cfURL, kSecCSDefaultFlags, &staticCode); rc != 0 || staticCode == 0 {
		return "", ""
	}
	defer cfRelease(staticCode)

	var info uintptr
	if rc := secCodeCopySigningInformation(staticCode, kSecCSSigningInformation, &info); rc != 0 || info == 0 {
		return "", ""
	}
	defer cfRelease(info)

	if k := derefPtr(symSecCodeInfoIdentifier); k != 0 {
		identifier = cfStringToGo(cfDictionaryGetVal(info, k))
	}
	if k := derefPtr(symSecCodeInfoTeamIdentifier); k != 0 {
		teamID = cfStringToGo(cfDictionaryGetVal(info, k))
	}
	return identifier, teamID
}

func requestAccessibilityPrompt() bool {
	promptKey := derefPtr(symAXTrustedCheckOptionPrompt)
	cfTrue := derefPtr(symCFBooleanTrue)
	if promptKey == 0 || cfTrue == 0 {
		return axIsProcessTrusted()
	}
	keys := [1]uintptr{promptKey}
	vals := [1]uintptr{cfTrue}
	opts := cfDictionaryCreate(
		0,
		uintptr(unsafe.Pointer(&keys[0])),
		uintptr(unsafe.Pointer(&vals[0])),
		1,
		symCFDictKeyCallBacks,
		symCFDictValCallBacks,
	)
	runtime.KeepAlive(&keys)
	runtime.KeepAlive(&vals)
	if opts == 0 {
		return axIsProcessTrusted()
	}
	defer cfRelease(opts)
	return axIsProcessTrustedWithOptions(opts)
}

func Inspect(request bool) (Status, error) {
	if err := loadFrameworks(); err != nil {
		return Status{}, err
	}
	pid := int32(os.Getpid())
	rpid := responsibilityGetPID(pid)
	if rpid <= 0 {
		rpid = pid
	}

	var axOK, screenOK bool
	if request {
		axOK = requestAccessibilityPrompt()
		screenOK = cgPreflightScreenCaptureAccess()
		if !screenOK {
			screenOK = cgRequestScreenCaptureAccess()
		}
	} else {
		axOK = axIsProcessTrusted()
		screenOK = cgPreflightScreenCaptureAccess()
	}

	fdaState, fdaNote := probeFullDiskAccessPath(systemTCCDBProbePath)
	axState := boolToVerifiedState(axOK)
	screenState := boolToVerifiedState(screenOK)
	st := Status{
		Supported:             true,
		Platform:              runtime.GOOS,
		PID:                   int(pid),
		ResponsiblePID:        int(rpid),
		ResponsibleExecutable: pidExecutablePath(rpid),
		FullDiskAccess:        fdaState == StateGranted,
		FullDiskAccessState:   fdaState,
		Accessibility:         axOK,
		AccessibilityState:    axState,
		ScreenCapture:         screenOK,
		ScreenCaptureState:    screenState,
		DesktopReady:          axOK && screenOK,
		Requested:             request,
		Items:                 buildPermissionItems(fdaState, fdaNote, axOK, screenOK),
	}
	if _, err := os.Stat(defaultAppBundle); err == nil {
		st.AppBundle = defaultAppBundle
		st.SigningIdentifier, st.TeamIdentifier = inspectBundleSignature(defaultAppBundle)
	}
	return st, nil
}

const systemTCCDBProbePath = "/Library/Application Support/com.apple.TCC/TCC.db"

func probeFullDiskAccessPath(path string) (state string, limitation string) {
	const baseLimitation = "macOS 无公开 FDA 预检 API，仅通过系统路径只读句柄做保守探测；开启 FDA 仍不替代自动化(AppleEvents)、本地网络或可移动卷等独立授权"
	f, err := os.Open(path)
	if err == nil {
		_ = f.Close()
		return StateGranted, baseLimitation
	}
	if errors.Is(err, os.ErrPermission) {
		return StateNotVerified, baseLimitation + "（当前探针返回 EPERM，尚未确认已开启或重启生效）"
	}
	return StateUnknown, baseLimitation + "（当前系统缺少标准探针路径或受其他策略限制，状态未知）"
}

func buildPermissionItems(fdaState, fdaLimitation string, axOK, screenOK bool) []PermissionItem {
	axState := boolToVerifiedState(axOK)
	screenState := boolToVerifiedState(screenOK)
	return []PermissionItem{
		{
			ID:          "full_disk_access",
			Title:       "完全磁盘访问权限 (Full Disk Access)",
			Tier:        "recommended",
			State:       fdaState,
			Granted:     fdaState == StateGranted,
			CanPrompt:   false,
			SettingsURL: SettingsURLFullDiskAccess,
			Purpose:     "建议跨目录文件管理或磁盘盘点节点按需开启，减少桌面/文稿/下载等受保护目录的重复访问确认",
			Limitation:  fdaLimitation,
		},
		{
			ID:          "accessibility",
			Title:       "辅助功能 (Accessibility)",
			Tier:        "optional_desktop",
			State:       axState,
			Granted:     axOK,
			CanPrompt:   true,
			SettingsURL: SettingsURLAccessibility,
			Purpose:     "按需启用：仅桌面控件树读取与键鼠自动化需要",
			Limitation:  "修改授权后若仍显示 not_verified，可能需重启责任宿主进程生效",
		},
		{
			ID:          "screen_capture",
			Title:       "屏幕录制 (Screen Recording)",
			Tier:        "optional_desktop",
			State:       screenState,
			Granted:     screenOK,
			CanPrompt:   true,
			SettingsURL: SettingsURLScreenCapture,
			Purpose:     "按需启用：仅桌面窗口截图与视觉观测需要",
			Limitation:  "macOS 预检接口在刚开启授权但未重启进程前可能仍返回 not_verified",
		},
	}
}

func OpenSettings(item string) (string, error) {
	url, ok := SettingsURL(item)
	if !ok {
		return "", fmt.Errorf("未知的权限项 %q（支持 full_disk_access | accessibility | screen_capture）", item)
	}
	if err := exec.Command("/usr/bin/open", url).Run(); err != nil {
		return "", err
	}
	return url, nil
}

// RequestItem prompts only the requested permission; the caller must
// independently recheck authorization and bound the wait.
func RequestItem(item string) error {
	if err := loadFrameworks(); err != nil {
		return err
	}
	switch item {
	case "accessibility":
		if axIsProcessTrusted() {
			return nil
		}
		// AXIsProcessTrustedWithOptions(Prompt=true) triggers macOS's native sheet
		// (with its own "Open System Settings" button) and immediately returns false.
		// Do not launch System Settings simultaneously on top of the native sheet.
		_ = requestAccessibilityPrompt()
		return nil
	case "screen_capture":
		if cgPreflightScreenCaptureAccess() {
			return nil
		}
		t0 := time.Now()
		if cgRequestScreenCaptureAccess() {
			return nil
		}
		// If macOS suppressed a repeat native Screen Capture prompt (returns false
		// instantaneously without UI), open the Screen Recording settings pane.
		if time.Since(t0) < 250*time.Millisecond && !cgPreflightScreenCaptureAccess() {
			_, err := OpenSettings(item)
			return err
		}
		return nil
	case "full_disk_access":
		_, err := OpenSettings(item)
		return err
	default:
		return fmt.Errorf("未知授权项 %q", item)
	}
}

// InputPostReady checks native event-post permission without moving the cursor.
func InputPostReady() bool {
	return loadFrameworks() == nil && axIsProcessTrusted() && (cgPreflightPostEventAccess == nil || cgPreflightPostEventAccess())
}

// ConsoleSessionState reports only evidence available from the system's
// session dictionary. The lock indicator is not a stable public contract;
// its absence is not proof of an unlocked desktop.
func ConsoleSessionState() string {
	if loadFrameworks() != nil || cgSessionCopyCurrentDictionary == nil {
		return "not_verified"
	}
	d := cgSessionCopyCurrentDictionary()
	if d == 0 {
		return "unsupported"
	}
	defer cfRelease(d)
	truth := derefPtr(symCFBooleanTrue)
	var falsity uintptr
	if symCFBooleanFalse != 0 {
		falsity = derefPtr(symCFBooleanFalse)
	}
	value := func(k string) uintptr {
		raw := append([]byte(k), 0)
		key := cfStringCreateUTF8(0, &raw[0], kCFStringEncodingUTF8)
		runtime.KeepAlive(raw)
		if key == 0 {
			return 0
		}
		defer cfRelease(key)
		return cfDictionaryGetVal(d, key)
	}
	if truth == 0 {
		return "not_verified"
	}
	if v := value("CGSSessionScreenIsLocked"); v == truth {
		return "locked"
	}
	// Explicit false console/login keys indicate the normal desktop is absent.
	for _, k := range []string{"kCGSSessionOnConsoleKey", "kCGSessionOnConsoleKey", "kCGSSessionLoginDoneKey", "kCGSessionLoginDoneKey"} {
		if v := value(k); falsity != 0 && v == falsity {
			return "unsupported"
		}
	}
	return "not_verified"
}
