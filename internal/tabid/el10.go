package tabid

import (
	"regexp"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/AhMunGa/simpleterm-agent-hooks/internal/sys"
)

// The tmux of Enterprise Linux 10 (RHEL, AlmaLinux, Rocky Linux) from 3.3a-12.el10 to
// 3.3a-14.el10 can abort the whole tmux server, every session in it, on capture-pane, while
// tmux -V says only "tmux 3.3a" there. Only the package's release tells, so rpm is asked.

// reBadTmux is an affected package as rpm -q names it (name-version-release.arch): 3.3a,
// release 12, 13 or 14 (a minor release such as 13.1 too) of el10, with or without an update
// mark (el10_0) or more after it (an arch, .alma). Not 3.3a-11.el10, 3.3a-15.el10, an el9
// build or 3.4.
var reBadTmux = regexp.MustCompile(`^tmux-3\.3a-(?:12|13|14)(?:\.[0-9]+)*\.el10(?:[._][A-Za-z0-9_]+)*$`)

// BadTmuxRPM reads the output of rpm -q tmux: the first package it names that can abort its
// server on capture-pane, "" for none.
func BadTmuxRPM(out string) string {
	for _, l := range strings.Split(out, "\n") {
		if l = strings.TrimSpace(l); reBadTmux.MatchString(l) {
			return l
		}
	}
	return ""
}

// rpmQuery is the output of rpm -q tmux (2 seconds at most). A variable: tests answer it.
var rpmQuery = func() (string, error) { return sys.Output(2*time.Second, Tool("rpm"), "-q", "tmux") }

var tmuxRisk struct {
	once sync.Once
	nvr  string
}

// TmuxCaptureRisk is the installed tmux package that can abort its server on capture-pane
// (BadTmuxRPM), "" when none is known: off Linux, without rpm, when rpm fails or takes too
// long, a capture-pane is as safe as anywhere. Asked once a process.
func TmuxCaptureRisk() string {
	tmuxRisk.once.Do(func() {
		if runtime.GOOS != "linux" && !sys.Test() {
			return
		}
		if out, err := rpmQuery(); err == nil {
			tmuxRisk.nvr = BadTmuxRPM(out)
		}
	})
	return tmuxRisk.nvr
}
