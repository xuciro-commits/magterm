//go:build !darwin

package main

import "fmt"

func desktopLaunch(args []string) error {
	return fmt.Errorf("native desktop is currently available on macOS; use magterm dashboard")
}
