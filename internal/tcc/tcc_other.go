//go:build !darwin

package tcc

import (
	"os"
	"runtime"
)

func Inspect(_ bool) (Status, error) {
	return Status{
		Supported:      false,
		Platform:       runtime.GOOS,
		PID:            os.Getpid(),
		ResponsiblePID: os.Getpid(),
	}, nil
}
