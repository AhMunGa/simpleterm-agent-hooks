// Package tabid tells which terminal tab a hook runs for (SimpleTerm
// if/hook-tab-identity). The app gives every shell channel a marker
// (LC_SIMPLETERM_TAB); Detect says whether the hook can trust the one it sees.
package tabid

import (
	"encoding/json"
	"os"
	"os/user"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/AhMunGa/simpleterm-agent-hooks/internal/sys"
	"github.com/AhMunGa/simpleterm-agent-hooks/internal/wire"
)

const marker = "LC_SIMPLETERM_TAB"

// Input is what the rules need to know of the event.
type Input struct {
	Agent, RawSID string
	// Script: a command of no agent (simpleterm notify or ask, the doctor's test). The agent
	// whose session runs it, if any, says which of its rules hold (if/event-v2#script).
	Script bool
	// OpenCode 2.x: its service's environment is not a tab's. Claims is what its
	// TUIs told: "one" (the hook has that TUI's environment), "many" (N of them
	// with the markers Cl) or "" (none).
	OC2    bool
	Claims string
	// Pid is the TUI of Claims "one".
	Pid int
	N   string
	Cl  string
}

// Tab is the multiplexer fields, the tab field, and what the session record
// needs (if/session-record#scope).
type Tab struct {
	Mux, Pane, MSess, MSock string
	St, Tm, Why             string
	N                       int // -1: not counted
	// Front: somebody has the pane in front as this event comes (FrontNow).
	Front Sign
	Cl    []string
	// The hook runs in Codex's daemon; a TUI of the session was looked at; its
	// environment has a well-formed marker; the multiplexer it runs in; it is
	// tied to the session by its arguments.
	Daemon, Judged, Bound bool
	// Many: the agent's process runs several sessions (any app-server of Codex's, an editor's too).
	Many bool
	BMux string
	Tied bool
	TUI  int // that one's process, where it is in no multiplexer and no tab of the app
}

// Tool is a multiplexer's command: its name, in tests the stand-in.
func Tool(name string) string {
	if b := os.Getenv("SIMPLETERM_HOOK_TEST_IDBIN"); b != "" && b != "none" && sys.Test() {
		return filepath.Join(b, name)
	}
	return name
}

// MarkOK is the form of if/hook-tab-identity#marker.
func MarkOK(v string) bool {
	r, ok := strings.CutPrefix(v, "st1-")
	return ok && wire.IsHex(r, 16)
}

type detector struct {
	in         Input
	p          sys.Procs
	off        bool
	tmux       string
	proc, root string
	start      int
	top        int // the tests' own process: the walks up end below it
	env        func(string) string
	home       string // the account's, whatever HOME says
	t          Tab
	org        *Origin
	self       int // the agent's process, 0 when none was found
}

// Look is a hook run's look at other processes: the agent that runs the hook (Origin) and its
// tab (Detect), each process read once.
type Look struct{ d detector }

// Open starts the look of this run. The tests set SIMPLETERM_HOOK_TEST_IDBIN=none (no look at
// another process, honored always) or, with SIMPLETERM_HOOK_TEST=1, a folder of stand-ins: ps,
// tmux, proc/ and root/, with IDPPID the hook's parent among them. With real processes,
// SIMPLETERM_HOOK_TEST_IDTOP is the tests' own process: the walks up end below it, where the
// processes of the machine that runs the tests are.
func Open() *Look {
	l := &Look{detector{tmux: "tmux", proc: "/proc", start: os.Getppid(), env: os.Getenv}}
	d := &l.d
	switch b := os.Getenv("SIMPLETERM_HOOK_TEST_IDBIN"); {
	case b == "":
		d.p = sys.Table()
	case b != "none" && sys.Test():
		d.tmux, d.proc, d.root = filepath.Join(b, "tmux"), filepath.Join(b, "proc"), filepath.Join(b, "root")
		d.p = standIn{sys.ProcFS{Dir: d.proc}, sys.PS{Cmd: filepath.Join(b, "ps")}, sys.IsDir(filepath.Join(d.proc, "1"))}
		if n, ok := sys.Uint(sys.TestEnv("IDPPID")); ok {
			d.start = int(n)
		}
	default:
		d.off, d.p = true, sys.NoProcs{}
	}
	if n, ok := sys.Uint(sys.TestEnv("IDTOP")); ok {
		d.top = int(n)
	}
	if !d.off {
		d.p = newMemo(d.p)
	}
	return l
}

// Origin is what the hook's ancestors tell of the agent that runs it.
func (l *Look) Origin() Origin { return l.d.origin() }

// Agent is the process of the session's agent, known by its name: what stands between the hook and it
// (a shell, a helper of the agent's) ends with the hook. 0 where none was found, and for a host that
// serves several sessions (of Codex's servers Tab.Many tells it).
func (l *Look) Agent() int {
	if l.d.origin().Host {
		return 0
	}
	return l.d.self
}

// Server is the process of the agent that runs the hook, also of one that serves many sessions. 0 where none was found.
func (l *Look) Server() int {
	l.d.origin()
	return l.d.self
}

// Runs tells whether process pid is that agent's, by the name it is known by here.
func (l *Look) Runs(agent string, pid int) bool {
	p, ok := l.d.p.Get(pid)
	if !ok {
		return false
	}
	name, _ := l.d.agent(p)
	return family(name) == agent
}

// Detect applies if/hook-tab-identity#rules.
func (l *Look) Detect(in Input) Tab {
	d := &l.d
	d.in, d.t = in, Tab{}
	if u, err := user.Current(); err == nil {
		d.home = u.HomeDir
	}
	d.run()
	return d.t
}

// memo keeps what was read of a process for the rest of the run: the walks up from the
// hook (its agent, a multiplexer) read the same ancestors, and on the BSDs every read is a
// ps.
type memo struct {
	sys.Procs
	mu   sync.Mutex // relays are asked side by side, and each asks who lives
	got  map[int]memoProc
	args map[int]string
}

type memoProc struct {
	p  sys.Proc
	ok bool
}

func newMemo(p sys.Procs) *memo {
	return &memo{Procs: p, got: map[int]memoProc{}, args: map[int]string{}}
}

func (m *memo) Get(pid int) (sys.Proc, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if g, ok := m.got[pid]; ok {
		return g.p, g.ok
	}
	p, ok := m.Procs.Get(pid)
	m.got[pid] = memoProc{p, ok}
	return p, ok
}

func (m *memo) Args(pid int) string {
	m.mu.Lock()
	defer m.mu.Unlock()
	if a, ok := m.args[pid]; ok {
		return a
	}
	a := m.Procs.Args(pid)
	m.args[pid] = a
	return a
}

// standIn is the tests' process table: their proc/ first, then their ps.
type standIn struct {
	fs sys.ProcFS
	ps sys.PS
	fl bool // proc/ is a whole one
}

func (s standIn) Get(pid int) (sys.Proc, bool) {
	if p, ok := s.fs.Get(pid); ok {
		return p, true
	}
	return s.ps.Get(pid)
}
func (s standIn) Args(pid int) string {
	if a := s.fs.Args(pid); a != "" {
		return a
	}
	return s.ps.Args(pid)
}
func (s standIn) TTY(pid int) string {
	if s.fl {
		return s.fs.TTY(pid)
	}
	return s.ps.TTY(pid)
}
func (s standIn) Env(pid int, name string) (string, bool) {
	if s.fl {
		return s.fs.Env(pid, name)
	}
	return s.ps.Env(pid, name)
}
func (s standIn) Named(name string) []int {
	if s.fl {
		return s.fs.Named(name)
	}
	return s.ps.Named(name)
}

func only(v string, max int, extra string) string {
	if len(v) > max {
		return ""
	}
	for i := 0; i < len(v); i++ {
		c := v[i]
		if (c < '0' || c > '9') && (c < 'A' || c > 'Z') && (c < 'a' || c > 'z') && strings.IndexByte(extra, c) < 0 {
			return ""
		}
	}
	return v
}

// kind is one multiplexer whose panes the hook names.
type kind struct {
	name string
	// vars reads the variables it gives its panes: the pane, its session and its server's
	// socket, and false where they are not there.
	vars func(env func(string) string) (pane, sess, sock string, ok bool)
	// server tells its server from its other processes of the same command name.
	server func(d *detector, pid int) bool
	// clients counts the tabs that look at the pane; nil: none is looked for.
	clients func(d *detector)
	// screen is the command that prints the bottom of the hook's own pane, nil where none does. Only for a window
	// that nothing tells of in a form (Codex's plan question). every is how often a command of it may run.
	screen func(pane string) []string
	// told is the command that prints what the agent in a pane told the multiplexer of itself, in a form of a
	// terminal's protocol that it keeps (OSC 7501, 9;4), and says reads it (Tab.Told); nil where it keeps none.
	told  func(pane string) []string
	says  func(out, pane, app string) (Said, bool)
	every time.Duration
	// front asks whether somebody has the pane in front, where clients does not tell it (Tab.Front).
	front func(pane string) Sign
}

// kinds are the multiplexers in the order that decides when the ancestors do not: herdr
// (0.9.5, measured) drops the variables of tmux and screen from its panes, so with both a
// tmux or screen was started inside a herdr pane and is the nearer one. (Set in init: their
// functions read it.)
var kinds []kind

func init() {
	kinds = []kind{
		{
			name: "tmux",
			vars: func(env func(string) string) (string, string, string, bool) {
				sock, _, _ := strings.Cut(env("TMUX"), ",")
				return env("TMUX_PANE"), "", sock, env("TMUX") != ""
			},
			// The server is "tmux: server" on Linux; on macOS it keeps the command line of the
			// client that started it (measured, tmux 3.6a), so a tmux process with no terminal
			// is the server.
			server: func(d *detector, pid int) bool { return d.p.TTY(pid) == "" },
			clients: func(d *detector) {
				sock, _, _ := strings.Cut(d.env("TMUX"), ",")
				d.tmuxClients(sock, d.env("TMUX_PANE"))
			},
			screen: func(pane string) []string {
				sock, _, _ := strings.Cut(os.Getenv("TMUX"), ",")
				if sock == "" || os.Getenv("TMUX_PANE") != pane {
					return nil
				}
				return []string{Tool("tmux"), "-u", "-S", sock, "capture-pane", "-p", "-t", pane}
			},
			told: func(pane string) []string {
				sock, _, _ := strings.Cut(os.Getenv("TMUX"), ",")
				if sock == "" || os.Getenv("TMUX_PANE") != pane {
					return nil
				}
				return []string{Tool("tmux"), "-S", sock, "display-message", "-p", "-t", pane, "#{pane_pb_state}"}
			},
			says:  tmuxSaid,
			every: time.Second,
		},
		{
			name: "screen",
			vars: func(env func(string) string) (string, string, string, bool) {
				return "", "", "", env("STY") != ""
			},
			server: func(d *detector, pid int) bool { return strings.HasPrefix(d.p.Args(pid), "SCREEN") },
		},
		{
			name: "herdr",
			vars: func(env func(string) string) (string, string, string, bool) {
				return env("HERDR_PANE_ID"), env("HERDR_SESSION"), "", env("HERDR_ENV") == "1" && env("HERDR_PANE_ID") != ""
			},
			server:  func(d *detector, pid int) bool { sub, _ := d.herdrArgs(pid); return sub == "server" },
			clients: func(d *detector) { d.herdrClients(d.env("HERDR_SESSION")) },
			screen: func(pane string) []string {
				return []string{Tool("herdr"), "pane", "read", pane, "--source", "visible", "--format", "text"}
			},
			every: 2 * time.Second,
			front: herdrFront,
		},
		{
			// Zellij (0.46.1, measured) gives a pane its number and its session's name and id. The
			// name is the one the session had when the pane opened; the id stays through a rename,
			// and Zellij's own commands take it from this environment. A Zellij before the id has
			// the name alone.
			name: "zellij",
			vars: func(env func(string) string) (string, string, string, bool) {
				pane := ""
				if _, ok := sys.Uint(env("ZELLIJ_PANE_ID")); ok {
					pane = "terminal_" + env("ZELLIJ_PANE_ID")
				}
				sess := env("ZELLIJ_SESSION_ID")
				if sess == "" {
					sess = env("ZELLIJ_SESSION_NAME")
				}
				return pane, sess, "", env("ZELLIJ") != ""
			},
			server:  func(d *detector, pid int) bool { return hasWord(d.p.Args(pid), "--server") },
			clients: (*detector).zellijClients,
			// No screen: dump-screen prints where the user has scrolled to, without the lines
			// below (with --full too), and nothing says that a pane is scrolled. What is not on
			// it may still be there. What an agent told of itself stands there either way.
			told:  func(string) []string { return []string{Tool("zellij"), "action", "list-panes", "--json", "--all"} },
			says:  zellijSaid,
			every: 2 * time.Second,
		},
		{
			// Orca (1.4.316, measured) names a pane by its tab and its leaf in one key, too long for
			// the field: the leaf alone is an id of its own. A chat has such a key too and no
			// terminal. No client is looked for (Orca's terminals are seen in Orca) and no screen.
			name: "orca",
			vars: func(env func(string) string) (string, string, string, bool) {
				_, leaf, ok := strings.Cut(env("ORCA_PANE_KEY"), ":")
				return leaf, "", "", ok && leaf != ""
			},
			// Its terminals run below a process of their own, its chats below Orca itself.
			server: func(d *detector, pid int) bool {
				a := d.p.Args(pid)
				for _, s := range [...]string{"/daemon-entry.js ", "/orcad-server.js", "/orcad.js", "/Orca.app/Contents/MacOS/Orca"} {
					if strings.Contains(a, s) {
						return true
					}
				}
				// Linux: the app is orca-ide (orca is the GNOME screen reader), its server alone orcad.
				p, _, _ := strings.Cut(a, " ")
				b := sys.Base(p)
				return b == "orca-ide" || b == "orcad"
			},
		},
	}
}

func kindOf(name string) *kind {
	for k := range kinds {
		if kinds[k].name == name {
			return &kinds[k]
		}
	}
	return nil
}

// MuxName is v when it names a multiplexer of an event's mux field, else "".
func MuxName(v string) string {
	if v == "unknown" || kindOf(v) != nil {
		return v
	}
	return ""
}

// ScreenCmd is the command that prints the bottom of the hook's own pane, and how
// often it may run; nil where there is none.
func (t Tab) ScreenCmd() ([]string, time.Duration) {
	k := kindOf(t.Mux)
	if t.Pane == "" || k == nil || k.screen == nil {
		return nil, 0
	}
	return k.screen(t.Pane), k.every
}

// ToldCmd is the command whose output Told reads, and how often it may run; nil where the
// multiplexer keeps nothing its agents say of themselves (herdr 0.9.5: its own word of an agent is read off
// the screen).
func (t Tab) ToldCmd() ([]string, time.Duration) {
	k := kindOf(t.Mux)
	if t.Pane == "" || k == nil || k.told == nil {
		return nil, 0
	}
	return k.told(t.Pane), k.every
}

// Said is what an agent told the multiplexer of itself: that it waits for the user, and its words, where that
// keeps them.
type Said struct {
	Waits bool
	Msg   string
}

// Told reads the output of ToldCmd for agent app; false where it tells nothing. What an agent said that was
// killed stays: it counts only for one that runs.
func (t Tab) Told(out, app string) (Said, bool) {
	k := kindOf(t.Mux)
	if k == nil || k.says == nil {
		return Said{}, false
	}
	return k.says(out, t.Pane, app)
}

// tmuxSaid reads a pane's progress (OSC 9;4), which tmux keeps since 3.7 (an older one prints an empty line).
// "paused" is what the protocol has for a program that waits [measured on 3.8a: Antigravity CLI 1.6.5 sets it
// for each window of its own and takes it back with the answer].
func tmuxSaid(out, _, _ string) (Said, bool) {
	state := strings.TrimSpace(out)
	return Said{Waits: state == "paused"}, state != ""
}

// zellijSaid reads Zellij's list of panes (0.46.1, measured) for what app says of itself in this one (OSC
// 7501); false for a list without the pane.
func zellijSaid(out, pane, app string) (Said, bool) {
	var panes []struct {
		ID     int64 `json:"id"`
		Plugin bool  `json:"is_plugin"`
		Status []struct {
			App   string  `json:"app"`
			ID    *string `json:"id"`
			State string  `json:"state"`
			Msg   string  `json:"msg"`
		} `json:"program_status"`
	}
	if json.Unmarshal([]byte(out), &panes) != nil {
		return Said{}, false
	}
	for _, p := range panes {
		if p.Plugin || "terminal_"+strconv.FormatInt(p.ID, 10) != pane {
			continue
		}
		for _, s := range p.Status {
			// One with an id is a part of the program's own (a sub-agent).
			if s.App == app && s.ID == nil {
				return Said{strings.EqualFold(s.State, "blocked"), s.Msg}, true
			}
		}
		return Said{}, true
	}
	return Said{}, false
}

func hasWord(args, w string) bool {
	for _, f := range strings.Fields(args) {
		if f == w {
			return true
		}
	}
	return false
}

// mux names the multiplexer by the hook's variables. With those of several (one was started
// inside a pane of the other), near, the nearest server above the hook, says which; where
// that is not known, the order of kinds, but beside Zellij and Orca nothing does: tmux, screen,
// Zellij and Orca each leave the others' variables in their panes.
func (d *detector) mux(near string) {
	t := &d.t
	if d.in.OC2 && d.in.Claims != "one" {
		t.Mux = "unknown"
		return
	}
	var set []*kind
	for k := range kinds {
		if _, _, _, ok := kinds[k].vars(d.env); ok {
			set = append(set, &kinds[k])
		}
	}
	if len(set) == 0 {
		return
	}
	is := set[0]
	for _, k := range set {
		if k.name == near {
			is = k
		}
	}
	if len(set) > 1 && is.name != near && slices.ContainsFunc(set, func(k *kind) bool { return k.name == "zellij" || k.name == "orca" }) {
		t.Mux = "unknown"
		return
	}
	t.Mux = is.name
	t.Pane, t.MSess, t.MSock, _ = is.vars(d.env)
	t.Pane = only(t.Pane, 64, "%._:-")
	t.MSess = only(t.MSess, 64, "._-")
	// A path is sent as it is or not at all: printable ASCII but " and \.
	for i := 0; i < len(t.MSock); i++ {
		if c := t.MSock[i]; c < ' ' || c > '~' || c == '"' || c == '\\' {
			t.MSock = ""
			break
		}
	}
	if len(t.MSock) > 256 {
		t.MSock = ""
	}
}

func (d *detector) noScope() { d.t.Pane, d.t.MSess, d.t.MSock = "", "", "" }

// inherited: the hook's environment is that of another tab or pane, not its own (a shared
// host, a process outside the multiplexer its variables name). It names no tab and no pane;
// the app places the session by its id.
func (d *detector) inherited() {
	d.unclear("daemon")
	d.noScope()
	d.t.Mux = "unknown"
}

func (d *detector) unclear(why string) {
	d.t.St, d.t.Why = "c", why
}

func (d *detector) run() {
	t := &d.t
	t.N = -1
	near, read := "", false
	if !d.in.OC2 {
		near, read = d.up(d.start)
	} else if d.in.Pid > 0 {
		// An OpenCode 2.x hook has the variables of the TUI it is bound to, not of its service:
		// that TUI's ancestors say which of them count.
		near, read = d.up(d.in.Pid)
	}
	d.mux(near)
	// Rule 1: a host shared by several tabs.
	if d.in.OC2 && d.in.Claims != "one" {
		d.unclear("daemon")
		if n, ok := sys.Uint(d.in.N); ok && d.in.Claims == "many" {
			t.N = int(n)
			if d.in.Cl != "" {
				t.Cl = strings.Split(d.in.Cl, ",")
			}
		}
		return
	}
	// A script has the environment of the agent whose session runs it: that agent's host rules
	// hold. Codex's daemon or another app's app-server (codex), an OpenCode 2.x service, which
	// keeps the first TUI's environment (opencode), a host of rule 1.
	org := ""
	if d.in.Script {
		org = d.origin().Agent
	}
	if (d.in.Agent == "codex" || org == "codex") && d.codex() {
		return
	}
	// Rule 1 too: another agent's host shared by several tabs. Its marker and its
	// multiplexer variables are those of the tab that started it.
	if !d.in.OC2 && (d.origin().Host || org == "opencode") {
		d.inherited()
		return
	}
	// Rule 2: a multiplexer. Its pane has the environment of the tab that started the
	// server. The variables are the hook's own only when that server is the nearest one
	// among its ancestors (AhMunGa/simple-term#1590): a process that left the multiplexer (an
	// app started from one of its panes, a nohup run whose pane closed) keeps the variables
	// of a pane it no longer runs in, as does one inside another multiplexer (abduco or
	// dtach, which set none). Ancestors that cannot be read leave the variables as they are.
	// A server above a hook that has none of its variables (sudo drops them and keeps the
	// marker) is still the hook's.
	if read && near != t.Mux && !(near == "" && d.orcaChat()) {
		if near == "" {
			d.inherited()
			return
		}
		d.unclear("mux")
		d.noScope()
		t.Mux = MuxName(near)
		return
	}
	if t.Mux != "" {
		d.unclear("mux")
		if k := kindOf(t.Mux); k != nil && k.clients != nil {
			k.clients(d)
		}
		return
	}
	// Rules 3 and 4: the marker, a container, an app that predates the marker, or
	// no SimpleTerm tab.
	switch m := d.env(marker); {
	case MarkOK(m):
		t.St, t.Tm = "a", m
	case m != "":
		d.unclear("form")
	case d.container():
		d.unclear("container")
	case d.env("SIMPLETERM") == "1":
		d.unclear("refused")
	default:
		t.St = "b"
	}
}

// --- other processes ----------------------------------------------------------

func (d *detector) addMark(m string) {
	if !MarkOK(m) || len(d.t.Cl) >= 8 {
		return
	}
	for _, c := range d.t.Cl {
		if c == m {
			return
		}
	}
	d.t.Cl = append(d.t.Cl, m)
}

// herdrArgs is a herdr process's subcommand ("" or "client": a client) and --session.
func (d *detector) herdrArgs(pid int) (sub, sess string) {
	f := strings.Fields(d.p.Args(pid))
	for i := 1; i < len(f); i++ {
		switch a := f[i]; {
		case a == "--session":
			i++
			sess = ""
			if i < len(f) {
				sess = f[i]
			}
		case strings.HasPrefix(a, "--session="):
			sess = a[len("--session="):]
		case strings.HasPrefix(a, "-"):
		default:
			return a, sess
		}
	}
	return "", sess
}

// server is the kind of multiplexer server process p is, "" for none. abduco and dtach
// masters have no terminal; they give their panes no variable, so they are no kinds.
func (d *detector) server(p sys.Proc) string {
	switch b := sys.Base(p.Comm); b {
	case "tmux: server":
		return "tmux"
	case "abduco", "dtach":
		if d.p.TTY(p.Pid) == "" {
			return b
		}
	default:
		// On Linux Node names its process after its main thread.
		if b == "node" || b == "MainThread" || b == "node-MainThread" ||
			strings.HasPrefix(b, "Orca") || b == "orcad" || strings.HasPrefix(b, "orca-") {
			b = "orca"
		}
		if k := kindOf(b); k != nil && k.server(d, p.Pid) {
			return b
		}
	}
	return ""
}

// orcaChat: the hook's agent is a chat Orca draws. Orca's own process, which it runs below, goes by
// another name on each system. (A tmux that a chat's shell started hands the key on: its server is
// nearer.)
func (d *detector) orcaChat() bool {
	return d.t.Mux == "orca" && strings.HasPrefix(d.env("ORCA_PANE_KEY"), "structured-agent-session-")
}

// up is the nearest multiplexer server at or above pid, by command names only;
// false when a process on the way has gone or cannot be read.
func (d *detector) up(pid int) (string, bool) {
	for k := 0; pid > 1 && pid != d.top && k < 30; k++ {
		p, ok := d.p.Get(pid)
		if !ok {
			return "", false
		}
		// The way into the machine: an sshd started in a pane has that pane's server above all
		// its sessions, which are in no multiplexer.
		if strings.HasPrefix(sys.Base(p.Comm), "sshd") {
			return "", true
		}
		if s := d.server(p); s != "" {
			return s, true
		}
		pid = p.Ppid
	}
	return "", true
}

// cand counts a client or TUI. Its marker is taken unless it runs inside another
// multiplexer (its marker is then that of the tab that started the outer server)
// or its ancestors cannot be read.
func (d *detector) cand(pid int) {
	d.t.N++
	p, ok := d.p.Get(pid)
	if !ok {
		return
	}
	if s, ok := d.up(p.Ppid); !ok || s != "" {
		return
	}
	if m, read := d.p.Env(pid, marker); read {
		d.addMark(m)
	}
}

func (d *detector) tmuxClients(sock, pane string) {
	if d.off || sock == "" || pane == "" {
		return
	}
	id, _ := sys.Output(2*time.Second, d.tmux, "-S", sock, "display-message", "-p", "-t", pane, "#{session_id}")
	if id = strings.TrimSpace(id); id == "" {
		return
	}
	l, err := sys.Output(2*time.Second, d.tmux, "-S", sock, "list-clients", "-F", "#{client_pid}:#{session_id}:#{client_activity}:#{pane_id}")
	if err != nil {
		return
	}
	d.t.N, d.t.Front = 0, tmuxFront(l, pane, time.Now().Unix())
	sys.Lines(l, func(s string) {
		a, b, _ := strings.Cut(s, ":")
		b, _, _ = strings.Cut(b, ":")
		if pid, ok := sys.Uint(a); ok && b == id {
			d.cand(int(pid))
		}
	})
}

// herdrClients: herdr has no method that lists its clients. They are the user's
// herdr processes without a subcommand, or with `client` (the app attaches a tab so), and
// with the pane's --session.
func (d *detector) herdrClients(sess string) {
	if !d.usualHerdr(sess) {
		return
	}
	pids := d.p.Named("herdr")
	if len(pids) == 0 {
		return
	}
	d.t.N = 0
	for _, pid := range pids {
		if sub, s := d.herdrArgs(pid); (sub == "" || sub == "client") && s == sess {
			d.cand(pid)
		}
	}
}

// zellijTakes are the options of zellij that take a value, before its command.
var zellijTakes = set("--max-panes --data-dir -s --session -l --layout --layout-string -n --new-session-with-layout " +
	"-c --config --config-dir")

// zellijOnce are the commands of zellij (and their short names) that show no session.
var zellijOnce = set("action ac list-sessions ls list-aliases la kill-session k delete-session d kill-all-sessions ka " +
	"delete-all-sessions da run r plugin p edit e pipe subscribe events prompt setup help")

// zellijClient reads a zellij process's arguments. shows: it shows a session to someone (no
// command, or attach), named sess ("" when they do not say). other: it may show one that its
// arguments do not tell apart from others (a window of its own, a browser's server, a watcher).
// Neither: the server, or a command such as action.
func zellijClient(args string) (shows, other bool, sess string) {
	f := strings.Fields(args)
	for i := 1; i < len(f); i++ {
		switch a := f[i]; {
		case a == "--server":
			return false, false, ""
		case zellijTakes[a]:
			if i++; (a == "-s" || a == "--session") && i < len(f) {
				sess = f[i]
			}
		case strings.HasPrefix(a, "--session="):
			sess = a[len("--session="):]
		case strings.HasPrefix(a, "-"):
		case a == "attach" || a == "a":
			for _, w := range f[i+1:] {
				if w == "--" || w == "options" {
					break
				}
				if !strings.HasPrefix(w, "-") {
					return true, false, w
				}
			}
			return true, false, sess
		case a == "options":
			return true, false, sess
		default:
			// A value with a blank comes split, and its next word stands here.
			return false, !zellijOnce[a], ""
		}
	}
	return true, false, sess
}

// zellijClients: Zellij (0.46.1, measured) counts a session's clients and names no process of
// theirs, and a client can leave the session its arguments name for another. So the markers are
// taken only where nothing speaks against every client process of the user being on this
// session: as many as it counts, none that names another, and none of a kind that may be one
// unseen. Otherwise the count goes alone.
func (d *detector) zellijClients() {
	if d.off {
		return
	}
	l, err := sys.Output(2*time.Second, Tool("zellij"), "action", "list-clients")
	if err != nil {
		return
	}
	n, head := 0, false
	sys.Lines(l, func(s string) {
		f := strings.Fields(s)
		if len(f) == 0 {
			return
		}
		if _, ok := sys.Uint(f[0]); ok && head {
			n++
		}
		head = head || f[0] == "CLIENT_ID"
	})
	if !head {
		return
	}
	d.t.Front = zellijFront(l, d.t.Pane)
	// A name with a blank comes split: its first word is compared.
	name, _, _ := strings.Cut(d.env("ZELLIJ_SESSION_NAME"), " ")
	var pids []int
	sure := true
	for _, pid := range d.p.Named("zellij") {
		shows, other, sess := zellijClient(d.p.Args(pid))
		if other || (sess != "" && sess != name) {
			sure = false
		}
		if shows {
			pids = append(pids, pid)
		}
	}
	if !sure || len(pids) != n {
		d.t.N = n
		return
	}
	d.t.N = 0
	for _, pid := range pids {
		d.cand(pid)
	}
}

// usualHerdr tells whether the pane's server is the one a plain "herdr [--session
// sess]" of this user reaches (if/ext-herdr-sessions#paths), by the hook's own
// variables. A session's name repeats in every server of the user, and which server a
// client uses is in that client's environment, of which only the tab marker may be read
// (if/hook-tab-identity#other-process). So in a pane of another server (another HOME or
// socket) no client is named, rather than those of the usual one
// (AhMunGa/simple-term#959).
func (d *detector) usualHerdr(sess string) bool {
	sock := d.env("HERDR_SOCKET_PATH")
	if !filepath.IsAbs(sock) {
		return true
	}
	name := filepath.Join("herdr", "herdr.sock")
	if sess != "" {
		name = filepath.Join("herdr", "sessions", sess, "herdr.sock")
	}
	if x := d.env("XDG_CONFIG_HOME"); filepath.IsAbs(x) && samePath(sock, filepath.Join(x, name)) {
		return true
	}
	return d.home == "" || samePath(sock, filepath.Join(d.home, ".config", name))
}

func samePath(a, b string) bool {
	if filepath.Clean(a) == filepath.Clean(b) {
		return true
	}
	x, e1 := os.Stat(a)
	y, e2 := os.Stat(b)
	return e1 == nil && e2 == nil && os.SameFile(x, y)
}

// container: Docker, Podman, or a container variable in the environment of process
// 1 (only whether the name is there is taken).
func (d *detector) container() bool {
	if d.off || (sys.Windows && d.root == "") {
		return false
	}
	for _, f := range [...]string{"/.dockerenv", "/run/.containerenv"} {
		if _, err := os.Stat(d.root + f); err == nil {
			return true
		}
	}
	b, err := os.ReadFile(filepath.Join(d.proc, "1", "environ"))
	return err == nil && (strings.HasPrefix(string(b), "container=") || strings.Contains(string(b), "\x00container="))
}

// --- the agent that runs the hook (AhMunGa/simple-term#1590) -------------------------

// shells are passed over on the way up from a hook: the agents run hooks through them.
var shells = set("sh bash dash zsh ksh mksh ash fish busybox tcsh csh cmd powershell pwsh conhost")

// IsShell tells whether comm, a command as the process table has it ("-zsh" of a login), is one of them.
func IsShell(comm string) bool {
	return shells[strings.ToLower(strings.TrimPrefix(sys.Base(comm), "-"))]
}

// agents are the command names of the coding agents: those that run hooks, and Gemini CLI, which
// can start them.
var agents = set("claude grok copilot copilotd agy codex opencode gemini")

// runtimes run an agent's script: the program is the script.
var runtimes = set("node nodejs bun deno")

// winRoot are where a Windows session's processes start: the walk ends there, before a
// parent id that Windows may have given to another process since.
var winRoot = set("explorer services wininit winlogon svchost")

// Origin is the agent process that runs the hook, as the hook's ancestors tell.
type Origin struct {
	// Agent is its name (claude, codex, ...; Copilot CLI's daemon is copilot), "" when no agent
	// was found.
	Agent string
	// Host: it runs in another agent's host shared by several tabs (it is one, or one started
	// it): its environment is that of the tab that started the host.
	Host bool
	// Headless: it runs one prompt and ends, with no prompt of its own (claude -p, codex exec,
	// opencode run, ...): nobody answers a request there.
	Headless bool
	// Driven: another program writes its prompts, one after the other (Claude Code for an SDK), and nothing
	// tells whether a person gave them to it. Claude Code's own editor extension runs in the same way and says
	// so, and so does a conversation of Orca's: there a person is.
	Driven bool
	// Under is the agent whose session started it (a command that session ran, its MCP server),
	// "" for none: its environment, pane and terminal are that session's.
	Under string
}

// origin walks up from the hook once. The agent is the nearest one among 6 ancestors (an agent
// runs its hooks through a shell or two). Its own processes are those of the same agent right
// above it with nothing between: a launcher (npm's codex.js, a version Grok Build downloaded) or
// a shared host's chain (claude daemon run, bg-pty-host, bg-spare; copilotd; codex app-server
// under its daemon). Above them, over shells and other programs, the first agent within 8 steps
// started it: a session runs its commands through a shell, and its MCP servers itself. The walk
// ends at a process that cannot be read, the way into the machine (SSH, login), a multiplexer
// (its panes are its server's children) and the system's own processes. Only command names and
// arguments are read (if/hook-tab-identity#other-process).
func (d *detector) origin() Origin {
	if d.org != nil {
		return *d.org
	}
	o := &Origin{}
	d.org = o
	// A parent id can name a process that came after its child (Windows hands a gone process's
	// id out again): a walk that comes back to a process it read ends there.
	seen := map[int]bool{}
	step := func(pid int) (sys.Proc, bool) {
		if seen[pid] {
			return sys.Proc{}, false
		}
		seen[pid] = true
		return d.step(pid)
	}
	pid, self, name, rest := d.start, 0, "", []string(nil)
	// A script runs further below the agent whose session runs it (npm, make, shells) than a
	// hook below its agent; the walk still ends at the way into the machine or a multiplexer.
	steps := 6
	if d.in.Script {
		steps = 16
	}
	for k := 0; name == "" && k < steps; k++ {
		p, ok := step(pid)
		if !ok {
			return *o
		}
		name, rest = d.agent(p)
		self, pid = p.Pid, p.Ppid
	}
	if name == "" {
		return *o
	}
	d.self = self
	o.Agent, o.Host, o.Headless = family(name), hostCmd(name, rest), headless(name, rest)
	o.Driven = name == "claude" && strings.Contains(" "+strings.ReplaceAll(strings.Join(rest, " "), "=", " ")+" ", " --input-format stream-json ") &&
		!strings.HasPrefix(d.env("CLAUDE_CODE_ENTRYPOINT"), "claude-") && !strings.HasPrefix(d.env("ORCA_PANE_KEY"), "structured-agent-session-")
	for k := 0; ; k++ {
		if k == 6 {
			// (Longer than any launcher or host's chain: what is above is not known.)
			return *o
		}
		p, ok := step(pid)
		if !ok {
			return *o
		}
		name, rest := d.agent(p)
		if family(name) != o.Agent {
			break
		}
		o.Host = o.Host || hostCmd(name, rest)
		pid = p.Ppid
	}
	delete(seen, pid) // (read again by the walk above them)
	for k := 0; k < 8; k++ {
		p, ok := step(pid)
		if !ok {
			break
		}
		if name, _ := d.agent(p); name != "" {
			o.Under = family(name)
			break
		}
		pid = p.Ppid
	}
	return *o
}

// step reads a process on the way up; false where the way ends: process 1, the tests' own
// process, one that cannot be read, the way into the machine, a multiplexer's process, and
// the system's own.
func (d *detector) step(pid int) (sys.Proc, bool) {
	if pid <= 1 || pid == d.top {
		return sys.Proc{}, false
	}
	p, ok := d.p.Get(pid)
	if !ok {
		return p, false
	}
	b := strings.ToLower(strings.TrimPrefix(sys.Base(p.Comm), "-"))
	switch {
	case strings.HasPrefix(b, "sshd") || b == "login" || b == "init" || b == "systemd" || b == "launchd" || winRoot[b],
		strings.HasPrefix(b, "tmux") || b == "abduco" || b == "dtach" || kindOf(b) != nil || d.server(p) == "orca":
		return p, false
	}
	return p, true
}

// agent is the agent a process runs and the words after its program; a shell, told by its
// command name alone, runs none.
func (d *detector) agent(p sys.Proc) (string, []string) {
	if IsShell(p.Comm) {
		return "", nil
	}
	return agentOf(p.Comm, strings.Fields(d.p.Args(p.Pid)))
}

// family is the agent a process of an agent belongs to: Copilot CLI's daemon is Copilot's.
func family(name string) string {
	if name == "copilotd" {
		return "copilot"
	}
	return name
}

// hostCmd tells whether an agent's process, by the words after its program, is a host shared by
// several tabs (if/hook-tab-identity#shared-host): Claude Code's background sessions (claude --bg,
// claude agents, /background: a claude with --bg-spare or --bg-pty-host under claude daemon run),
// Grok Build's leader (grok agent leader), a Copilot CLI AHP host (copilot --host-ahp, copilotd) and
// Antigravity CLI's remote control (agy remote-control). Such a host has the environment of the tab
// that started it, for every session it runs. The arguments come joined by blanks, so a prompt's
// words would read as the program's own: the host's words lead them (Claude Code's own name for the
// process may come first).
func hostCmd(name string, rest []string) bool {
	switch name {
	case "claude":
		return leadOpt(rest, "--bg-spare", "--bg-pty-host") || subcmd(rest, 0, "daemon", "run")
	case "grok":
		return subcmd(rest, 0, "agent", "leader")
	case "copilotd":
		return true
	case "copilot":
		return leadOpt(rest, "--host-ahp")
	case "agy":
		return subcmd(rest, 1, "remote-control")
	}
	return false
}

// headlessOpts are the options that run one prompt and end, as the agents' --help 2026-12 names
// them: Claude Code's -p, Antigravity CLI's -p (--print, --prompt), Grok Build's -p (--single,
// --prompt-file, --prompt-json), Copilot CLI's -p (--prompt) and Gemini CLI's -p (--prompt).
var headlessOpts = map[string][]string{
	"claude": {"-p", "--print"}, "agy": {"-p", "--print", "--prompt"}, "grok": {"-p", "--single", "--prompt-file", "--prompt-json"},
	"copilot": {"-p", "--prompt"}, "gemini": {"-p", "--prompt"},
}

// codexHeadless are the Codex commands without a screen: exec (e) and review run one prompt,
// mcp-server answers another program.
var codexHeadless = set("exec e review mcp-server")

// headless tells whether an agent's words (after its program) run one prompt and end, with no
// prompt of its own: one of headlessOpts before --, a Codex command of codexHeadless, opencode run.
// The words come joined by blanks, so a prompt given on the command line that holds such an option
// as a word of its own reads as one.
func headless(name string, words []string) bool {
	switch name {
	case "codex":
		w, dashdash, _, ok := codexOpts(words)
		return ok && !dashdash && len(w) > 0 && codexHeadless[w[0]]
	case "opencode":
		for _, w := range words {
			if !strings.HasPrefix(w, "-") {
				return w == "run"
			}
		}
		return false
	}
	for _, w := range words {
		if w == "--" {
			return false
		}
		for _, o := range headlessOpts[name] {
			if w == o || strings.HasPrefix(w, o+"=") {
				return true
			}
		}
	}
	return false
}

// agentOf is the agent a process runs ("" for none) and the words after its program. The arguments
// come joined by blanks, so a path with blanks comes split: the program is the first words (4 at
// most) whose last part is the command name, the program's own file name; else it is the first word
// alone (a program may name itself: Claude Code's command name on macOS is its version,
// ~/.local/share/claude/versions/2.1.340, and its words start "claude" [measured 2.1.340]). Words
// are joined only on that sign, never because a path is not there: /usr/bin/vim notes/claude is vim.
// After a JS runtime the program is its script: the first word that is not an option, or the words
// from there that name a file that is there. A word after the program is its argument, never a
// program: make claude, npm run codex, sh -c claude. Without arguments (another user's process) the
// command name says it.
func agentOf(comm string, f []string) (string, []string) {
	if len(f) == 0 {
		if c := strings.Fields(comm); len(c) > 0 {
			return agentWord(c[0]), nil
		}
		return "", nil
	}
	k := progEnd(comm, f)
	prog := strings.Join(f[:k+1], " ")
	if n := agentWord(prog); n != "" {
		return n, f[k+1:]
	}
	if !runtimes[runtimeName(prog)] {
		return "", nil
	}
	for j := k + 1; j < len(f); j++ {
		if strings.HasPrefix(f[j], "-") {
			continue
		}
		for e := j; e < len(f) && e-j < 4; e++ {
			s := strings.Join(f[j:e+1], " ")
			if e > j {
				if _, err := os.Stat(s); err != nil {
					continue
				}
			}
			if n := agentWord(s); n != "" {
				return n, f[e+1:]
			}
		}
		break
	}
	return "", nil
}

// progEnd is the index of the program's last word: the first of the first 4 words joined whose last
// part is the command name, else 0.
func progEnd(comm string, f []string) int {
	c := lastPart(comm)
	if c == "" {
		return 0
	}
	w := ""
	for k := 0; k < len(f) && k < 4; k++ {
		if k > 0 {
			w += " "
		}
		w += f[k]
		if sameName(lastPart(w), c) {
			return k
		}
	}
	return 0
}

// lastPart is a path's last part.
func lastPart(p string) string { return p[strings.LastIndexAny(p, "/\\")+1:] }

// sameName tells whether a program's file name is a command name: the name cut to 15 bytes
// (Linux) or 16 (macOS), in any case on Windows.
func sameName(name, comm string) bool {
	if sys.Windows {
		name, comm = strings.ToLower(name), strings.ToLower(comm)
	}
	return name == comm || (len(comm) >= 15 && strings.HasPrefix(name, comm))
}

// runtimeName is a program's name without its folder and .exe.
func runtimeName(w string) string {
	return strings.TrimSuffix(strings.ToLower(lastPart(w)), ".exe")
}

// agentWord is the agent a program's path names: its last part (without .exe, or .js and the
// like for a script), also followed by a version (grok-1.0.104-macos-aarch64), or a file in
// Claude Code's folder of versions or in the npm package of Claude Code, Copilot CLI or Gemini CLI.
func agentWord(w string) string {
	p := strings.ToLower(strings.ReplaceAll(w, "\\", "/"))
	switch {
	case strings.Contains(p, "/claude/versions/") || strings.Contains(p, "/@anthropic-ai/claude-code/"):
		return "claude"
	case strings.Contains(p, "/@github/copilot/"):
		return "copilot"
	case strings.Contains(p, "/@google/gemini-cli/"):
		return "gemini"
	}
	b := p[strings.LastIndexByte(p, '/')+1:]
	for _, x := range [...]string{".exe", ".js", ".mjs", ".cjs"} {
		if n, ok := strings.CutSuffix(b, x); ok {
			b = n
			break
		}
	}
	if agents[b] {
		return b
	}
	if n, v, ok := strings.Cut(b, "-"); ok && agents[n] && v != "" && v[0] >= '0' && v[0] <= '9' {
		return n
	}
	return ""
}

// leadOpt tells whether one of the options (alone or --o=v) comes before the first word that
// is not an option; "bg-spare" or "bg-pty-host" may come first (Claude Code names its
// processes "claude bg-spare" [measured 2.1.340]).
func leadOpt(words []string, opts ...string) bool {
	for k, w := range words {
		if k == 0 && (w == "bg-spare" || w == "bg-pty-host") {
			continue
		}
		if !strings.HasPrefix(w, "-") {
			return false
		}
		for _, o := range opts {
			if w == o || strings.HasPrefix(w, o+"=") {
				return true
			}
		}
	}
	return false
}

// subcmd tells whether the words start with the command cmd, then at most more words of its
// own, and then end or go on with an option: a prompt of the same first words goes on.
func subcmd(words []string, more int, cmd ...string) bool {
	if len(words) < len(cmd) {
		return false
	}
	for i, c := range cmd {
		if words[i] != c {
			return false
		}
	}
	k := len(cmd)
	for n := 0; n < more && k < len(words) && !strings.HasPrefix(words[k], "-"); n++ {
		k++
	}
	return k == len(words) || strings.HasPrefix(words[k], "-")
}

// --- Codex --------------------------------------------------------------------

// codex handles a hook of Codex; true when the tab field is settled. Its host is the agent that
// runs the hook (origin): the daemon, a screen or another Codex command.
func (d *detector) codex() bool {
	var host sys.Proc
	if d.origin().Agent == "codex" {
		host, _ = d.p.Get(d.self)
	}
	// Whether the hook runs in the daemon cannot be read: the environment may be
	// another tab's, and its scope fields with it.
	if host.Pid == 0 {
		d.unclear("daemon")
		d.noScope()
		return true
	}
	args := " " + d.p.Args(host.Pid) + " "
	if strings.Contains(args, " app-server ") {
		d.noScope()
		d.t.Many = true
		switch {
		case strings.Contains(args, " --managed-daemon "):
			d.unclear("daemon")
			d.t.Daemon = true
			if !sys.Windows {
				d.daemon(host.Pid)
			}
		case strings.Contains(args, " --listen unix:// ") || strings.Contains(args, " --listen=unix:// "):
			// Codex's daemon too, from a binary that predates --managed-daemon: its launcher
			// leaves the flag out then, and the daemon listens on the default control socket
			// (openai/codex app-server-daemon, backend/pid_start.rs). As before, not tied.
			d.unclear("daemon")
		default:
			// Another app's (Orca's, VS Code's or another IDE's; AhMunGa/simple-term#1603): its
			// sessions are that app's, in no tab, and the daemon's TUIs are not its clients. Its
			// environment is the app's, maybe that of a tab that started the app: it names no
			// tab and no multiplexer.
			d.t.St, d.t.Why, d.t.Mux = "b", "", "unknown"
		}
		return true
	}
	// Any other host than a screen (a run without one, another command): its
	// environment is what started it, often another agent's pane.
	// The tab rules go on as before.
	if sys.Windows || !codexScreen(host.Comm, args) {
		d.noScope()
	}
	return false
}

// daemon binds the session to its TUI by arguments only: the one TUI run as "resume
// <this session>". The only TUI there is is not taken for the session's: an event
// can come after the session's TUI has gone, when the only one is another tab's.
func (d *detector) daemon(host int) {
	var cands, tied []int
	for _, pid := range d.p.Named("codex") {
		if pid == host {
			continue
		}
		if p, ok := d.p.Get(pid); ok && p.Ppid == host {
			continue
		}
		a := " " + d.p.Args(pid) + " "
		if strings.Contains(a, " app-server ") || strings.Contains(a, " --no-daemon ") {
			continue
		}
		cands = append(cands, pid)
		if wire.IsID(d.in.RawSID) && strings.Contains(a, " resume "+d.in.RawSID+" ") {
			tied = append(tied, pid)
		}
	}
	tui := 0
	if len(tied) == 1 {
		tui, d.t.Tied = tied[0], true
	} else {
		if len(cands) == 1 {
			tui = cands[0]
		}
		d.t.N = 0
		for _, pid := range cands {
			d.cand(pid)
		}
	}
	mux, mark, read := "", "", false
	if p, ok := d.p.Get(tui); ok && tui > 0 {
		if mux, ok = d.up(p.Ppid); ok {
			d.t.Judged = true
			mark, read = d.p.Env(tui, marker)
			d.t.Bound = read && MarkOK(mark)
			d.t.BMux = MuxName(mux)
			if mux == "" && mark == "" {
				d.t.TUI = tui
			}
		}
	}
	// Not tied by its arguments: n and cl of the candidates stand. Ancestors or
	// environment not readable: unknown, not "no marker".
	if !d.t.Tied || !d.t.Judged {
		return
	}
	switch {
	case mux != "":
		d.t.Why = "mux"
	case !read:
	case mark == "":
		d.t.St, d.t.Why = "b", ""
	case d.t.Bound:
		d.t.St, d.t.Why, d.t.Tm = "a", "", mark
	default:
		d.t.Why = "form"
	}
}

func set(words string) map[string]bool {
	m := map[string]bool{}
	for _, w := range strings.Fields(words) {
		m[w] = true
	}
	return m
}

// The options and commands of codex --help 0.172.0.
var (
	codexTakes = set("-c --config --enable --disable --remote --remote-auth-token-env -m --model --local-provider " +
		"-p --profile -s --sandbox -C --cd --add-dir -a --ask-for-approval")
	codexFlags = set("--strict-config --oss --approve-for-me --dangerously-bypass-approvals-and-sandbox " +
		"--dangerously-bypass-hook-trust --worktree --search --no-alt-screen --no-daemon")
	codexCmds = set("agents exec e review login logout mcp mcp-server plugin app-server remote-control app completion " +
		"update doctor sandbox debug apply a queue archive delete migrate-rollouts migrate-nfs-db unarchive cloud " +
		"exec-server features help")
)

// codexOpts takes Codex's options off the front of its words, with their values: the words left,
// whether -- ended the options, whether -i (several files) came, and false for an option it does
// not know or one without its value.
func codexOpts(w []string) (left []string, dashdash, image, ok bool) {
	for len(w) > 0 {
		a := w[0]
		name, _, eq := strings.Cut(a, "=")
		switch {
		case a == "--":
			return w[1:], true, image, true
		case a == "-i" || a == "--image":
			if len(w) < 2 {
				return nil, false, false, false
			}
			image, w = true, w[1:]
		case strings.HasPrefix(a, "--image=") || strings.HasPrefix(a, "-i"):
			image = true
		case codexTakes[a]:
			if len(w) < 2 {
				return nil, false, false, false
			}
			w = w[1:]
		case eq && strings.HasPrefix(a, "--") && codexTakes[name]:
		case len(a) > 2 && a[0] == '-' && strings.IndexByte("cmpsCa", a[1]) >= 0:
		case codexFlags[a]:
		case strings.HasPrefix(a, "-"):
			return nil, false, false, false
		default:
			return w, false, image, true
		}
		w = w[1:]
	}
	return nil, false, image, true
}

// codexScreen tells whether a Codex process is an interactive screen, which runs
// the hook itself (if/hook-events-identification#identification): its first
// argument that is not an option is absent, resume, fork, or a prompt with a blank
// (two words or more as the arguments are joined, none of them a command).
func codexScreen(comm, args string) bool {
	s := strings.TrimPrefix(args, " ")
	var w []string
	if r, ok := strings.CutPrefix(s, comm); ok && comm != "" && (r == "" || r[0] == ' ') {
		w = strings.Fields(r)
	} else {
		w = strings.Fields(s)
		k := 0
		for k < len(w) && sys.Base(w[k]) != "codex" && sys.Base(w[k]) != "codex.exe" {
			k++
		}
		if k == len(w) {
			return false
		}
		w = w[k+1:]
	}
	w, rest, image, ok := codexOpts(w)
	if !ok {
		return false
	}
	if len(w) == 0 {
		return true
	}
	// -i takes several files, so the rest may be images.
	if image {
		return false
	}
	// A command anywhere among the words left: a value with a blank comes split, and
	// the command after it would read as a prompt.
	for _, a := range w {
		if codexCmds[a] {
			return false
		}
	}
	if !rest && (w[0] == "resume" || w[0] == "fork") {
		return true
	}
	return len(w) >= 2
}
