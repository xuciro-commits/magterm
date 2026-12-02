//go:build darwin

package engine

import (
	"math"
	"os"
	"runtime"
	"strconv"
	"sync"
	"unsafe"

	"github.com/ebitengine/purego"
)

// Only public IOKit/CoreFoundation calls. Read named numeric properties and
// the creator PID, not complete property dictionaries or XML registry dumps.
var nativeTelemetry struct {
	once                                        sync.Once
	rssOK, registryOK                           bool
	procInfo                                    func(int32, int32, uint64, unsafe.Pointer, int32) int32
	match                                       func(string) uintptr
	matching                                    func(uint32, uintptr, *uint32) int32
	next                                        func(uint32) uint32
	releaseIO                                   func(uint32) int32
	parentEntry                                 func(uint32, string, *uint32) int32
	iteratorValid                               func(uint32) uint32
	rootIterator                                func(uint32, string, uint32, *uint32) int32
	createIterator                              func(uint32, string, uint32, *uint32) int32
	conforms                                    func(uint32, string) uint32
	entryID                                     func(uint32, *uint64) int32
	property                                    func(uint32, uintptr, uintptr, uint32) uintptr
	cfString                                    func(uintptr, string, uint32) uintptr
	cfCString                                   func(uintptr, *byte, int64, uint32) bool
	cfRelease                                   func(uintptr)
	cfType                                      func(uintptr) uintptr
	stringType, dictType, arrayType, numberType func() uintptr
	dictGet                                     func(uintptr, uintptr) uintptr
	arrayCount                                  func(uintptr) int64
	arrayGet                                    func(uintptr, int64) uintptr
	numberGet                                   func(uintptr, int32, *int64) bool
}

func loadNativeTelemetry() {
	n := &nativeTelemetry
	n.once.Do(func() {
		if h, e := purego.Dlopen("/usr/lib/libSystem.B.dylib", purego.RTLD_LAZY|purego.RTLD_LOCAL); e == nil {
			if sym, e := purego.Dlsym(h, "proc_pidinfo"); e == nil {
				purego.RegisterFunc(&n.procInfo, sym)
				n.rssOK = true
			}
		}
		if runtime.GOARCH != "arm64" {
			return
		}
		io, e := purego.Dlopen("/System/Library/Frameworks/IOKit.framework/IOKit", purego.RTLD_LAZY|purego.RTLD_LOCAL)
		if e != nil {
			return
		}
		cf, e := purego.Dlopen("/System/Library/Frameworks/CoreFoundation.framework/CoreFoundation", purego.RTLD_LAZY|purego.RTLD_LOCAL)
		if e != nil {
			return
		}
		for _, b := range []struct {
			lib  uintptr
			name string
			fn   any
		}{
			{io, "IORegistryEntryGetParentEntry", &n.parentEntry}, {io, "IOIteratorIsValid", &n.iteratorValid}, {io, "IORegistryCreateIterator", &n.rootIterator}, {io, "IORegistryEntryCreateIterator", &n.createIterator}, {io, "IOObjectConformsTo", &n.conforms}, {io, "IOServiceMatching", &n.match}, {io, "IOServiceGetMatchingServices", &n.matching}, {io, "IOIteratorNext", &n.next}, {io, "IOObjectRelease", &n.releaseIO}, {io, "IORegistryEntryGetRegistryEntryID", &n.entryID}, {io, "IORegistryEntryCreateCFProperty", &n.property},
			{cf, "CFStringCreateWithCString", &n.cfString}, {cf, "CFStringGetCString", &n.cfCString}, {cf, "CFRelease", &n.cfRelease}, {cf, "CFGetTypeID", &n.cfType}, {cf, "CFStringGetTypeID", &n.stringType}, {cf, "CFDictionaryGetTypeID", &n.dictType}, {cf, "CFArrayGetTypeID", &n.arrayType}, {cf, "CFNumberGetTypeID", &n.numberType}, {cf, "CFDictionaryGetValue", &n.dictGet}, {cf, "CFArrayGetCount", &n.arrayCount}, {cf, "CFArrayGetValueAtIndex", &n.arrayGet}, {cf, "CFNumberGetValue", &n.numberGet},
		} {
			sym, e := purego.Dlsym(b.lib, b.name)
			if e != nil {
				return
			}
			purego.RegisterFunc(b.fn, sym)
		}
		n.registryOK = true
	})
}
func nativeRSS() *float64 {
	loadNativeTelemetry()
	if !nativeTelemetry.rssOK {
		return nil
	}
	// sys/proc_info.h: six uint64 fields followed by twelve int32 fields.
	var info struct {
		Wide   [6]uint64
		Narrow [12]int32
	}
	size := int32(unsafe.Sizeof(info))
	if nativeTelemetry.procInfo(int32(os.Getpid()), 4, 0, unsafe.Pointer(&info), size) != size {
		return nil
	}
	v := float64(info.Wide[1]) / (1 << 20)
	if v <= 0 {
		return nil
	}
	return &v
}

const cfUTF8 = 0x08000100

func registryProperty(entry uint32, key string) uintptr {
	n := &nativeTelemetry
	k := n.cfString(0, key, cfUTF8)
	if k == 0 {
		return 0
	}
	defer n.cfRelease(k)
	return n.property(entry, k, 0, 0)
}
func registryDict(dict uintptr, key string) uintptr {
	n := &nativeTelemetry
	if dict == 0 || n.cfType(dict) != n.dictType() {
		return 0
	}
	k := n.cfString(0, key, cfUTF8)
	if k == 0 {
		return 0
	}
	defer n.cfRelease(k)
	return n.dictGet(dict, k)
}
func registryNumber(value uintptr) (uint64, bool) {
	n := &nativeTelemetry
	if value == 0 || n.cfType(value) != n.numberType() {
		return 0, false
	}
	var v int64
	if !n.numberGet(value, 4, &v) || v < 0 {
		return 0, false
	}
	return uint64(v), true
}
func registryVisit(class string, visit func(uint32) bool) bool {
	n := &nativeTelemetry
	if !n.registryOK {
		return false
	}
	m := n.match(class)
	if m == 0 {
		return false
	}
	var it uint32
	if n.matching(0, m, &it) != 0 || it == 0 {
		return false
	}
	defer n.releaseIO(it)
	seen := false
	for {
		entry := n.next(it)
		if entry == 0 {
			return seen && n.iteratorValid(it) != 0
		}
		seen = true
		ok := visit(entry)
		n.releaseIO(entry)
		if !ok {
			return false
		}
	}
}
func registryOwned(entry uint32, pid string) (bool, bool) {
	n := &nativeTelemetry
	v := registryProperty(entry, "IOUserClientCreator")
	if v == 0 {
		return false, false
	}
	defer n.cfRelease(v)
	var buf [1024]byte
	if n.cfType(v) != n.stringType() || !n.cfCString(v, &buf[0], int64(len(buf)), cfUTF8) {
		return false, false
	}
	// Retain only the PID match. Never export creator names.
	return ownerMatch(string(buf[:]), pid)
}
func nativeProcessRegistry() (map[string]uint64, *bool) {
	loadNativeTelemetry()
	n := &nativeTelemetry
	if !n.registryOK {
		return nil, nil
	}
	pid := strconv.Itoa(os.Getpid())
	gpu := map[string]uint64{}
	gpuSeen, aneSeen, gpuValid, aneValid, connected := false, false, true, true, false
	walk := func(class string, gpuClass bool) bool {
		return registryVisit(class, func(parent uint32) bool {
			if !gpuClass {
				var ancestor uint32
				if n.parentEntry(parent, "IOService", &ancestor) == 0 && ancestor != 0 {
					defer n.releaseIO(ancestor)
					parent = ancestor
				}
			}
			var it uint32
			if n.createIterator(parent, "IOService", 1, &it) != 0 || it == 0 {
				return false
			}
			defer n.releaseIO(it)
			for {
				entry := n.next(it)
				if entry == 0 {
					break
				}
				func() {
					defer n.releaseIO(entry)
					if gpuClass && n.conforms(entry, "AGXDeviceUserClient") != 0 {
						gpuSeen = true
						owned, ok := registryOwned(entry, pid)
						if !ok {
							gpuValid = false
							return
						}
						if !owned {
							return
						}
						var id uint64
						if n.entryID(entry, &id) != 0 || id == 0 {
							gpuValid = false
							return
						}
						v := registryProperty(entry, "AppUsage")
						if v == 0 {
							gpuValid = false
							return
						}
						defer n.cfRelease(v)
						if n.cfType(v) != n.arrayType() {
							gpuValid = false
							return
						}
						var sum uint64
						count := n.arrayCount(v)
						if count < 0 || count > 4096 {
							gpuValid = false
							return
						}
						for i := int64(0); i < count; i++ {
							ns, ok := registryNumber(registryDict(n.arrayGet(v, i), "accumulatedGPUTime"))
							if !ok || ns > math.MaxUint64-sum {
								gpuValid = false
								return
							}
							sum += ns
						}
						key := strconv.FormatUint(id, 16)
						if _, ok := gpu[key]; ok {
							gpuValid = false
							return
						}
						gpu[key] = sum
					} else if !gpuClass && n.conforms(entry, "H11ANEInUserClient") != 0 {
						aneSeen = true
						own, ok := registryOwned(entry, pid)
						if !ok {
							aneValid = false
						}
						connected = connected || own
					}
				}()
			}
			return n.iteratorValid(it) != 0
		})
	}
	if !walk("IOAccelerator", true) {
		gpuValid = false
	}
	if !walk("H11ANEIn", false) {
		aneValid = false
	}

	if !gpuSeen || !gpuValid {
		gpu = nil
	}
	// Some macOS builds publish ANE clients outside the device subtree.
	// Use a full native iterator only when that narrow traversal cannot
	// establish the result. A missing class or invalid iterator is unknown.
	if !aneSeen {
		var it uint32
		if n.rootIterator(0, "IOService", 1, &it) == 0 && it != 0 {
			aneValid = true
			for {
				entry := n.next(it)
				if entry == 0 {
					break
				}
				if n.conforms(entry, "H11ANEInUserClient") != 0 {
					aneSeen = true
					own, ok := registryOwned(entry, pid)
					aneValid = aneValid && ok
					connected = connected || own
				}
				n.releaseIO(entry)
			}
			aneValid = aneValid && n.iteratorValid(it) != 0
			n.releaseIO(it)
		}
	}
	if !aneSeen || !aneValid {
		return gpu, nil
	}
	return gpu, &connected
}
func nativeHostRegistry(t *NodeTelemetry) {
	loadNativeTelemetry()
	n := &nativeTelemetry
	registryVisit("IOAccelerator", func(entry uint32) bool {
		if v := registryProperty(entry, "PerformanceStatistics"); v != 0 {
			if u, ok := registryNumber(registryDict(v, "Device Utilization %")); ok && u <= 100 && t.GPUPercent == nil {
				p := float64(u)
				t.GPUPercent = &p
			}
			n.cfRelease(v)
		}
		if v := registryProperty(entry, "gpu-core-count"); v != 0 {
			if u, ok := registryNumber(v); ok && u > 0 && u <= 1024 && t.GPUCores == 0 {
				t.GPUCores = int(u)
			}
			n.cfRelease(v)
		}
		return true
	})
	registryVisit("H11ANEIn", func(entry uint32) bool {
		if v := registryProperty(entry, "DeviceProperties"); v != 0 {
			if u, ok := registryNumber(registryDict(v, "ANEDevicePropertyNumANECores")); ok && u > 0 && u <= 1024 && t.NPUCores == 0 {
				t.NPUCores = int(u)
			}
			n.cfRelease(v)
		}
		return true
	})
}
