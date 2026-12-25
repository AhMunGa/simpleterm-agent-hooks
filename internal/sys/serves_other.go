//go:build !linux && !darwin

package sys

// Windows tells of an open file only which application has it, and the BSDs were not measured.
func shown() shower { return nil }
