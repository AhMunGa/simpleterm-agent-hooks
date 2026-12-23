//go:build !linux && !darwin && !windows

package sys

import "time"

// Table is this system's process table.
func Table() Procs { return PS{"ps"} }

// Booted is when this system started, zero where that is not known.
func Booted() time.Time { return time.Time{} }

// ended is not looked for here: it would take a ps for each question.
func ended(int) bool { return false }
