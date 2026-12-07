//go:build !darwin

package tcc

import (
	"errors"
	"os"
	"runtime"
)

func Inspect(_ bool) (Status, error) {
	return Status{
		Supported:           false,
		Platform:            runtime.GOOS,
		PID:                 os.Getpid(),
		ResponsiblePID:      os.Getpid(),
		FullDiskAccessState: StateUnknown,
		AccessibilityState:  StateUnknown,
		ScreenCaptureState:  StateUnknown,
	}, nil
}

func OpenSettings(_ string) (string, error) {
	return "", errors.New("仅 macOS 支持打开系统隐私与安全性设置面板")
}

func RequestItem(string) error { return errors.New("仅 macOS 支持此系统授权请求") }
