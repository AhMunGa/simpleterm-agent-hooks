//go:build !linux && !darwin && !windows

package watch

// The BSDs' kqueue takes an open file for every file: the app looks at its beat there.
func newEars() (ears, error)      { return nil, errSystem }
func trusted(string) bool         { return false }
func foreign(string, string) bool { return false }
func samePath(a, b string) bool   { return a == b }
func composed(path string) string { return path }
