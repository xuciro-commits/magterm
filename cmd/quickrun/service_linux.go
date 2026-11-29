package main

import "errors"

func install() error {
	return errors.New("暂不支持 Linux 自动安装服务，请使用进程管理器运行 quickrun serve")
}
func uninstall() error { return errors.New("暂不支持 Linux 自动卸载服务") }
