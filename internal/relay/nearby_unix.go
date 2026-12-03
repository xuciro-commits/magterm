//go:build !windows

package relay

import (
	"net"

	"golang.org/x/sys/unix"
)

func setNearbyInterface(c *net.UDPConn, i nearbyInterface) bool {
	raw, e := c.SyscallConn()
	if e != nil {
		return false
	}
	var sockErr error
	e = raw.Control(func(fd uintptr) {
		sockErr = unix.SetsockoptInet4Addr(int(fd), unix.IPPROTO_IP, unix.IP_MULTICAST_IF, [4]byte(i.ip.To4()))
		if sockErr == nil {
			sockErr = unix.SetsockoptInt(int(fd), unix.IPPROTO_IP, unix.IP_MULTICAST_TTL, 255)
		}
	})
	return e == nil && sockErr == nil
}
