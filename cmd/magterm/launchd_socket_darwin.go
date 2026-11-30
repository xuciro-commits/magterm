//go:build darwin

package main

import (
	"net"
	"os"
	"syscall"
	"unsafe"

	"github.com/ebitengine/purego"
)

// launchdListener claims a pre-bound TCP socket managed by launchd Sockets.
// When launchd owns the socket, restarting magterm serve hands the listen
// queue directly to the new process with zero ECONNREFUSED downtime.
func launchdListener(name string) (net.Listener, bool, error) {
	lib, err := purego.Dlopen("/usr/lib/libSystem.B.dylib", purego.RTLD_NOW|purego.RTLD_GLOBAL)
	if err != nil {
		return nil, false, nil
	}
	var activate func(name string, fds *unsafe.Pointer, cnt *uintptr) int32
	var cfree func(ptr unsafe.Pointer)
	purego.RegisterLibFunc(&activate, lib, "launch_activate_socket")
	purego.RegisterLibFunc(&cfree, lib, "free")

	var fdsPtr unsafe.Pointer
	var cnt uintptr
	rc := activate(name, &fdsPtr, &cnt)
	if rc != 0 || fdsPtr == nil || cnt == 0 {
		return nil, false, nil
	}
	defer cfree(fdsPtr)

	fds := unsafe.Slice((*int32)(fdsPtr), int(cnt))
	fd := int(fds[0])
	// Close any extra family FDs if launchd provided more than one.
	for i := 1; i < len(fds); i++ {
		_ = syscall.Close(int(fds[i]))
	}
	f := os.NewFile(uintptr(fd), "launchd-"+name)
	if f == nil {
		_ = syscall.Close(fd)
		return nil, false, nil
	}
	defer f.Close()
	ln, err := net.FileListener(f)
	if err != nil {
		return nil, false, err
	}
	return ln, true, nil
}
