//go:build !darwin && !linux

package relay

import "net"

func isIdleStreamClosed(c net.Conn) bool {
	return c == nil
}
