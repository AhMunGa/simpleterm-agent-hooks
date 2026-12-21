// Package version names the release of this binary. The plugins' manifests name their own version, never above it.
package version

import (
	"regexp"
	"strconv"
	"strings"
)

// Version is the release. tests/run_tests.py checks the manifests against it.
const Version = "0.18.0"

var semver = regexp.MustCompile(`^(0|[1-9][0-9]{0,8})\.(0|[1-9][0-9]{0,8})\.(0|[1-9][0-9]{0,8})(?:-([0-9A-Za-z.-]+))?(?:\+[0-9A-Za-z.-]+)?$`)

// AtLeast tells whether this program is need or newer: what a plugin names in
// hook <agent>@<need>. A need that is no SemVer version is never met.
func AtLeast(need string) bool {
	o, ok := Compare(Version, need)
	return ok && o >= 0
}

// Compare orders two SemVer versions: -1, 0 or 1, ok false when either is none.
// Pre-releases sort below their release and compare as SemVer 2.0 §11 says; build
// metadata counts for nothing.
func Compare(a, b string) (int, bool) {
	x, y := semver.FindStringSubmatch(a), semver.FindStringSubmatch(b)
	if x == nil || y == nil {
		return 0, false
	}
	for k := 1; k <= 3; k++ {
		p, _ := strconv.Atoi(x[k])
		q, _ := strconv.Atoi(y[k])
		if p != q {
			return sign(p - q), true
		}
	}
	switch {
	case x[4] == y[4]:
		return 0, true
	case x[4] == "":
		return 1, true
	case y[4] == "":
		return -1, true
	}
	return pre(strings.Split(x[4], "."), strings.Split(y[4], ".")), true
}

// pre: piece by piece, numbers as numbers and below any other text, other text in
// ASCII order; with every piece equal so far, fewer pieces sort lower.
func pre(x, y []string) int {
	for k := 0; k < len(x) && k < len(y); k++ {
		p, perr := strconv.Atoi(x[k])
		q, qerr := strconv.Atoi(y[k])
		switch {
		case perr == nil && qerr == nil && p != q:
			return sign(p - q)
		case perr == nil && qerr != nil:
			return -1
		case perr != nil && qerr == nil:
			return 1
		case perr != nil && x[k] != y[k]:
			return strings.Compare(x[k], y[k])
		}
	}
	return sign(len(x) - len(y))
}

func sign(n int) int {
	switch {
	case n < 0:
		return -1
	case n > 0:
		return 1
	}
	return 0
}
