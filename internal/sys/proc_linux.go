package sys

// Table is this system's process table.
func Table() Procs {
	if IsDir("/proc/1") {
		return ProcFS{"/proc"}
	}
	return PS{"ps"}
}
