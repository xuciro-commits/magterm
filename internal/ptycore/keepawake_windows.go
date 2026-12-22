//go:build windows

package ptycore

import (
	"runtime"
	"sync"
	"time"

	"golang.org/x/sys/windows"
)

const (
	esContinuous     uintptr = 0x80000000
	esSystemRequired uintptr = 0x00000001
)

var (
	winKernel32                 = windows.NewLazySystemDLL("kernel32.dll")
	procSetThreadExecutionState = winKernel32.NewProc("SetThreadExecutionState")
)

// HoldSystemAwake prevents Windows idle system sleep on screen lock while
// preserving display power-off and laptop lid-close sleep.
func HoldSystemAwake(_ string) func() {
	if procSetThreadExecutionState.Find() != nil {
		return func() {}
	}
	ready := make(chan struct{})
	stop := make(chan struct{})
	done := make(chan struct{})
	go func() {
		runtime.LockOSThread()
		defer runtime.UnlockOSThread()
		defer close(done)
		_, _, _ = procSetThreadExecutionState.Call(esContinuous | esSystemRequired)
		close(ready)
		ticker := time.NewTicker(45 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-stop:
				_, _, _ = procSetThreadExecutionState.Call(esContinuous)
				return
			case <-ticker.C:
				_, _, _ = procSetThreadExecutionState.Call(esContinuous | esSystemRequired)
			}
		}
	}()
	<-ready
	var once sync.Once
	return func() {
		once.Do(func() {
			close(stop)
			<-done
		})
	}
}
