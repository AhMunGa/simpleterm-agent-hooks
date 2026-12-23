package tabid

import (
	"encoding/json"
	"slices"
	"strings"
	"time"

	"github.com/AhMunGa/simpleterm-agent-hooks/internal/sys"
)

// Where a session began, and whether a person is at it (if/session-alerts-hook#places).

// Sign says who gave a session its prompt.
type Sign int

const (
	Nobody Sign = -1 // an agent, a script; or the app, which chooses its own tabs' sessions
	Untold Sign = 0  // nothing says
	Person Sign = 1
)

// Began tells of a session in no multiplexer where it began: "terminal", a terminal window of this
// machine; "ssh", another SSH login than the app's; "" for the app's own tab and where nothing says.
// sign is what that says of a prompt that came just now; in a multiplexer, whether somebody has the
// pane in front (Tab.FrontNow tells it where that takes a question of its own).
func (l *Look) Began(t Tab) (at string, sign Sign) {
	o := l.d.origin()
	if o.Headless || o.Under != "" {
		return "", Nobody
	}
	if at, sign = l.began(t); o.Driven {
		sign = min(sign, Untold)
	}
	return at, sign
}

func (l *Look) began(t Tab) (at string, sign Sign) {
	switch {
	case t.Mux == "orca":
		// The user opens its terminals in its window; nothing more is told.
		return "", Person
	case t.Daemon && t.TUI > 0:
		// Whether that one gave the prompt is not told.
		if at, _ = l.d.holder(t.TUI); at == "script" {
			at = ""
		}
		return at, t.Front
	case t.Mux != "" || t.Daemon || t.St == "c":
		return "", t.Front
	case t.St == "a":
		return "", Nobody
	}
	pid := l.d.self
	if l.d.in.OC2 && l.d.in.Pid > 0 {
		pid = l.d.in.Pid
	}
	switch at, talks := l.d.holder(pid); {
	case at == "script":
		return "", Nobody
	case at == "terminal", at == "ssh" && talks:
		return at, Person
	default:
		return at, Untold
	}
}

// terminals start the command names of programs that open a terminal window, in lower case; Linux
// cuts a name after 15 bytes.
var terminals = []string{"terminal", "iterm", "ghostty", "kitty", "alacritty", "wezterm", "warp", "hyper", "tabby", "cmux", "code",
	"cursor", "windsurf", "zed", "gnome-terminal", "kgx", "ptyxis", "konsole", "yakuake", "xterm", "urxvt", "rxvt", "foot", "tilix",
	"terminator", "guake", "xfce4-terminal", "mate-terminal", "lxterminal", "qterminal", "deepin-terminal", "windowsterminal", "openconsole",
	"mintty", "explorer"}

// scripts start the command names of programs that run a script, and so open a terminal nobody is at.
var scripts = []string{"python", "ruby", "perl", "expect", "unbuffer", "tclsh", "script", "php"}

func startsAny(s string, names []string) bool {
	for _, n := range names {
		if strings.HasPrefix(s, n) {
			return true
		}
	}
	return false
}

// holder is what opened the terminal that agent process pid runs in, by the command names and arguments of the
// processes above it: "terminal", "ssh", "script", "" for a program that is none of them. talks:
// a shell that reads its commands from that terminal is between.
func (d *detector) holder(pid int) (at string, talks bool) {
	p, ok := d.p.Get(pid)
	if pid == 0 || !ok {
		return "", false
	}
	tty, shell := d.p.TTY(pid), false
	for k := 0; k < 30; k++ {
		if pid = p.Ppid; pid <= 1 || pid == d.top {
			return "", talks
		}
		if p, ok = d.p.Get(pid); !ok {
			return "", talks
		}
		b := strings.ToLower(strings.TrimPrefix(sys.Base(p.Comm), "-"))
		words := strings.Fields(d.p.Args(pid))
		switch {
		case strings.HasPrefix(b, "sshd"):
			return "ssh", talks
		case b == "login":
			// A terminal of macOS starts its shell through it, whatever it is called; so does a console.
			return "terminal", talks
		case agents[b]: // the agent's own launcher
		case shells[b]:
			shell = true
			talks = talks || prompts(b, words)
		case runtimes[b] || startsAny(b, scripts):
			// One in the agent's own terminal, or right above it, started it there (npx, a wrapper).
			if tty != "" && d.p.TTY(pid) == tty || tty == "" && !shell {
				continue
			}
			// The terminals of VS Code's server, and those written in Python.
			if strings.Contains(strings.Join(words, " "), "--type=ptyHost") || len(words) > 1 && startsAny(strings.ToLower(sys.Base(words[1])), terminals) {
				return "terminal", talks
			}
			return "script", talks
		case startsAny(b, terminals):
			return "terminal", talks
		}
	}
	return "", talks
}

// prompts tells whether a shell (its command name, its words) reads its commands from its terminal:
// it was given no command and no file.
func prompts(name string, words []string) bool {
	words = words[min(1, len(words)):]
	switch name {
	case "cmd":
		return !slices.ContainsFunc(words, func(w string) bool { return strings.EqualFold(w, "/c") })
	case "powershell", "pwsh":
		for _, w := range words {
			switch w = strings.ToLower(w); {
			case w == "-noexit":
				return true
			case strings.HasPrefix(w, "-c"), strings.HasPrefix(w, "-f"), strings.HasPrefix(w, "-enc"):
				return false // -Command, -File, -EncodedCommand
			}
		}
		return true
	}
	for _, w := range words {
		if !strings.HasPrefix(w, "-") || !strings.HasPrefix(w, "--") && strings.Contains(w, "c") {
			return false // a script; -c, -lc
		}
	}
	return true
}

// FrontNow tells whether somebody has the hook's own pane in front, as a prompt came just now. An
// agent gives a prompt to a worker in a pane nobody looks at. herdr is asked only here, for a
// prompt: it takes some 20 ms.
func (t Tab) FrontNow() Sign {
	if k := kindOf(t.Mux); t.Front == Untold && t.Pane != "" && k != nil && k.front != nil {
		return k.front(t.Pane)
	}
	return t.Front
}

// signOf is Person for yes.
func signOf(yes bool) Sign {
	if yes {
		return Person
	}
	return Nobody
}

// tmuxFront reads list-clients, <pid>:<session>:<time of its last key>:<the pane it has in front> for
// each client. A key of the user's moves the time, send-keys moves none (3.8a, measured). With the pane
// in front and no key just now nothing is told: a client in control mode (iTerm2) keeps the time it
// came at, and an agent started with its first prompt takes some seconds to run a hook.
func tmuxFront(out, pane string, now int64) Sign {
	known, front := strings.TrimSpace(out) == "", false
	for _, l := range strings.Split(out, "\n") {
		f := strings.Split(l, ":")
		if len(f) != 4 {
			continue
		}
		known = true
		if f[3] != pane {
			continue
		}
		front = true
		if t, ok := sys.Uint(f[2]); ok && now-t <= 5 {
			return Person
		}
	}
	if known && !front {
		return Nobody
	}
	return Untold
}

// herdrFront asks herdr (0.9.5, measured: a tab opened with --no-focus has no focused pane).
func herdrFront(pane string) Sign {
	out, err := sys.Output(time.Second, Tool("herdr"), "pane", "get", pane)
	if err != nil {
		return Untold
	}
	return herdrFocused(out)
}

func herdrFocused(out string) Sign {
	var r struct {
		Result struct {
			Pane struct {
				Focused *bool `json:"focused"`
			} `json:"pane"`
		} `json:"result"`
	}
	if json.Unmarshal([]byte(out), &r) != nil || r.Result.Pane.Focused == nil {
		return Untold
	}
	return signOf(*r.Result.Pane.Focused)
}

// zellijFront reads list-clients: a line for each client, its id, the pane it has in front and what
// runs there.
func zellijFront(out, pane string) Sign {
	for _, l := range strings.Split(out, "\n") {
		if f := strings.Fields(l); len(f) > 1 && f[1] == pane {
			return Person
		}
	}
	return Nobody
}
