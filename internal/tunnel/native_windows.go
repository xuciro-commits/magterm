//go:build windows

package tunnel

import (
	"errors"
	"magterm/internal/engine"
)

func (n *native) Available() bool { return false }
func (n *native) Start(t engine.Tunnel) error {
	return errors.New("Windows 暂不支持本地 tunnel-client 托管；可开启公网中继或受限远程 MCP URL 接入")
}
func (n *native) Stop(t engine.Tunnel) error { return nil }
func (n *native) Status(t engine.Tunnel) Status {
	return Status{State: "stopped"}
}
