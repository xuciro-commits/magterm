package main

import "errors"

func install() error {
	return errors.New("Linux service installation is not implemented; run quickrun serve under your supervisor")
}
func uninstall() error { return errors.New("Linux service installation is not implemented") }
