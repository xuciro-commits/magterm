//go:build windows

package gateway

import (
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

var (
	modUser32            = windows.NewLazySystemDLL("user32.dll")
	modKernel32Idle      = windows.NewLazySystemDLL("kernel32.dll")
	procGetLastInputInfo = modUser32.NewProc("GetLastInputInfo")
	procGetTickCount     = modKernel32Idle.NewProc("GetTickCount")
)

type lastInputInfo struct {
	cbSize uint32
	dwTime uint32
}

func consoleOwnedByCurrentUser() bool {
	var sid uint32
	if err := windows.ProcessIdToSessionId(windows.GetCurrentProcessId(), &sid); err != nil {
		return false
	}
	return sid != 0
}

func osPhysicalHumanIdle() (time.Duration, bool) {
	var lii lastInputInfo
	lii.cbSize = uint32(unsafe.Sizeof(lii))
	r1, _, _ := procGetLastInputInfo.Call(uintptr(unsafe.Pointer(&lii)))
	if r1 == 0 {
		return 24 * time.Hour, false
	}
	tick, _, _ := procGetTickCount.Call()
	elapsedMs := uint32(tick) - lii.dwTime
	return time.Duration(elapsedMs) * time.Millisecond, true
}
