//go:build windows

package relay

import (
	"net"
	"syscall"
)

func setNearbyInterface(c *net.UDPConn, i nearbyInterface) bool {
	raw, e := c.SyscallConn()
	if e != nil {
		return false
	}
	var sockErr error
	e = raw.Control(func(fd uintptr) {
		h := syscall.Handle(fd)
		sockErr = syscall.SetsockoptInet4Addr(h, syscall.IPPROTO_IP, syscall.IP_MULTICAST_IF, [4]byte(i.ip.To4()))
		if sockErr == nil {
			sockErr = syscall.SetsockoptInt(h, syscall.IPPROTO_IP, syscall.IP_MULTICAST_TTL, 255)
		}
	})
	return e == nil && sockErr == nil
}
