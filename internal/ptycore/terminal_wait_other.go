//go:build !windows

package ptycore

import "errors"

func RunTerminalWait([]string) error {
	return errors.New("现场终端输入等待目前仅支持 Windows")
}
