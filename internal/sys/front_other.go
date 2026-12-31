//go:build !darwin && !linux && !windows

package sys

// Front tells whether process pid has its terminal (front_linux.go): not told here.
func Front(int) bool { return false }
