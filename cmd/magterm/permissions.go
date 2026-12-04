package main

import (
	"flag"
	"strings"

	"magterm/internal/tcc"
)

func runPermissions(args []string) error {
	f := flag.NewFlagSet("permissions", flag.ContinueOnError)
	req := f.Bool("request", false, "触发原生 macOS 权限申请弹窗（仅限辅助功能与屏幕录制）")
	openItem := f.String("open", "", "打开指定 macOS 系统设置隐私面板（full_disk_access | accessibility | screen_capture）")
	if e := f.Parse(args); e != nil {
		return e
	}
	st, err := tcc.Inspect(*req)
	if err != nil {
		return err
	}
	if target := strings.TrimSpace(*openItem); target != "" {
		url, oErr := tcc.OpenSettings(target)
		if oErr != nil {
			return oErr
		}
		st.OpenedSettingsURL = url
	}
	return printJSON(st)
}
