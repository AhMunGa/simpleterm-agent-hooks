package tabid

import (
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/AhMunGa/simpleterm-agent-hooks/internal/sys"
)

// Every way to type names the hook's own pane, holds one key and never Enter; a place without one says so.
func TestTyping(t *testing.T) {
	if sys.Windows {
		// By the agent's console, wherever it is.
		for _, tab := range []Tab{{}, {Mux: "herdr", Pane: "w1:p1"}, {Mux: "unknown"}} {
			if tab.Typing(77, time.Second) == nil || tab.Typing(0, time.Second) != nil {
				t.Errorf("%+v", tab)
			}
		}
		return
	}
	dir := t.TempDir() // (an absolute path on every system)
	for _, k := range []string{"TMUX", "TMUX_PANE", "ORCA_PANE_KEY", "ORCA_TERMINAL_HANDLE", "ORCA_CLI_COMMAND", "ORCA_CLI_BIN_DIR"} {
		t.Setenv(k, "")
	}
	tmux := map[string]string{"TMUX": "/tmp/tmux-501/default,7,0", "TMUX_PANE": "%3"}
	orca := map[string]string{"ORCA_PANE_KEY": "3:leaf", "ORCA_TERMINAL_HANDLE": "term_1", "ORCA_CLI_BIN_DIR": dir}
	with := func(m map[string]string, k, v string) map[string]string {
		out := map[string]string{k: v}
		for a, b := range m {
			if a != k {
				out[a] = b
			}
		}
		return out
	}
	for _, c := range []struct {
		name string
		tab  Tab
		env  map[string]string
		cmd  string // "": no way
		pane string
	}{
		{"tmux", Tab{Mux: "tmux", Pane: "%3"}, tmux, "tmux", "%3"},
		{"another pane than this one", Tab{Mux: "tmux", Pane: "%4"}, tmux, "", ""},
		{"herdr", Tab{Mux: "herdr", Pane: "w1:p1"}, nil, "herdr", "w1:p1"},
		{"zellij", Tab{Mux: "zellij", Pane: "terminal_2"}, nil, "zellij", "terminal_2"},
		{"orca", Tab{Mux: "orca", Pane: "leaf"}, orca, filepath.Join(dir, "orca"), "--terminal=term_1"},
		{"orca on Linux", Tab{Mux: "orca", Pane: "leaf"}, with(orca, "ORCA_CLI_COMMAND", filepath.Join(dir, "x", "orca")), filepath.Join(dir, "x", "orca"), "--terminal=term_1"},
		{"orca without a path to its own command", Tab{Mux: "orca", Pane: "leaf"}, with(orca, "ORCA_CLI_BIN_DIR", ""), "", ""},
		{"another terminal of orca", Tab{Mux: "orca", Pane: "other"}, orca, "", ""},
		{"a plain tab", Tab{}, nil, "", ""},
		{"screen", Tab{Mux: "screen"}, nil, "", ""},
		{"not known", Tab{Mux: "unknown", Pane: "x"}, tmux, "", ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			for k, v := range c.env {
				t.Setenv(k, v)
			}
			way := c.tab.Typing(77, time.Second)
			if (way != nil) != (c.cmd != "") {
				t.Fatalf("%+v", way)
			}
			if way == nil {
				return
			}
			w := way.(*byCommand)
			for _, cmd := range [][]string{w.shows, w.press(KeyOne), w.press(KeyEsc)} {
				if cmd[0] != c.cmd || !strings.Contains(strings.Join(cmd, " "), c.pane) || slices.ContainsFunc(cmd, func(a string) bool {
					return strings.ContainsAny(a, "\r\n") || strings.Contains(a, "Enter") || a == "--enter" || a == "13"
				}) {
					t.Errorf("%q", cmd)
				}
			}
		})
	}
}

// Orca's screen, and not what its terminal wrote before.
func TestOrcaScreen(t *testing.T) {
	if sys.Windows {
		t.Skip("typed into its console there (TestTyping)")
	}
	t.Setenv("ORCA_PANE_KEY", "3:leaf")
	t.Setenv("ORCA_TERMINAL_HANDLE", "term_1")
	t.Setenv("ORCA_CLI_COMMAND", filepath.Join(t.TempDir(), "orca"))
	w := Tab{Mux: "orca", Pane: "leaf"}.Typing(77, time.Second).(*byCommand)
	head := "handle: term_1\nstatus: running\nsource: screen\ncursor: 16\n\n"
	if got := w.screen(head + "a\n\nb\n"); got != "a\n\nb\n" {
		t.Errorf("%q", got)
	}
	for _, out := range []string{strings.Replace(head, "source: screen", "source: screen-unavailable", 1) + "a\n", strings.Replace(head, "source: screen", "source: stream", 1) + "source: screen\n", "a\n", ""} {
		if got := w.screen(out); got != "" {
			t.Errorf("%q gives %q", out, got)
		}
	}
}

// A tmux that a look at a pane can take down is not looked at, so no key goes there.
func TestTypingInABadTmux(t *testing.T) {
	old, oldTest := rpmQuery, sys.Testing
	forget := func() { tmuxRisk.once, tmuxRisk.nvr = sync.Once{}, "" }
	t.Cleanup(func() { rpmQuery, sys.Testing = old, oldTest; forget() })
	sys.Testing = true
	t.Setenv("SIMPLETERM_HOOK_TEST", "1")
	t.Setenv("TMUX", "/tmp/tmux-501/default,7,0")
	t.Setenv("TMUX_PANE", "%3")
	rpmQuery = func() (string, error) { return "tmux-3.3a-13.el10.x86_64\n", nil }
	forget()
	if w := (Tab{Mux: "tmux", Pane: "%3"}).Typing(77, time.Second); w != nil && !sys.Windows {
		t.Errorf("%+v", w)
	}
}
