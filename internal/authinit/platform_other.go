//go:build !darwin && !windows && !linux

package authinit

import "errors"

func probe() []Item {
	return []Item{{ID: "desktop_session", Title: "桌面授权", State: "unknown", Required: true, Detail: "当前平台没有原生授权探针"}}
}
func verifyItem(Item) bool { return false }
func requestPermission(string) error {
	return errors.New("当前平台不支持原生系统授权申请")
}

func desktopSessionState() string { return "unsupported" }
