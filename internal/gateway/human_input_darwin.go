//go:build darwin

package gateway

import (
	"math"
	"os"
	"sync"
	"syscall"
	"time"

	"github.com/ebitengine/purego"
)

var (
	cgOnce                  sync.Once
	cgAvailable             bool
	cgSecondsSinceLastEvent func(stateID uint32, eventType uint32) float64
)

func consoleOwnedByCurrentUser() bool {
	st, err := os.Stat("/dev/console")
	if err != nil {
		return false
	}
	sys, ok := st.Sys().(*syscall.Stat_t)
	if !ok || sys == nil {
		return false
	}
	return int(sys.Uid) == os.Getuid()
}

func initCoreGraphicsIdle() {
	cgOnce.Do(func() {
		const path = "/System/Library/Frameworks/CoreGraphics.framework/CoreGraphics"
		lib, err := purego.Dlopen(path, purego.RTLD_LAZY|purego.RTLD_GLOBAL)
		if err != nil || lib == 0 {
			return
		}
		defer func() {
			if recover() != nil {
				cgAvailable = false
			}
		}()
		purego.RegisterLibFunc(&cgSecondsSinceLastEvent, lib, "CGEventSourceSecondsSinceLastEventType")
		cgAvailable = cgSecondsSinceLastEvent != nil
	})
}

func osPhysicalHumanIdle() (time.Duration, bool) {
	if !consoleOwnedByCurrentUser() {
		return 24 * time.Hour, false
	}
	initCoreGraphicsIdle()
	if !cgAvailable {
		return 24 * time.Hour, false
	}
	const kCGEventSourceStateHIDSystemState = 1
	eventTypes := [...]uint32{1, 3, 10, 22, 25}
	minSecs := math.MaxFloat64
	for _, et := range eventTypes {
		secs := cgSecondsSinceLastEvent(kCGEventSourceStateHIDSystemState, et)
		if !math.IsNaN(secs) && secs >= 0 && secs < minSecs {
			minSecs = secs
		}
	}
	if minSecs == math.MaxFloat64 || minSecs > 86400 {
		return 24 * time.Hour, true
	}
	return time.Duration(minSecs * float64(time.Second)), true
}
