//go:build !darwin

package main

import "net"

func launchdListener(string) (net.Listener, bool, error) {
	return nil, false, nil
}
