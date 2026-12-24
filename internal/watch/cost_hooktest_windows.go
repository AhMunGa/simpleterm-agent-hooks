//go:build hooktest

package watch

import (
	"syscall"
	"time"
)

func ownTime() time.Duration {
	var c, e, k, u syscall.Filetime
	h, _ := syscall.GetCurrentProcess()
	_ = syscall.GetProcessTimes(h, &c, &e, &k, &u)
	return time.Duration((int64(k.HighDateTime)<<32 + int64(k.LowDateTime) + int64(u.HighDateTime)<<32 + int64(u.LowDateTime)) * 100)
}
