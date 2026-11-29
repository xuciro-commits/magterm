package main

import (
	"flag"
	"quickrun/internal/tcc"
)

func runPermissions(args []string) error {
	f := flag.NewFlagSet("permissions", flag.ContinueOnError)
	req := f.Bool("request", false, "触发原生 macOS 权限申请弹窗（辅助功能与屏幕录制）")
	if e := f.Parse(args); e != nil {
		return e
	}
	st, err := tcc.Inspect(*req)
	if err != nil {
		return err
	}
	return printJSON(st)
}
