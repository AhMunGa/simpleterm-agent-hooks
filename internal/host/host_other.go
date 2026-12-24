//go:build !windows

package host

import "io"

// The app reads other systems with their own tools, which cost little.
func ports(io.Writer) bool { return false }
func stats(io.Writer) bool { return false }
