//go:build windows

package engine

import "os"

func hasInsecurePerm(_ os.FileMode) bool {
	return false
}
