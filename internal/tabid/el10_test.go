package tabid

import (
	"errors"
	"runtime"
	"sync"
	"testing"

	"github.com/AhMunGa/simpleterm-agent-hooks/internal/sys"
)

func TestBadTmuxRPM(t *testing.T) {
	for out, want := range map[string]string{
		"tmux-3.3a-12.el10.x86_64\n":                       "tmux-3.3a-12.el10.x86_64",
		"tmux-3.3a-13.el10.x86_64":                         "tmux-3.3a-13.el10.x86_64",
		"tmux-3.3a-14.el10.aarch64\n":                      "tmux-3.3a-14.el10.aarch64",
		"tmux-3.3a-13.el10_0.x86_64\n":                     "tmux-3.3a-13.el10_0.x86_64",
		"tmux-3.3a-14.el10_1.ppc64le":                      "tmux-3.3a-14.el10_1.ppc64le",
		"tmux-3.3a-13.1.el10.x86_64":                       "tmux-3.3a-13.1.el10.x86_64",
		"tmux-3.3a-13.el10":                                "tmux-3.3a-13.el10",
		"tmux-3.3a-13.el10.alma.1.x86_64":                  "tmux-3.3a-13.el10.alma.1.x86_64",
		"  tmux-3.3a-12.el10.s390x  \r\n":                  "tmux-3.3a-12.el10.s390x",
		"tmux-3.4-1.fc40.x86_64\ntmux-3.3a-13.el10.i686\n": "tmux-3.3a-13.el10.i686",
		// Not affected.
		"tmux-3.3a-11.el10.x86_64":        "",
		"tmux-3.3a-15.el10.x86_64":        "",
		"tmux-3.3a-120.el10.x86_64":       "",
		"tmux-3.3a-1.el10.x86_64":         "",
		"tmux-3.3a-13.el9.x86_64":         "",
		"tmux-3.3a-13.el9_4.x86_64":       "",
		"tmux-3.3a-13.el100.x86_64":       "",
		"tmux-3.3a-13.el10s.x86_64":       "",
		"tmux-3.4-13.el10.x86_64":         "",
		"tmux-3.3-13.el10.x86_64":         "",
		"tmux-3.3b-13.el10.x86_64":        "",
		"tmux-plugin-3.3a-13.el10.x86_64": "",
		"xtmux-3.3a-13.el10.x86_64":       "",
		"package tmux is not installed":   "",
		"":                                "",
	} {
		if got := BadTmuxRPM(out); got != want {
			t.Errorf("%q: %q, want %q", out, got, want)
		}
	}
}

// The look is made once a process, on Linux, and a failing rpm (none, too slow) means none.
func TestTmuxCaptureRisk(t *testing.T) {
	old, oldTest := rpmQuery, sys.Testing
	t.Cleanup(func() {
		rpmQuery, sys.Testing = old, oldTest
		tmuxRisk.once, tmuxRisk.nvr = sync.Once{}, ""
	})
	sys.Testing = true
	t.Setenv("SIMPLETERM_HOOK_TEST", "1")
	n := 0
	for _, c := range []struct {
		out  string
		err  error
		want string
	}{
		{"tmux-3.3a-13.el10_0.x86_64\n", nil, "tmux-3.3a-13.el10_0.x86_64"},
		{"tmux-3.3a-15.el10.x86_64\n", nil, ""},
		{"", errors.New("exec: \"rpm\": executable file not found in $PATH"), ""},
		{"package tmux is not installed\n", errors.New("exit status 1"), ""},
	} {
		tmuxRisk.once, tmuxRisk.nvr = sync.Once{}, ""
		rpmQuery = func() (string, error) { n++; return c.out, c.err }
		if got, again := TmuxCaptureRisk(), TmuxCaptureRisk(); got != c.want || again != got {
			t.Errorf("%q %v: %q, %q", c.out, c.err, got, again)
		}
	}
	if n != 4 {
		t.Errorf("rpm asked %d times, want once each", n)
	}
	// Off Linux, outside a test, rpm is not asked.
	if runtime.GOOS != "linux" {
		sys.Testing = false
		tmuxRisk.once, tmuxRisk.nvr = sync.Once{}, ""
		rpmQuery = func() (string, error) { t.Error("rpm asked off Linux"); return "tmux-3.3a-13.el10.x86_64", nil }
		if got := TmuxCaptureRisk(); got != "" {
			t.Errorf("off Linux: %q", got)
		}
	}
}
