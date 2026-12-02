//go:build !darwin

package gateway

import "time"

func osPhysicalHumanIdle() (time.Duration, bool) {
	return 24 * time.Hour, false
}
