package sys

// Table is this system's process table.
func Table() Procs {
	if IsDir("/proc/1") {
		return ProcFS{"/proc"}
	}
	return PS{"ps"}
}

// ended: pid is over and only waits to be collected.
func ended(pid int) bool {
	_, over, ok := ProcFS{"/proc"}.stat(pid)
	return ok && over
}
