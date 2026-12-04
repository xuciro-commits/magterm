//go:build !windows

package engine

import "os"

func hasInsecurePerm(mode os.FileMode) bool {
	return mode.Perm()&0077 != 0
}
