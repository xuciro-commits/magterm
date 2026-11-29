package tunnel

import (
	"errors"
	"quickrun/internal/engine"
)

func (n *native) Available() bool { return false }
func (n *native) Start(t engine.Tunnel) error {
	return errors.New("当前版本仅支持 macOS 隧道服务")
}
func (n *native) Stop(t engine.Tunnel) error { return nil }
func (n *native) Status(t engine.Tunnel) Status {
	return Status{State: "stopped"}
}
