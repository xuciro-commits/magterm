//go:build !windows

package authinit

import "os"

func openControllingTTY() (*os.File, func(), bool) {
	f, err := os.Open("/dev/tty")
	if err != nil {
		return nil, func() {}, false
	}
	st, err := f.Stat()
	if err != nil || st.Mode()&os.ModeCharDevice == 0 {
		_ = f.Close()
		return nil, func() {}, false
	}
	return f, func() { _ = f.Close() }, true
}
