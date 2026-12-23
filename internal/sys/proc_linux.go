package sys

import (
	"strings"
	"time"
)

// Table is this system's process table.
func Table() Procs {
	if IsDir("/proc/1") {
		return ProcFS{"/proc"}
	}
	return PS{"ps"}
}

// Booted is when this system started, zero where that is not known.
func Booted() (t time.Time) {
	s, _ := Read("/proc/stat")
	Lines(s, func(l string) {
		if v, ok := strings.CutPrefix(l, "btime "); ok {
			if n, ok := Uint(strings.TrimSpace(v)); ok {
				t = time.Unix(n, 0)
			}
		}
	})
	return t
}

// ended: pid is over and only waits to be collected.
func ended(pid int) bool {
	_, over, ok := ProcFS{"/proc"}.stat(pid)
	return ok && over
}
