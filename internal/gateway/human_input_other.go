//go:build !darwin && !windows

package gateway

import "time"

func consoleOwnedByCurrentUser() bool {
	return false
}

func osPhysicalHumanIdle() (time.Duration, bool) {
	return 24 * time.Hour, false
}
