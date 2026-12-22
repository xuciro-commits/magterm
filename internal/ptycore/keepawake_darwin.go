//go:build darwin

package ptycore

import (
	"runtime"
	"strings"
	"sync"

	"github.com/ebitengine/purego"
	"github.com/ebitengine/purego/objc"
)

const (
	cfStringEncodingUTF8 uint32 = 0x08000100
	iopmAssertionLevelOn uint32 = 255

	// Disable App Nap and timer coalescing without duplicating the IOKit
	// idle-sleep assertion or preventing display sleep / clamshell lid sleep.
	nsActivityIdleSystemSleepDisabled              uint64 = 1 << 20
	nsActivityUserInitiated                        uint64 = 0x00FFFFFF | nsActivityIdleSystemSleepDisabled
	nsActivityUserInitiatedAllowingIdleSystemSleep uint64 = nsActivityUserInitiated &^ nsActivityIdleSystemSleepDisabled
)

var (
	darwinKeepAwakeOnce       sync.Once
	darwinIOKitOK             bool
	darwinFoundationOK        bool
	cfStringCreateWithCString func(alloc uintptr, cStr *byte, encoding uint32) uintptr
	cfRelease                 func(cf uintptr)
	iopmAssertionCreate       func(assertionType uintptr, level uint32, name uintptr, id *uint32) int32
	iopmAssertionRelease      func(id uint32) int32
)

func initDarwinKeepAwake() {
	darwinKeepAwakeOnce.Do(func() {
		cfLib, errCF := purego.Dlopen("/System/Library/Frameworks/CoreFoundation.framework/CoreFoundation", purego.RTLD_GLOBAL|purego.RTLD_LAZY)
		ioLib, errIO := purego.Dlopen("/System/Library/Frameworks/IOKit.framework/IOKit", purego.RTLD_GLOBAL|purego.RTLD_LAZY)
		if errCF == nil && errIO == nil {
			if symCreate, e1 := purego.Dlsym(cfLib, "CFStringCreateWithCString"); e1 == nil {
				if symRel, e2 := purego.Dlsym(cfLib, "CFRelease"); e2 == nil {
					if symAssertCreate, e3 := purego.Dlsym(ioLib, "IOPMAssertionCreateWithName"); e3 == nil {
						if symAssertRel, e4 := purego.Dlsym(ioLib, "IOPMAssertionRelease"); e4 == nil {
							purego.RegisterFunc(&cfStringCreateWithCString, symCreate)
							purego.RegisterFunc(&cfRelease, symRel)
							purego.RegisterFunc(&iopmAssertionCreate, symAssertCreate)
							purego.RegisterFunc(&iopmAssertionRelease, symAssertRel)
							darwinIOKitOK = true
						}
					}
				}
			}
		}
		if _, errFnd := purego.Dlopen("/System/Library/Frameworks/Foundation.framework/Foundation", purego.RTLD_GLOBAL|purego.RTLD_LAZY); errFnd == nil {
			if objc.GetClass("NSProcessInfo") != 0 && objc.GetClass("NSString") != 0 && objc.GetClass("NSAutoreleasePool") != 0 {
				darwinFoundationOK = true
			}
		}
	})
}

func makeCFString(s string) uintptr {
	buf := append([]byte(s), 0)
	ref := cfStringCreateWithCString(0, &buf[0], cfStringEncodingUTF8)
	runtime.KeepAlive(buf)
	return ref
}

// HoldSystemAwake prevents idle system sleep and App Nap background timer
// throttling while still permitting normal display sleep/screen lock and
// laptop lid-close (clamshell) sleep.
func HoldSystemAwake(reason string) func() {
	reason = strings.TrimSpace(reason)
	if reason == "" {
		reason = "Magterm background execution service"
	}
	if len(reason) > 120 {
		reason = reason[:120]
	}
	initDarwinKeepAwake()

	var (
		hasAssertion bool
		assertionID  uint32
		activityTok  objc.ID
	)

	if darwinIOKitOK {
		cfType := makeCFString("PreventUserIdleSystemSleep")
		cfName := makeCFString(reason)
		if cfType != 0 && cfName != 0 {
			var id uint32
			if iopmAssertionCreate(cfType, iopmAssertionLevelOn, cfName, &id) == 0 {
				hasAssertion = true
				assertionID = id
			}
		}
		if cfType != 0 {
			cfRelease(cfType)
		}
		if cfName != 0 {
			cfRelease(cfName)
		}
	}

	if darwinFoundationOK {
		pool := objc.ID(objc.GetClass("NSAutoreleasePool")).Send(objc.RegisterName("new"))
		procInfo := objc.ID(objc.GetClass("NSProcessInfo")).Send(objc.RegisterName("processInfo"))
		nsReason := objc.ID(objc.GetClass("NSString")).Send(objc.RegisterName("stringWithUTF8String:"), reason)
		if procInfo != 0 && nsReason != 0 {
			tok := objc.Send[objc.ID](procInfo, objc.RegisterName("beginActivityWithOptions:reason:"), nsActivityUserInitiatedAllowingIdleSystemSleep, nsReason)
			if tok != 0 {
				tok.Send(objc.RegisterName("retain"))
				activityTok = tok
			}
		}
		if pool != 0 {
			pool.Send(objc.RegisterName("drain"))
		}
	}

	var once sync.Once
	return func() {
		once.Do(func() {
			if activityTok != 0 && darwinFoundationOK {
				pool := objc.ID(objc.GetClass("NSAutoreleasePool")).Send(objc.RegisterName("new"))
				procInfo := objc.ID(objc.GetClass("NSProcessInfo")).Send(objc.RegisterName("processInfo"))
				if procInfo != 0 {
					procInfo.Send(objc.RegisterName("endActivity:"), activityTok)
				}
				activityTok.Send(objc.RegisterName("release"))
				if pool != 0 {
					pool.Send(objc.RegisterName("drain"))
				}
			}
			if hasAssertion && darwinIOKitOK {
				_ = iopmAssertionRelease(assertionID)
			}
		})
	}
}
