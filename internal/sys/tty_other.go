//go:build !windows && !linux && !darwin && !freebsd && !openbsd && !netbsd && !dragonfly

package sys

import "os"

// IsTerminal tells whether f is a character device other than the null device.
func IsTerminal(f *os.File) bool {
	st, err := f.Stat()
	if err != nil || st.Mode()&os.ModeCharDevice == 0 {
		return false
	}
	n, err := os.Stat(os.DevNull)
	return err != nil || !os.SameFile(st, n)
}
