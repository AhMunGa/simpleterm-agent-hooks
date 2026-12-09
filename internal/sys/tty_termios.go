//go:build linux || darwin || freebsd || openbsd || netbsd || dragonfly

package sys

import (
	"os"
	"syscall"
	"unsafe"
)

// IsTerminal tells whether f is a terminal: one that answers a request for its settings.
func IsTerminal(f *os.File) bool {
	var t syscall.Termios
	_, _, e := syscall.Syscall(syscall.SYS_IOCTL, f.Fd(), termiosRead, uintptr(unsafe.Pointer(&t)))
	return e == 0
}
