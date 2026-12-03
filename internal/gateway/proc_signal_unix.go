//go:build !windows

package gateway

import (
	"os/exec"
	"syscall"
)

func setDetachedGatewayCmd(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
}

func setFullyDetachedCleanerCmd(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
}

func defaultSignalTermProcess(pid int) error {
	return syscall.Kill(pid, syscall.SIGTERM)
}
