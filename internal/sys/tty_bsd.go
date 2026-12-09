//go:build darwin || freebsd || openbsd || netbsd || dragonfly

package sys

import "syscall"

const termiosRead = syscall.TIOCGETA
