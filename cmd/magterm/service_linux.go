package main

import "errors"

func install() error {
	return errors.New("暂不支持 Linux 自动安装服务，请使用进程管理器运行 magterm serve")
}
func uninstall() error { return errors.New("暂不支持 Linux 自动卸载服务") }

func reload() error {
	return errors.New("请使用当前 Linux 进程管理器重启 magterm serve；无需重新接入 MCP")
}
