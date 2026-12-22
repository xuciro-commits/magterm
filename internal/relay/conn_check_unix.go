//go:build darwin || linux

package relay

import (
	"crypto/tls"
	"net"
	"syscall"

	"golang.org/x/sys/unix"
)

// isIdleStreamClosed performs a zero-consumption kernel socket check on an
// unassigned warm reverse stream before any request bytes are written.
// Because the client never transmits data on /v2/mcp-stream prior to receiving
// mcpForwardReq, any readable byte (such as a TLS close_notify alert), EOF, or
// poll hangup/error indicates the idle stream is already closed or broken.
func isIdleStreamClosed(c net.Conn) bool {
	if c == nil {
		return true
	}
	for c != nil {
		switch inner := c.(type) {
		case *bufferedConn:
			c = inner.Conn
			continue
		case *trackedConn:
			c = inner.Conn
			continue
		case *tls.Conn:
			c = inner.NetConn()
			continue
		case interface{ NetConn() net.Conn }:
			c = inner.NetConn()
			continue
		}
		break
	}
	sc, ok := c.(syscall.Conn)
	if !ok {
		return false
	}
	raw, err := sc.SyscallConn()
	if err != nil {
		return true
	}
	dead := false
	if cErr := raw.Control(func(fd uintptr) {
		pfd := []unix.PollFd{{Fd: int32(fd), Events: unix.POLLIN | unix.POLLPRI}}
		n, err := unix.Poll(pfd, 0)
		if err != nil || n <= 0 {
			return
		}
		rev := pfd[0].Revents
		if rev&(unix.POLLHUP|unix.POLLERR|unix.POLLNVAL) != 0 {
			dead = true
			return
		}
		if rev&unix.POLLIN != 0 {
			var one [1]byte
			rn, _, rerr := unix.Recvfrom(int(fd), one[:], unix.MSG_PEEK|unix.MSG_DONTWAIT)
			if rerr == nil && (rn == 0 || one[0] == 0x15 || one[0] == 0x17) {
				dead = true
				return
			}
			if rerr != nil && rerr != unix.EAGAIN && rerr != unix.EWOULDBLOCK && rerr != unix.EINTR {
				dead = true
			}
		}
	}); cErr != nil {
		return true
	}
	return dead
}
