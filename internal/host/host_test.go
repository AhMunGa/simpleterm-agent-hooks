package host

import (
	"bytes"
	"runtime"
	"testing"
)

func TestRun(t *testing.T) {
	for _, a := range [][]string{nil, {"all"}, {"ports", "stats"}} {
		if code := Run(a, &bytes.Buffer{}); code != exitMisuse {
			t.Errorf("%q ends with %d", a, code)
		}
	}
	if runtime.GOOS == "windows" {
		return
	}
	var b bytes.Buffer
	if code := Run([]string{"ports"}, &b); code != exitFailed || b.Len() > 0 {
		t.Errorf("ends with %d and says %q", code, b.String())
	}
}
