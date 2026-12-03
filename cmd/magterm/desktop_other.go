//go:build !darwin && !windows

package main

import "fmt"

func desktopLaunch(args []string) error {
	return fmt.Errorf("native desktop is currently available on macOS and Windows; use magterm dashboard")
}
