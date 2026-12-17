package version

import "testing"

func TestCompare(t *testing.T) {
	for _, c := range []struct {
		a, b string
		want int
		ok   bool
	}{
		{"0.16.0", "0.16.0", 0, true},
		{"0.16.0", "0.15.0", 1, true},
		{"0.9.0", "0.10.0", -1, true},
		{"1.0.0-rc.1", "1.0.0", -1, true},
		{"1.0.0-rc.10", "1.0.0-rc.2", 1, true},
		{"1.0.0-alpha", "1.0.0-alpha.1", -1, true},
		{"1.0.0-1", "1.0.0-alpha", -1, true},
		{"0.16.0+build.5", "0.16.0", 0, true},
		{"0.16", "0.16.0", 0, false},
		{"0.016.0", "0.16.0", 0, false},
		{"dev", "0.16.0", 0, false},
		{"0.16.0", "", 0, false},
	} {
		got, ok := Compare(c.a, c.b)
		if got != c.want || ok != c.ok {
			t.Errorf("Compare(%q, %q) = %d, %v; want %d, %v", c.a, c.b, got, ok, c.want, c.ok)
		}
	}
}

// A plugin's hooks run only on a program at or above what they name (main: hook <agent>@<need>).
func TestAtLeast(t *testing.T) {
	for need, want := range map[string]bool{
		Version:           true,
		"0.12.0":          true,
		"99.0.0":          false,
		Version + "-rc.1": true,
		"":                false,
		"latest":          false,
		"0.16":            false,
	} {
		if got := AtLeast(need); got != want {
			t.Errorf("AtLeast(%q) = %v, want %v", need, got, want)
		}
	}
}
