//go:build !windows

package main

import (
	"os"
	"os/exec"
	"runtime"
	"syscall"
)

func setDetachedDaemonCmd(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
}

func daemonNotifySignals() []os.Signal {
	return []os.Signal{os.Interrupt, syscall.SIGTERM}
}

func openBrowserURL(u string) error {
	if runtime.GOOS == "darwin" {
		return exec.Command("open", u).Run()
	}
	return exec.Command("xdg-open", u).Run()
}
