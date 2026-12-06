//go:build !windows

package ptycore

import "errors"

func AttachVisiblePTY(LocalPTY, func(InteractionEvent)) (LocalPTY, error) {
	return nil, errors.New("此平台尚不支持现场可见终端")
}
func RunVisibleTerminalView() error { return errors.New("此平台尚不支持现场可见终端") }
