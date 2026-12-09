//go:build !linux && !darwin && !windows

package sys

// Table is this system's process table.
func Table() Procs { return PS{"ps"} }
