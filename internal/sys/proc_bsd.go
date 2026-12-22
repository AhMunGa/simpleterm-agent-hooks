//go:build !linux && !darwin && !windows

package sys

// Table is this system's process table.
func Table() Procs { return PS{"ps"} }

// ended is not looked for here: it would take a ps for each question.
func ended(int) bool { return false }
