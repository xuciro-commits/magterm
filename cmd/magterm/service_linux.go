package main

import (
	"context"
	"errors"
)

func install() error {
	return errors.New("暂不支持 Linux 自动安装服务，请使用进程管理器运行 magterm serve")
}
func runUninstall(_ []string) error { return uninstall() }

func uninstall() error { return errors.New("暂不支持 Linux 自动卸载服务") }

func reload() error {
	return errors.New("请使用当前 Linux 进程管理器重启 magterm serve；无需重新接入 MCP")
}

func ensureLocalDaemon(context.Context, string) error {
	return errors.New("本机网关未运行，请启动 magterm serve")
}

func healthzOK(context.Context, string, string) bool { return false }

func spawnUpgradeWatchdog(string, string, string, string) {}
