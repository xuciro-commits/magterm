//go:build !darwin && !windows

package ptycore

func HoldSystemAwake(_ string) func() {
	return func() {}
}
