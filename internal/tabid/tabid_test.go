package tabid

import (
	"bufio"
	"encoding/json"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/AhMunGa/simpleterm-agent-hooks/internal/sys"
)

func TestMain(m *testing.M) {
	if s, ok := os.LookupEnv("TABID_TEST_STANDIN"); ok {
		standInMain(s)
		os.Exit(0)
	}
	os.Exit(m.Run())
}

type fake struct {
	sys.Proc
	args, tty string
	env       map[string]string // nil: not readable
}

type table []fake

func (t table) find(pid int) *fake {
	for k := range t {
		if t[k].Pid == pid {
			return &t[k]
		}
	}
	return nil
}
func (t table) Get(pid int) (sys.Proc, bool) {
	if f := t.find(pid); f != nil {
		return f.Proc, true
	}
	return sys.Proc{}, false
}
func (t table) Args(pid int) string {
	if f := t.find(pid); f != nil {
		return f.args
	}
	return ""
}
func (t table) TTY(pid int) string {
	if f := t.find(pid); f != nil {
		return f.tty
	}
	return ""
}
func (t table) Env(pid int, name string) (string, bool) {
	if f := t.find(pid); f != nil && f.env != nil {
		return f.env[name], true
	}
	return "", false
}
func (t table) Named(name string) (out []int) {
	for _, f := range t {
		if f.Comm == name {
			out = append(out, f.Pid)
		}
	}
	return out
}

const (
	mkA = "st1-aaaaaaaaaaaaaaaa"
	mkB = "st1-bbbbbbbbbbbbbbbb"
	mkC = "st1-cccccccccccccccc"
)

func client(pid int, args, mark string, env map[string]string) fake {
	if env != nil {
		env[marker] = mark
	}
	return fake{sys.Proc{Pid: pid, Ppid: 1, Comm: "herdr"}, args, "ttys001", env}
}

// envSpy fails the test when anything but the tab marker of another process is read
// (if/hook-tab-identity#other-process).
type envSpy struct {
	table
	t *testing.T
}

func (e envSpy) Env(pid int, name string) (string, bool) {
	if name != marker {
		e.t.Errorf("read %s of process %d", name, pid)
	}
	return e.table.Env(pid, name)
}

// A user with the usual herdr server and another one, both with a default session and
// one named s2 (AhMunGa/simple-term#959): a pane of the other server names no client.
func TestHerdrClientsByServer(t *testing.T) {
	if sys.Windows {
		t.Skip("no client is looked for there, and these are no absolute paths")
	}
	procs := envSpy{table{
		client(10, "herdr", mkA, map[string]string{}),
		client(11, "herdr --session s2", mkB, map[string]string{}),
		client(12, "herdr server", mkC, map[string]string{}),
		// A command of its own, not a client.
		client(13, "herdr agent wait x --until idle", mkC, map[string]string{}),
		// The hook, its agent and the pane's shell, under the server.
		{sys.Proc{Pid: 20, Ppid: 21, Comm: "sh"}, "sh -c x", "", nil},
		{sys.Proc{Pid: 21, Ppid: 22, Comm: "claude"}, "claude", "ttys009", nil},
		{sys.Proc{Pid: 22, Ppid: 12, Comm: "-zsh"}, "-zsh", "ttys009", nil},
	}, t}
	for _, c := range []struct {
		name, sock, sess, xdg string
		n                     int
		cl                    []string
	}{
		{"usual server", "/home/u/.config/herdr/herdr.sock", "", "", 1, []string{mkA}},
		{"its named session", "/home/u/.config/herdr/sessions/s2/herdr.sock", "s2", "", 1, []string{mkB}},
		{"moved config folder", "/cfg/herdr/herdr.sock", "", "/cfg", 1, []string{mkA}},
		{"another home", "/iso/.config/herdr/herdr.sock", "", "", -1, nil},
		{"another home, named session", "/iso/.config/herdr/sessions/s2/herdr.sock", "s2", "", -1, nil},
		{"another socket", "/tmp/x.sock", "", "", -1, nil},
		{"no socket in the pane", "", "", "", 1, []string{mkA}},
	} {
		env := map[string]string{"HERDR_ENV": "1", "HERDR_PANE_ID": "w1:p1", "HERDR_SESSION": c.sess,
			"HERDR_SOCKET_PATH": c.sock, "XDG_CONFIG_HOME": c.xdg, "HOME": "/iso"}
		d := &detector{in: Input{Agent: "claude"}, p: procs, home: "/home/u", start: 20, env: func(k string) string { return env[k] }}
		d.run()
		if d.t.St != "c" || d.t.Why != "mux" || d.t.N != c.n || !reflect.DeepEqual(d.t.Cl, c.cl) {
			t.Errorf("%s: %+v, want n=%d cl=%v", c.name, d.t, c.n, c.cl)
		}
	}
}

// The app attaches a tab to herdr with `herdr client`: that tab looks at the pane as one
// where the user typed `herdr` does.
func TestHerdrClientOfTheApp(t *testing.T) {
	if sys.Windows {
		t.Skip("no client is looked for there, and these are no absolute paths")
	}
	procs := table{
		client(10, "herdr", mkA, map[string]string{}),
		client(11, "/opt/homebrew/bin/herdr client", mkB, map[string]string{}),
		client(12, "herdr server", mkC, map[string]string{}),
		{sys.Proc{Pid: 20, Ppid: 21, Comm: "sh"}, "sh -c x", "", nil},
		{sys.Proc{Pid: 21, Ppid: 12, Comm: "claude"}, "claude", "ttys009", nil},
	}
	env := map[string]string{"HERDR_ENV": "1", "HERDR_PANE_ID": "w1:p1", "HERDR_SOCKET_PATH": "/home/u/.config/herdr/herdr.sock"}
	d := &detector{in: Input{Agent: "claude"}, p: procs, home: "/home/u", start: 20, env: func(k string) string { return env[k] }}
	d.run()
	if d.t.N != 2 || !reflect.DeepEqual(d.t.Cl, []string{mkA, mkB}) {
		t.Errorf("%+v, want both tabs", d.t)
	}
}

func TestCodexScreen(t *testing.T) {
	for args, want := range map[string]bool{
		"codex": true, "codex resume abc": true, "codex fork": true, "codex fix the bug": true,
		"codex -m gpt-5 resume x": true, "codex --model=gpt-5": true, "codex -- resume": false, "codex --add-dir=/x": true,
		"codex exec do it": false, "codex word": false, "codex -i a.png what is": false, "codex -m": false,
		"codex --unknown": false, "codex -C /a b exec x": false, "node /usr/bin/codex resume": true, "node x": false,
	} {
		if got := codexScreen("codex", " "+args+" "); got != want {
			t.Errorf("%q: %v, want %v", args, got, want)
		}
	}
}

// --- other agents' shared hosts (if/hook-tab-identity#shared-host) -----------------

func TestHostCmd(t *testing.T) {
	for _, c := range []struct {
		comm, args string
		want       bool
	}{
		// Claude Code 2.1.340 on macOS [measured]: the command name is the version, a background
		// session's arguments start "claude bg-spare", its daemon runs from the folder of versions.
		{"2.1.340", "claude bg-spare --bg-spare /tmp/cc-daemon-501/56c90467/spare/ec6b756b.claim.sock", true},
		{"2.1.340", "claude bg-pty-host --bg-pty-host /tmp/cc-daemon-501/x/spare/c468.pty.sock 200 50 -- /Users/u/.local/share/claude/versions/2.1.340 --bg-spare /tmp/c.claim.sock", true},
		{"2.1.340", "/Users/u/.local/share/claude/versions/2.1.340 daemon run --origin transient --spawned-by {\"label\":\"claude --bg\"}", true},
		{"claude", "claude --bg-spare=/tmp/x.sock", true},
		{"node", "node --no-warnings /usr/lib/node_modules/@anthropic-ai/claude-code/cli.js --bg-pty-host /tmp/p.sock", true},
		{"claude.exe", "C:\\Users\\u\\.local\\bin\\claude.exe --bg-spare C:\\x.sock", true},
		{"2.1.340", "/Users/u/Application Support/claude/versions/2.1.340 daemon run", true},
		// Not hosts: a session of a tab, its client of a background session, a prompt.
		{"2.1.340", "claude --model opus --effort xhigh --permission-mode auto", false},
		{"2.1.340", "/Users/u/.local/share/claude/versions/2.1.340 attach 23e74baf", false},
		{"claude", "claude --resume abc", false},
		{"claude", "claude -p fix the daemon run loop", false},
		{"claude", "claude daemon run the tests", false},
		{"claude", "claude use --bg-spare here", false},
		{"claude", "claude --verbose --bg-spare /tmp/x.sock", true},
		{"claude", "claude --model opus --bg-spare /tmp/x.sock", false}, // (a value ends the look: the hosts' own start with the flag)
		{"claude", "claude --bg", false},
		{"claude", "claude agents", false},
		// Grok Build 1.0.104: its leader, by name or from its downloaded file.
		{"grok", "grok agent leader", true},
		{"grok-1.0.104-ma", "/Users/u/.grok/downloads/grok-1.0.104-macos-aarch64 agent leader --socket /Users/u/.grok/leader.sock", true},
		{"grok", "grok agent leader --verbose", true},
		{"grok", "grok --verbose agent leader", false}, // (an option of the TUI, then a prompt)
		{"grok", "grok agent leader election", false},
		{"grok", "grok", false},
		{"grok", "grok agent", false},
		{"grok", "grok agent follower", false},
		// Copilot CLI: an AHP host, not its client.
		{"copilotd", "", true},
		{"copilotd", "copilotd --port 4321", true},
		{"copilot", "copilot --host-ahp", true},
		{"node", "node /opt/homebrew/lib/node_modules/@github/copilot/index.js --host-ahp", true},
		{"node", "node /usr/local/bin/copilot --host-ahp=/tmp/a.sock", true},
		{"copilot", "copilot --ahp", false},
		{"copilot", "copilot", false},
		// Antigravity CLI: its remote control.
		{"agy", "agy remote-control run", true},
		{"agy", "/Users/u/.local/bin/agy remote-control serve --foreground", true},
		{"agy", "agy --dangerously-skip-permissions", false},
		{"agy", "agy -p use remote-control", false},
		{"agy", "agy remote-control the lights", false},
		{"agy", "agy remote-control", true},
		// Other programs, whatever their words say.
		{"codex", "codex app-server --listen unix:// --managed-daemon", false},
		{"opencode", "opencode serve --bg-spare", false},
		{"node", "node server.js --bg-spare", false},
		{"vim", "vim claude.md --bg-spare", false},
		{"bash", "bash -c claude --bg-spare", false}, // (a word after the program is its argument)
		{"make", "make claude --bg-spare", false},
		{"", "", false},
	} {
		if got := hostCmd(agentOf(c.comm, strings.Fields(c.args))); got != c.want {
			t.Errorf("%q %q: %v, want %v", c.comm, c.args, got, c.want)
		}
	}
}

func TestSharedHost(t *testing.T) {
	// The tab that started the host: its marker, SIMPLETERM and its tmux pane.
	stale := map[string]string{"LC_SIMPLETERM_TAB": mkA, "SIMPLETERM": "1", "TMUX": "/tmp/tmux-501/default,99,0", "TMUX_PANE": "%3"}
	herdr := map[string]string{"LC_SIMPLETERM_TAB": mkA, "HERDR_ENV": "1", "HERDR_PANE_ID": "w1:p1", "HERDR_SESSION": "s2"}
	plain := map[string]string{"LC_SIMPLETERM_TAB": mkB, "SIMPLETERM": "1"}
	p := func(pid, ppid int, comm, args string) fake {
		return fake{sys.Proc{Pid: pid, Ppid: ppid, Comm: comm}, args, "", nil}
	}
	// Claude Code's background session [measured 2.1.340, macOS]: the hook's shell, the session,
	// its pty host and the daemon (parent 1).
	claudeBg := table{
		p(100, 90, "sh", "/bin/sh -c simpleterm-hook hook claude"),
		p(90, 80, "2.1.340", "claude bg-spare --bg-spare /tmp/cc-daemon-501/a/spare/b.claim.sock"),
		p(80, 70, "2.1.340", "claude bg-pty-host --bg-pty-host /tmp/cc-daemon-501/a/spare/b.pty.sock 200 50 -- /Users/u/.local/share/claude/versions/2.1.340 --bg-spare /tmp/b.claim.sock"),
		p(70, 1, "2.1.340", "/Users/u/.local/share/claude/versions/2.1.340 daemon run --origin transient"),
	}
	tab := func(sh int, tb table) table { return append(table{p(100, sh, "sh", "sh -c x")}, tb...) }
	daemon := Tab{St: "c", Why: "daemon", Mux: "unknown", N: -1}
	for _, c := range []struct {
		name  string
		procs table
		env   map[string]string
		want  Tab
	}{
		{"claude background session", claudeBg, stale, daemon},
		{"claude background session, herdr pane of the starting tab", claudeBg, herdr, daemon},
		{"claude background session, plain tab", claudeBg, plain, daemon},
		{"claude daemon itself", tab(70, table{p(70, 1, "2.1.340", "/Users/u/.local/share/claude/versions/2.1.340 daemon run --origin transient")}), stale, daemon},
		{"claude through zsh and bash", table{p(100, 101, "-zsh", "-zsh"), p(101, 90, "bash", "bash"), claudeBg[1], claudeBg[2], claudeBg[3]}, plain, daemon},
		{"grok leader", tab(60, table{p(60, 1, "grok", "grok agent leader")}), stale, daemon},
		{"grok leader from its download", tab(60, table{p(60, 1, "grok-1.0.104-ma", "/Users/u/.grok/downloads/grok-1.0.104-macos-aarch64 agent leader")}), stale, daemon},
		{"copilotd", tab(50, table{p(50, 1, "copilotd", "")}), stale, daemon},
		{"copilot --host-ahp", tab(50, table{p(50, 1, "copilot", "copilot --host-ahp")}), stale, daemon},
		{"agy remote-control", tab(40, table{p(40, 1, "agy", "agy remote-control run")}), map[string]string{}, daemon},
		// Not hosts: the tab's own session, with its marker and multiplexer.
		{"claude in a tab", tab(90, table{p(90, 80, "2.1.340", "claude --resume abc"), p(80, 79, "-zsh", "-zsh"), p(79, 1, "sshd", "sshd: u@ttys001")}), plain,
			Tab{St: "a", Tm: mkB, N: -1}},
		{"grok in a tab", tab(60, table{p(60, 80, "grok", "grok"), p(80, 1, "-zsh", "-zsh")}), plain, Tab{St: "a", Tm: mkB, N: -1}},
		{"copilot client", tab(50, table{p(50, 80, "copilot", "copilot --ahp"), p(80, 1, "-zsh", "-zsh")}), plain, Tab{St: "a", Tm: mkB, N: -1}},
		{"agy in a tab", tab(40, table{p(40, 80, "agy", "agy --dangerously-skip-permissions"), p(80, 1, "-zsh", "-zsh")}), plain, Tab{St: "a", Tm: mkB, N: -1}},
		// The walk ends at the way into the machine, and after 6 steps.
		{"a host beyond sshd", tab(79, table{p(79, 60, "sshd", "sshd: u@ttys001"), p(60, 1, "grok", "grok agent leader")}), plain, Tab{St: "a", Tm: mkB, N: -1}},
		{"a host 7 steps up", table{p(100, 101, "sh", ""), p(101, 102, "x1", "x1"), p(102, 103, "x2", "x2"), p(103, 104, "x3", "x3"),
			p(104, 105, "x4", "x4"), p(105, 106, "x5", "x5"), p(106, 1, "grok", "grok agent leader")}, plain, Tab{St: "a", Tm: mkB, N: -1}},
		{"a host 6 steps up", table{p(100, 101, "sh", ""), p(101, 102, "x1", "x1"), p(102, 103, "x2", "x2"), p(103, 104, "x3", "x3"),
			p(104, 106, "x4", "x4"), p(106, 1, "grok", "grok agent leader")}, plain, daemon},
		// An ancestor that cannot be read ends the walk: the tab rules go on.
		{"a gone parent", table{p(100, 999, "sh", "")}, plain, Tab{St: "a", Tm: mkB, N: -1}},
	} {
		env := c.env
		d := &detector{in: Input{Agent: "claude"}, p: newMemo(c.procs), start: 100, env: func(k string) string { return env[k] }, off: false}
		d.root = t.TempDir() // no container here
		d.proc = d.root
		d.run()
		if !reflect.DeepEqual(d.t, c.want) {
			t.Errorf("%s: %+v, want %+v", c.name, d.t, c.want)
		}
	}
	// Codex keeps its own rule (its daemon binds the session to a screen), and an OpenCode 2.x
	// service its TUIs' claims.
	env := map[string]string{"LC_SIMPLETERM_TAB": mkB}
	d := &detector{in: Input{Agent: "opencode", OC2: true, Claims: "one"}, p: newMemo(claudeBg), start: 100, env: func(k string) string { return env[k] }}
	d.root, d.proc = t.TempDir(), t.TempDir()
	if d.run(); d.t.St != "a" {
		t.Errorf("OpenCode 2.x bound to one TUI: %+v", d.t)
	}
	// Nothing can be read (the tests' none): the hook's own environment.
	d = &detector{in: Input{Agent: "claude"}, p: sys.NoProcs{}, off: true, start: 100, env: func(k string) string { return env[k] }}
	if d.run(); d.t.St != "a" {
		t.Errorf("no process read: %+v", d.t)
	}
}

// A codex app-server started without --managed-daemon is another app's: Orca's, VS Code's
// extension, another IDE's (AhMunGa/simple-term#1603). Its sessions are in no tab (b), whatever
// marker, SIMPLETERM or multiplexer variables the app has from a tab that started it, and it
// sends no scope field. Codex's own daemon keeps its rule.
func TestCodexAppServer(t *testing.T) {
	p := func(pid, ppid int, comm, args string) fake {
		return fake{sys.Proc{Pid: pid, Ppid: ppid, Comm: comm}, args, "", nil}
	}
	// The environment of a tab that started the app (or Codex's daemon).
	stale := map[string]string{"LC_SIMPLETERM_TAB": mkA, "SIMPLETERM": "1", "TMUX": "/tmp/tmux-501/default,99,0", "TMUX_PANE": "%3"}
	herdr := map[string]string{"LC_SIMPLETERM_TAB": mkA, "SIMPLETERM": "1", "HERDR_ENV": "1", "HERDR_PANE_ID": "w1:p1", "HERDR_SESSION": "s2"}
	hook := p(100, 90, "sh", "/bin/sh -c simpleterm-hook hook codex")
	// Orca 1.4.305 [measured macOS]: Orca Agents, orca-provider-exec, codex ... app-server (the
	// last word).
	state := `-c hooks.state={"/Users/u/.codex/hooks.json:stop:0:0"={enabled=false}}`
	agents := "/Users/u/Library/Application Support/orca/daemon-host/macos/terminal-host-ed01/app.noindex/Orca Agents.app/Contents/MacOS/Orca Agents"
	orca := table{hook,
		p(90, 80, "/opt/homebrew/bin/codex", "/opt/homebrew/bin/codex "+state+" app-server"),
		p(80, 70, "/Applications/Orca.app/Contents/MacOS/orca-provider-exec",
			"/Applications/Orca.app/Contents/MacOS/orca-provider-exec --cli-input-fd7 1000 3000 session stdin-end -- /opt/homebrew/bin/codex "+state+" app-server"),
		p(70, 1, agents, agents+" --max-semi-space-size=4"),
	}
	// VS Code's Codex extension 26.1209 [measured macOS], under its extension host.
	helper := "/Applications/Visual Studio Code.app/Contents/Frameworks/Code Helper (Plugin).app/Contents/MacOS/Code Helper (Plugin)"
	ext := "/Users/u/.vscode/extensions/openai.chatgpt-26.1209.21055-darwin-arm64/bin/macos-aarch64/codex"
	vscode := table{hook,
		p(90, 80, ext, ext+" -c features.code_mode_host=true -c features.windows_sandbox_service=true app-server --analytics-default-enabled"),
		p(80, 1, helper, helper+" --type=utility --utility-sub-type=node.mojom.NodeService"),
	}
	// The same extension in a VS Code server over SSH, and on Windows.
	server := table{hook,
		p(90, 80, "codex", "/home/u/.vscode-server/extensions/openai.chatgpt-26.1209.21055-linux-x64/bin/linux-x86_64/codex app-server --analytics-default-enabled"),
		p(80, 1, "node", "/home/u/.vscode-server/cli/servers/Stable-abc/server/node /home/u/.vscode-server/cli/servers/Stable-abc/server/out/bootstrap-fork --type=extensionHost"),
	}
	windows := table{p(100, 90, "powershell.exe", "powershell.exe -NoProfile -Command simpleterm-hook hook codex"),
		p(90, 80, "codex.exe", `C:\Users\u\.vscode\extensions\openai.chatgpt-26.1209.21055-win32-x64\bin\windows-x86_64\codex.exe app-server --analytics-default-enabled`),
		p(80, 1, "Code.exe", `C:\Users\u\AppData\Local\Programs\Microsoft VS Code\Code.exe --type=utility`),
	}
	// Codex's daemon [measured 0.177.4 macOS], two TUIs in SSH tabs: one started as resume <session>.
	const sid = "019b2c3d-0000-7000-8000-000000000001"
	tui := func(pid int, args, mark string) fake {
		return fake{sys.Proc{Pid: pid, Ppid: 30, Comm: "codex"}, args, "ttys002", map[string]string{marker: mark}}
	}
	daemon := func(more ...fake) table {
		return append(table{hook,
			p(90, 1, "codex", "/Users/u/.codex/packages/app-server-daemon/releases/0.177.4-aarch64-apple-darwin/bin/codex app-server --listen unix:// --analytics-default-enabled --managed-daemon"),
			p(30, 31, "-zsh", "-zsh"), p(31, 1, "sshd", "sshd: u@ttys002")}, more...)
	}
	// Its launcher leaves --managed-daemon out for a binary that predates it; the session's TUI is there.
	oldDaemon := func(words string) table {
		return table{hook, p(90, 1, "codex", "/Users/u/.codex/packages/app-server-daemon/releases/0.160.0-aarch64-apple-darwin/bin/codex "+words),
			p(30, 31, "-zsh", "-zsh"), p(31, 1, "sshd", "sshd: u@ttys002"), tui(51, "codex resume "+sid, mkC)}
	}
	ide := Tab{St: "b", Mux: "unknown", N: -1}
	// (Windows does not look for the daemon's TUIs.)
	unbound := Tab{St: "c", Why: "daemon", Mux: "tmux", N: -1, Daemon: true}
	legacy := Tab{St: "c", Why: "daemon", Mux: "tmux", N: -1}
	for _, c := range []struct {
		name     string
		agent    string
		procs    table
		env      map[string]string
		want     Tab
		withTUIs *Tab // what the daemon's TUIs tell, where they are looked for
	}{
		{"orca", "codex", orca, stale, ide, nil},
		{"orca, herdr pane of the starting tab", "codex", orca, herdr, ide, nil},
		{"orca, nothing of a tab", "codex", orca, map[string]string{}, ide, nil},
		{"orca, the notify program", "codex-notify", orca, stale, ide, nil},
		{"vscode", "codex", vscode, stale, ide, nil},
		{"vscode, a marker of another form", "codex", vscode, map[string]string{"LC_SIMPLETERM_TAB": "st1-XYZ"}, ide, nil},
		{"vscode server", "codex", server, stale, ide, nil},
		{"vscode on windows", "codex", windows, stale, ide, nil},
		{"daemon, the session's TUI", "codex", daemon(tui(50, "codex", mkB), tui(51, "codex resume "+sid, mkC)), stale, unbound,
			&Tab{St: "a", Tm: mkC, Mux: "tmux", N: -1, Daemon: true, Judged: true, Bound: true, Tied: true}},
		{"daemon, no TUI of the session", "codex", daemon(tui(50, "codex", mkB), tui(51, "codex -C /w", mkC)), stale, unbound,
			&Tab{St: "c", Why: "daemon", Mux: "tmux", N: 2, Cl: []string{mkB, mkC}, Daemon: true}},
		{"daemon, the notify program", "codex-notify", daemon(tui(50, "codex", mkB), tui(51, "codex -C /w", mkC)), stale, unbound,
			&Tab{St: "c", Why: "daemon", Mux: "tmux", N: 2, Cl: []string{mkB, mkC}, Daemon: true}},
		// Outside every tab and multiplexer: the process that tells where the session began.
		{"daemon, the session's TUI at the desk", "codex", daemon(tui(50, "codex", mkB), tui(51, "codex resume "+sid, "")), stale, unbound,
			&Tab{St: "b", Mux: "tmux", N: -1, Daemon: true, Judged: true, Tied: true, TUI: 51}},
		{"daemon, the only TUI at the desk", "codex", daemon(tui(50, "codex", "")), stale, unbound,
			&Tab{St: "c", Why: "daemon", Mux: "tmux", N: 1, Daemon: true, Judged: true, TUI: 50}},
		{"daemon, the only TUI in a tab", "codex", daemon(tui(50, "codex", mkB)), stale, unbound,
			&Tab{St: "c", Why: "daemon", Mux: "tmux", N: 1, Cl: []string{mkB}, Daemon: true, Judged: true, Bound: true}},
		// --managed-daemon as the last word.
		{"daemon, its last word", "codex", table{hook, p(90, 1, "codex", "codex app-server --managed-daemon")}, stale, unbound,
			&Tab{St: "c", Why: "daemon", Mux: "tmux", N: 0, Daemon: true}},
		// Codex's daemon from a binary that predates --managed-daemon (its launcher leaves the flag
		// out): the default control socket tells it, and it is c daemon as before, not tied.
		{"daemon without the flag", "codex", oldDaemon("app-server --listen unix://"), stale, legacy, nil},
		{"daemon without the flag, remote control", "codex", oldDaemon("app-server --remote-control --listen unix://"), stale, legacy, nil},
		{"daemon without the flag, --listen=", "codex", table{hook, p(90, 1, "codex", "codex app-server --listen=unix://")}, herdr,
			Tab{St: "c", Why: "daemon", Mux: "herdr", N: -1}, nil},
		// Another socket is another program's.
		{"an app on its own socket", "codex", table{hook, p(90, 80, "codex", "codex app-server --listen unix:///tmp/app.sock"), p(80, 1, "node", "node app.js")},
			stale, ide, nil},
	} {
		env := c.env
		d := &detector{in: Input{Agent: c.agent, RawSID: sid}, p: newMemo(c.procs), start: 100, env: func(k string) string { return env[k] }}
		d.root = t.TempDir() // no container here
		d.proc = d.root
		d.run()
		want := c.want
		if c.withTUIs != nil && !sys.Windows {
			want = *c.withTUIs
		}
		want.Many = true // each has one process for all of its sessions
		if !reflect.DeepEqual(d.t, want) {
			t.Errorf("%s: %+v, want %+v", c.name, d.t, want)
		}
	}
}

// counting counts the reads of each process.
type counting struct {
	table
	n map[string]int
}

func (c counting) Get(pid int) (sys.Proc, bool) {
	c.n["get "+strconv.Itoa(pid)]++
	return c.table.Get(pid)
}
func (c counting) Args(pid int) string {
	c.n["args "+strconv.Itoa(pid)]++
	return c.table.Args(pid)
}

// One read of each ancestor for a whole run: the walk to a host and the walk to abduco or dtach.
func TestMemo(t *testing.T) {
	c := counting{table{
		{sys.Proc{Pid: 100, Ppid: 90, Comm: "sh"}, "sh -c x", "", nil},
		{sys.Proc{Pid: 90, Ppid: 80, Comm: "claude"}, "claude", "", nil},
		{sys.Proc{Pid: 80, Ppid: 70, Comm: "-zsh"}, "-zsh", "", nil},
		{sys.Proc{Pid: 70, Ppid: 1, Comm: "tmux"}, "tmux new -s w", "", nil},
	}, map[string]int{}}
	env := map[string]string{"LC_SIMPLETERM_TAB": mkA}
	d := &detector{in: Input{Agent: "claude"}, p: newMemo(c), start: 100, env: func(k string) string { return env[k] }}
	d.root, d.proc = t.TempDir(), t.TempDir()
	d.run()
	if d.t.Why != "mux" {
		t.Errorf("%+v", d.t)
	}
	for k, n := range c.n {
		if n != 1 {
			t.Errorf("%s read %d times", k, n)
		}
	}
	// Shells are not asked for their arguments.
	if c.n["args 100"]+c.n["args 80"] != 0 || c.n["args 90"] != 1 {
		t.Errorf("arguments read: %v", c.n)
	}
}

// standInMain is a stand-in process of TestSharedHostProcesses, this test program under the
// arguments of an agent: it starts the next of the command lines it was given, with the rest, or
// as the last one tells its pid; then it waits until its standard input ends.
func standInMain(spec string) {
	var cmds [][]string
	if err := json.Unmarshal([]byte(spec), &cmds); err != nil {
		return
	}
	var c *exec.Cmd
	if len(cmds) > 0 {
		exe, err := os.Executable()
		if err != nil {
			return
		}
		rest, _ := json.Marshal(cmds[1:])
		c = &exec.Cmd{Path: exe, Args: cmds[0], Env: append(sys.EnvWithout(os.Environ(), []string{"TABID_TEST_STANDIN"}), "TABID_TEST_STANDIN="+string(rest)),
			Stdin: os.Stdin, Stdout: os.Stdout, Stderr: os.Stderr}
		if c.Start() != nil {
			return
		}
	} else {
		_, _ = os.Stdout.WriteString(strconv.Itoa(os.Getpid()) + "\n")
	}
	_, _ = io.Copy(io.Discard, os.Stdin)
	if c != nil {
		_ = c.Wait()
	}
}

// The hosts as this system's process table shows them: real processes with an agent's
// arguments (the process table of macOS, Linux's /proc, Windows' command lines).
func TestSharedHostProcesses(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Skip(err)
	}
	// chain starts the command lines, each the parent of the next, and a last process that is no
	// agent (the hook's place); it gives the pids from the last up.
	chain := func(cmds ...[]string) []int {
		t.Helper()
		in, wr, err := os.Pipe()
		if err != nil {
			t.Fatal(err)
		}
		out, ow, err := os.Pipe()
		if err != nil {
			t.Fatal(err)
		}
		rest, _ := json.Marshal(append(cmds[1:], []string{"stand-in"}))
		c := &exec.Cmd{Path: exe, Args: cmds[0], Env: append(sys.EnvWithout(os.Environ(), []string{"TABID_TEST_STANDIN"}), "TABID_TEST_STANDIN="+string(rest)),
			Stdin: in, Stdout: ow, Stderr: os.Stderr}
		if err := c.Start(); err != nil {
			t.Fatal(err)
		}
		_ = in.Close()
		_ = ow.Close()
		t.Cleanup(func() {
			_ = wr.Close()
			done := make(chan struct{})
			go func() { _ = c.Wait(); close(done) }()
			select {
			case <-done:
			case <-time.After(10 * time.Second):
				_ = c.Process.Kill()
			}
			_ = out.Close()
		})
		line := make(chan string, 1)
		go func() {
			s, _ := bufio.NewReader(out).ReadString('\n')
			line <- strings.TrimSpace(s)
		}()
		var leaf int
		select {
		case s := <-line:
			n, ok := sys.Uint(s)
			if !ok {
				t.Fatalf("the stand-ins said %q", s)
			}
			leaf = int(n)
		case <-time.After(30 * time.Second):
			t.Fatal("the stand-ins did not start")
		}
		pt := sys.Table()
		pids := []int{leaf}
		for k := 0; k < len(cmds); k++ {
			p, ok := pt.Get(pids[len(pids)-1])
			if !ok {
				t.Fatalf("process %d cannot be read", pids[len(pids)-1])
			}
			pids = append(pids, p.Ppid)
		}
		if pids[len(pids)-1] != c.Process.Pid {
			t.Fatalf("ancestors %v, want %d at the top", pids, c.Process.Pid)
		}
		return pids
	}
	origin := func(start int) Origin {
		d := &detector{in: Input{Agent: "claude"}, p: newMemo(sys.Table()), start: start, top: os.Getpid()}
		return d.origin()
	}
	host := func(start int) bool { return origin(start).Host }
	versions := "/Users/u/.local/share/claude/versions/2.1.340"
	for _, c := range []struct {
		name string
		cmds [][]string
	}{
		{"claude background session", [][]string{{versions, "daemon", "run", "--origin", "transient"},
			{"claude bg-pty-host", "--bg-pty-host", "/tmp/p.sock", "200", "50", "--", versions, "--bg-spare", "/tmp/c.sock"},
			{"claude bg-spare", "--bg-spare", "/tmp/c.sock"}}},
		{"claude daemon", [][]string{{versions, "daemon", "run"}}},
		{"grok leader", [][]string{{"/home/u/.grok/downloads/grok-1.0.104-linux-x86_64", "agent", "leader"}}},
		{"copilot AHP host", [][]string{{"copilot", "--host-ahp"}}},
		{"agy remote control", [][]string{{"agy", "remote-control", "run"}}},
	} {
		pids := chain(c.cmds...)
		if !host(pids[0]) {
			t.Errorf("%s: no host above %v", c.name, pids)
		}
	}
	// Not hosts: each process of the chain on its own, by what the table says of it.
	pids := chain([]string{"claude", "--resume", "abc"}, []string{"grok"}, []string{"copilot", "--ahp"}, []string{"agy"})
	pt := sys.Table()
	for _, pid := range pids[1:] {
		p, ok := pt.Get(pid)
		if a := pt.Args(pid); !ok || a == "" || hostCmd(agentOf(p.Comm, strings.Fields(a))) {
			t.Errorf("process %d (%q, %q): a host", pid, p.Comm, a)
		}
	}
	// An agent another agent's session started (AhMunGa/simple-term#1590), through the stand-ins of a
	// shell (they are this program, so a shell only by its arguments): the hook's agent and the one
	// above it. The walk ends at this test's own process.
	for _, c := range []struct {
		name string
		cmds [][]string
		want Origin
	}{
		{"agy, zsh, claude -p", [][]string{{"agy", "--dangerously-skip-permissions"}, {"zsh", "-c", "claude -p x"}, {"claude", "-p", "x"}},
			Origin{Agent: "claude", Headless: true, Under: "agy"}},
		{"claude, bash, codex exec", [][]string{{"claude", "--model", "opus"}, {"bash", "-c", "codex exec x"}, {"codex", "exec", "x"}},
			Origin{Agent: "codex", Headless: true, Under: "claude"}},
		{"codex, sh, agy -p", [][]string{{"codex", "--no-daemon"}, {"sh", "-c", "agy -p x"}, {"agy", "-p", "x"}},
			Origin{Agent: "agy", Headless: true, Under: "codex"}},
		{"gemini, zsh, claude -p", [][]string{{"gemini"}, {"zsh", "-c", "claude -p x"}, {"claude", "-p", "x"}},
			Origin{Agent: "claude", Headless: true, Under: "gemini"}},
		{"claude, zsh, claude (the same agent)", [][]string{{"claude"}, {"zsh", "-c", "claude"}, {"claude"}},
			Origin{Agent: "claude", Under: "claude"}},
		{"claude -p in a grok leader's session", [][]string{{"grok", "agent", "leader"}, {"claude", "-p", "review"}},
			Origin{Agent: "claude", Headless: true, Under: "grok"}},
		// Not started by another agent: a tab's session, its launcher, a host's chain.
		{"a tab's claude", [][]string{{"claude", "--resume", "abc"}}, Origin{Agent: "claude"}},
		{"npm's codex launcher", [][]string{{"node", "/opt/homebrew/lib/node_modules/@openai/codex/bin/codex.js"}, {"codex"}},
			Origin{Agent: "codex"}},
		{"claude background session", [][]string{{versions, "daemon", "run"}, {"claude bg-spare", "--bg-spare", "/tmp/c.sock"}},
			Origin{Agent: "claude", Host: true}},
		{"claude -p a script runs", [][]string{{"make", "claude"}, {"sh", "-c", "claude -p x"}, {"claude", "-p", "x"}},
			Origin{Agent: "claude", Headless: true}},
	} {
		pids := chain(c.cmds...)
		if got := origin(pids[0]); got != c.want {
			t.Errorf("%s: %+v, want %+v", c.name, got, c.want)
		}
	}
}

// --- the agent that runs the hook (AhMunGa/simple-term#1590) ---------------------------------

func TestAgentOf(t *testing.T) {
	for _, c := range []struct {
		comm, args, name, rest string
	}{
		{"claude", "claude --model opus", "claude", "--model opus"},
		{"2.1.340", "/Users/u/.local/share/claude/versions/2.1.340 --resume x", "claude", "--resume x"},
		{"2.1.340", "/Users/u/Application Support/claude/versions/2.1.340 daemon run", "claude", "daemon run"},
		{"codex", "/Users/u/My Tools/codex exec x", "codex", "exec x"},
		{"codex.exe", "C:\\Users\\Claude Martin\\AppData\\Roaming\\npm\\codex.exe exec x", "codex", "exec x"},
		{"Code.exe", "C:\\Users\\Claude Martin\\AppData\\Local\\Programs\\Microsoft VS Code\\Code.exe --type=renderer", "", ""},
		{"node", "node --no-warnings /usr/lib/node_modules/@anthropic-ai/claude-code/cli.js -p hi", "claude", "-p hi"},
		{"node", "node /opt/homebrew/lib/node_modules/@openai/codex/bin/codex.js exec x", "codex", "exec x"},
		{"node", "node /opt/homebrew/lib/node_modules/@google/gemini-cli/dist/index.js -p x", "gemini", "-p x"},
		{"node", "node /opt/homebrew/bin/gemini", "gemini", ""},
		{"bun", "bun /x/opencode.js run go", "opencode", "run go"},
		{"node.exe", "C:\\Program Files\\nodejs\\node.exe C:\\Users\\u\\AppData\\Roaming\\npm\\node_modules\\@github\\copilot\\index.js -p x", "copilot", "-p x"},
		{"grok-1.0.104-ma", "/Users/u/.grok/downloads/grok-1.0.104-macos-aarch64 -p x", "grok", "-p x"},
		{"opencode.exe", "/opt/homebrew/lib/node_modules/@opencode/cli/bin/opencode.exe serve --service", "opencode", "serve --service"},
		{"copilotd", "", "copilotd", ""},
		// A word after the program is its argument, never a program.
		{"make", "make claude", "", ""},
		{"node", "node /opt/homebrew/bin/npm run codex", "", ""},
		{"bash", "bash -c claude -p x", "", ""},
		{"tail", "tail -f logs/claude", "", ""},
		{"vim", "/usr/bin/vim notes/claude", "", ""},
		// Words are joined only where the command name says so, never because a path is not there.
		{"vim", "/nonexistent/vim notes/claude", "", ""},
		{"vim", "vim notes/claude", "", ""},
		{"vim.exe", "C:\\nonexistent\\vim.exe notes\\claude", "", ""},
		{"nvim", "/nonexistent/vim notes/claude", "", ""},
		{"", "/nonexistent/vim notes/claude", "", ""},
		{"node", "node /nonexistent/dir with space/codex.js exec", "", ""},
		{"node", "node /nonexistent/vim notes/claude", "", ""},
		{"copilot-runtime", "/Applications/x/copilot-runtime --headless", "", ""},
		{"node", "node server.js", "", ""},
		{"node", "node", "", ""},
		{"", "", "", ""},
	} {
		name, rest := agentOf(c.comm, strings.Fields(c.args))
		if name != c.name || strings.Join(rest, " ") != c.rest {
			t.Errorf("%q %q: %q %q, want %q %q", c.comm, c.args, name, rest, c.name, c.rest)
		}
	}
	// A runtime's script in a folder with blanks that is there.
	dir := filepath.Join(t.TempDir(), "my tools", "codex dir")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	script := filepath.Join(dir, "codex.js")
	if err := os.WriteFile(script, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	for _, args := range []string{"node " + script + " exec x", "node --no-warnings " + script + " exec x"} {
		if name, rest := agentOf("node", strings.Fields(args)); name != "codex" || strings.Join(rest, " ") != "exec x" {
			t.Errorf("%q: %q %q, want codex exec x", args, name, rest)
		}
	}
	// The same words with a folder that is not there name nothing.
	if name, _ := agentOf("node", strings.Fields("node "+filepath.Join(filepath.Dir(dir), "gone dir", "codex.js")+" exec")); name != "" {
		t.Errorf("a script that is not there: %q", name)
	}
}

func TestHeadless(t *testing.T) {
	for _, c := range []struct {
		args string
		want bool
	}{
		{"claude -p fix it", true}, {"claude --model opus --print", true}, {"claude --output-format json -p x", true},
		{"claude", false}, {"claude --model opus --permission-mode auto", false}, {"claude --resume abc", false},
		{"claude -- -p", false}, {"claude bg-spare --bg-spare /tmp/c.sock", false},
		{"codex exec fix it", true}, {"codex e fix it", true}, {"codex -C /w exec --json x", true}, {"codex review", true},
		{"codex mcp-server", true}, {"codex", false}, {"codex resume x", false}, {"codex -a never -- exec the plan", false},
		{"codex app-server --listen unix:// --managed-daemon", false}, {"codex --frobnicate exec x", false},
		{"agy -p x", true}, {"agy --print x", true}, {"agy --prompt=x", true}, {"agy --prompt-interactive x", false},
		{"agy --dangerously-skip-permissions", false}, {"agy remote-control run", false},
		{"grok -p x", true}, {"grok --single x", true}, {"grok --prompt-file f", true}, {"grok --prompt-json {}", true},
		{"grok", false}, {"grok agent leader", false},
		{"copilot -p x", true}, {"copilot --prompt x", true}, {"copilot --ahp", false}, {"copilot --host-ahp", false},
		{"opencode run go", true}, {"opencode", false}, {"opencode -c", false}, {"opencode serve --service", false},
		{"opencode --prompt x", false}, {"opencode /w", false},
		{"gemini -p x", true}, {"gemini --prompt x", true}, {"gemini -i x", false}, {"gemini", false},
	} {
		name, rest := agentOf("", strings.Fields(c.args))
		if got := headless(name, rest); got != c.want {
			t.Errorf("%q: %v, want %v", c.args, got, c.want)
		}
	}
}

// Which agent runs the hook, by its ancestors: the nearest agent, its own processes right above
// it, and an agent above those that started it.
func TestOrigin(t *testing.T) {
	p := func(pid, ppid int, comm, args string) fake {
		return fake{sys.Proc{Pid: pid, Ppid: ppid, Comm: comm}, args, "", nil}
	}
	// The pane's shell under a multiplexer, a tab's login shell under sshd.
	herdrPane := table{p(30, 31, "-zsh", "-zsh"), p(31, 32, "herdr", "/opt/homebrew/bin/herdr server"), p(32, 33, "herdr", "herdr"),
		p(33, 1, "-zsh", "-zsh")}
	sshTab := table{p(30, 31, "-zsh", "-zsh"), p(31, 1, "sshd", "sshd: u@ttys001")}
	at := func(top table, procs ...fake) table { return append(append(table{}, procs...), top...) }
	for _, c := range []struct {
		name  string
		procs table
		want  Origin
	}{
		// The incident: a claude -p that agy ran in its herdr pane (AhMunGa/simple-term#1590).
		{"agy, zsh, claude -p", at(herdrPane, p(100, 90, "sh", "/bin/sh -c hook"), p(90, 80, "2.1.340", "claude -p review this"),
			p(80, 70, "zsh", "zsh -c claude -p review this"), p(70, 30, "agy", "agy --dangerously-skip-permissions")),
			Origin{Agent: "claude", Headless: true, Under: "agy"}},
		{"claude, bash, codex exec", at(sshTab, p(100, 90, "zsh", "zsh -lc hook"), p(90, 80, "codex", "codex exec fix it"),
			p(80, 70, "bash", "bash -c codex exec fix it"), p(70, 30, "2.1.340", "claude --model opus")),
			Origin{Agent: "codex", Headless: true, Under: "claude"}},
		{"codex, sh, agy -p", at(sshTab, p(100, 90, "sh", "sh -c hook"), p(90, 80, "agy", "agy -p go"), p(80, 70, "sh", "sh -c agy -p go"),
			p(70, 30, "codex", "codex --no-daemon")), Origin{Agent: "agy", Headless: true, Under: "codex"}},
		{"grok, zsh, copilot -p", at(sshTab, p(100, 90, "sh", "sh -c hook"), p(90, 80, "node", "node /usr/lib/node_modules/@github/copilot/index.js -p x"),
			p(80, 70, "zsh", "zsh -c copilot -p x"), p(70, 30, "grok", "grok")), Origin{Agent: "copilot", Headless: true, Under: "grok"}},
		{"copilot, bash, grok -p", at(sshTab, p(100, 90, "sh", "sh -c hook"), p(90, 80, "grok-1.0.104-ma", "/Users/u/.grok/downloads/grok-1.0.104-macos-aarch64 -p x"),
			p(80, 70, "bash", "bash -c grok -p x"), p(70, 30, "copilot", "copilot")), Origin{Agent: "grok", Headless: true, Under: "copilot"}},
		{"opencode, sh, claude -p", at(sshTab, p(100, 90, "sh", "sh -c hook"), p(90, 80, "claude", "claude -p x"), p(80, 70, "sh", "sh -c claude -p x"),
			p(70, 30, "opencode", "opencode")), Origin{Agent: "claude", Headless: true, Under: "opencode"}},
		{"gemini, zsh, claude -p", at(sshTab, p(100, 90, "sh", "sh -c hook"), p(90, 80, "claude", "claude -p x"), p(80, 70, "zsh", "zsh -c claude -p x"),
			p(70, 30, "node", "node /opt/homebrew/bin/gemini")), Origin{Agent: "claude", Headless: true, Under: "gemini"}},
		// Through a test runner and npm: other programs between are passed over.
		{"claude, make, npm, node, opencode run", at(sshTab, p(100, 90, "opencode", "opencode run go"), p(90, 80, "node", "node /usr/bin/npm run e2e"),
			p(80, 70, "make", "make e2e"), p(70, 60, "zsh", "zsh -c make e2e"), p(60, 30, "claude", "claude")),
			Origin{Agent: "opencode", Headless: true, Under: "claude"}},
		// An MCP server one agent started itself, with no shell between: another agent's still.
		{"claude, codex mcp-server", at(sshTab, p(100, 90, "sh", "sh -c hook"), p(90, 70, "codex", "codex mcp-server"), p(70, 30, "claude", "claude")),
			Origin{Agent: "codex", Headless: true, Under: "claude"}},
		// Copilot CLI's daemon is Copilot's own: a session it started is its own.
		{"copilotd's session", at(sshTab, p(100, 90, "sh", "sh -c hook"), p(90, 80, "copilot", "copilot --resume x"), p(80, 1, "copilotd", "")),
			Origin{Agent: "copilot", Host: true}},
		// Not started by another agent: a pane's or a tab's session, its launcher, a host's chain.
		{"claude in a herdr pane", at(herdrPane, p(100, 90, "sh", "sh -c hook"), p(90, 30, "2.1.340", "claude --model opus")), Origin{Agent: "claude"}},
		{"agy in a tab", at(sshTab, p(100, 90, "sh", "sh -c hook"), p(90, 30, "agy", "agy")), Origin{Agent: "agy"}},
		{"claude -p in a tab", at(sshTab, p(100, 90, "sh", "sh -c hook"), p(90, 30, "claude", "claude -p x")), Origin{Agent: "claude", Headless: true}},
		{"npm's codex launcher", at(sshTab, p(100, 90, "zsh", "zsh -lc hook"), p(90, 80, "codex", "codex resume x"),
			p(80, 30, "node", "node /opt/homebrew/lib/node_modules/@openai/codex/bin/codex.js resume x")), Origin{Agent: "codex"}},
		{"codex's daemon", table{p(100, 90, "sh", "sh -c hook"), p(90, 80, "codex", "/Users/u/.codex/packages/app-server-daemon/releases/0.177.4/bin/codex app-server --listen unix:// --managed-daemon"),
			p(80, 1, "codex", "/Users/u/.codex/packages/app-server-daemon/releases/0.177.4/bin/codex app-server daemon pid-update-loop")}, Origin{Agent: "codex"}},
		{"claude background session", table{p(100, 90, "sh", "sh -c hook"), p(90, 80, "2.1.340", "claude bg-spare --bg-spare /tmp/c.sock"),
			p(80, 70, "2.1.340", "claude bg-pty-host --bg-pty-host /tmp/p.sock 200 50 -- /Users/u/.local/share/claude/versions/2.1.340 --bg-spare /tmp/c.sock"),
			p(70, 1, "2.1.340", "/Users/u/.local/share/claude/versions/2.1.340 daemon run --origin transient")}, Origin{Agent: "claude", Host: true}},
		{"grok leader", table{p(100, 60, "sh", "sh -c hook"), p(60, 1, "grok", "grok agent leader")}, Origin{Agent: "grok", Host: true}},
		// A claude -p that a background session's command ran is that session's.
		{"claude bg-spare, zsh, claude -p", table{p(100, 95, "sh", "sh -c hook"), p(95, 94, "2.1.340", "claude -p x"), p(94, 90, "zsh", "zsh -c claude -p x"),
			p(90, 80, "2.1.340", "claude bg-spare --bg-spare /tmp/c.sock"), p(80, 1, "2.1.340", "/Users/u/.local/share/claude/versions/2.1.340 daemon run")},
			Origin{Agent: "claude", Headless: true, Under: "claude"}},
		// Words after another program name none: an agent a Makefile or a package script starts.
		{"make claude", at(sshTab, p(100, 90, "sh", "sh -c hook"), p(90, 80, "claude", "claude"), p(80, 70, "sh", "sh -c claude"), p(70, 30, "make", "make claude")),
			Origin{Agent: "claude"}},
		{"npm run codex", at(sshTab, p(100, 90, "sh", "sh -c hook"), p(90, 80, "codex", "codex"), p(80, 70, "sh", "sh -c codex"),
			p(70, 30, "node", "node /opt/homebrew/bin/npm run codex")), Origin{Agent: "codex"}},
		// The walk ends at a multiplexer, the way into the machine and what cannot be read.
		{"an agent beyond the pane's server", table{p(100, 90, "sh", "sh -c hook"), p(90, 80, "claude", "claude"), p(80, 70, "-zsh", "-zsh"),
			p(70, 60, "tmux", "tmux new -s w"), p(60, 1, "agy", "agy")}, Origin{Agent: "claude"}},
		{"an agent beyond sshd", table{p(100, 90, "sh", "sh -c hook"), p(90, 80, "claude", "claude"), p(80, 1, "sshd", "sshd: u"), p(1, 0, "agy", "agy")},
			Origin{Agent: "claude"}},
		{"a parent that cannot be read", table{p(100, 90, "sh", "sh -c hook"), p(90, 999, "claude", "claude -p x")}, Origin{Agent: "claude", Headless: true}},
		// Parent ids that come back to a process already read (Windows hands a gone process's id out
		// again): the walk ends there.
		{"its own processes in a loop", table{p(100, 90, "sh", "sh -c hook"), p(90, 80, "codex", "codex app-server --managed-daemon"),
			p(80, 90, "codex", "codex app-server daemon pid-update-loop")}, Origin{Agent: "codex"}},
		{"a loop above it", table{p(100, 90, "sh", "sh -c hook"), p(90, 80, "claude", "claude -p x"), p(80, 70, "zsh", "zsh -c claude -p x"),
			p(70, 80, "x", "x")}, Origin{Agent: "claude", Headless: true}},
		{"a loop back to the hook's agent", table{p(100, 90, "sh", "sh -c hook"), p(90, 80, "claude", "claude"), p(80, 90, "zsh", "zsh")},
			Origin{Agent: "claude"}},
		{"its own processes, 7 of them", table{p(100, 90, "sh", ""), p(90, 91, "codex", "codex"), p(91, 92, "codex", "codex"),
			p(92, 93, "codex", "codex"), p(93, 94, "codex", "codex"), p(94, 95, "codex", "codex"), p(95, 96, "codex", "codex"),
			p(96, 97, "codex", "codex"), p(97, 1, "claude", "claude")}, Origin{Agent: "codex"}},
		{"no agent", table{p(100, 80, "sh", "sh -c hook"), p(80, 1, "-zsh", "-zsh")}, Origin{}},
		// 6 steps at most to the hook's agent, then 8 above its own processes.
		{"an agent 7 steps up", table{p(100, 101, "sh", ""), p(101, 102, "x1", "x1"), p(102, 103, "x2", "x2"), p(103, 104, "x3", "x3"),
			p(104, 105, "x4", "x4"), p(105, 106, "x5", "x5"), p(106, 1, "claude", "claude")}, Origin{}},
		{"another agent 9 steps above", table{p(100, 90, "sh", ""), p(90, 1001, "claude", "claude -p x"), p(1001, 1002, "a1", "a1"),
			p(1002, 1003, "a2", "a2"), p(1003, 1004, "a3", "a3"), p(1004, 1005, "a4", "a4"), p(1005, 1006, "a5", "a5"), p(1006, 1007, "a6", "a6"),
			p(1007, 1008, "a7", "a7"), p(1008, 1009, "a8", "a8"), p(1009, 1, "agy", "agy")}, Origin{Agent: "claude", Headless: true}},
		{"another agent 8 steps above", table{p(100, 90, "sh", ""), p(90, 1001, "claude", "claude -p x"), p(1001, 1002, "a1", "a1"),
			p(1002, 1003, "a2", "a2"), p(1003, 1004, "a3", "a3"), p(1004, 1005, "a4", "a4"), p(1005, 1006, "a5", "a5"), p(1006, 1007, "a6", "a6"),
			p(1007, 1009, "a7", "a7"), p(1009, 1, "agy", "agy")}, Origin{Agent: "claude", Headless: true, Under: "agy"}},
	} {
		d := &detector{p: newMemo(c.procs), start: 100}
		if got := d.origin(); got != c.want {
			t.Errorf("%s: %+v, want %+v", c.name, got, c.want)
		}
	}
	// Nothing can be read (the tests' none): no origin.
	if o := (&detector{p: sys.NoProcs{}, off: true, start: 100}).origin(); o != (Origin{}) {
		t.Errorf("no process read: %+v", o)
	}
}

// The variables of a multiplexer are the hook's own only inside that multiplexer's server
// (AhMunGa/simple-term#1590).
func TestMuxInherited(t *testing.T) {
	t.Setenv("PATH", t.TempDir()) // no tmux or Zellij of this machine answers for the made-up panes
	// (zellij itself is asked for its clients: never those of a session that runs on this host.)
	t.Setenv("ZELLIJ_SOCKET_DIR", t.TempDir())
	p := func(pid, ppid int, comm, args string) fake {
		return fake{sys.Proc{Pid: pid, Ppid: ppid, Comm: comm}, args, "", nil}
	}
	agent := table{p(100, 90, "sh", "sh -c hook"), p(90, 80, "claude", "claude"), p(80, 70, "-zsh", "-zsh")}
	under := func(server ...fake) table {
		tb := append(table{}, agent...)
		if len(server) == 0 {
			tb[2].Ppid = 1
		}
		return append(tb, server...)
	}
	tmuxEnv := map[string]string{"LC_SIMPLETERM_TAB": mkA, "TMUX": "/tmp/tmux-501/default,9,0", "TMUX_PANE": "%3"}
	herdrEnv := map[string]string{"LC_SIMPLETERM_TAB": mkA, "HERDR_ENV": "1", "HERDR_PANE_ID": "w1:p1", "HERDR_SESSION": "s2"}
	zellijEnv := map[string]string{"LC_SIMPLETERM_TAB": mkA, "SIMPLETERM": "1", "ZELLIJ": "0", "ZELLIJ_PANE_ID": "3",
		"ZELLIJ_SESSION_ID": "bbfe833db359", "ZELLIJ_SESSION_NAME": "다른 이름"}
	both := map[string]string{"TMUX": tmuxEnv["TMUX"], "TMUX_PANE": "%3"}
	for k, v := range zellijEnv {
		both[k] = v
	}
	mux := func(m, pane, msess, msock string) Tab {
		return Tab{St: "c", Why: "mux", Mux: m, Pane: pane, MSess: msess, MSock: msock, N: -1}
	}
	// Orca 1.4.316: its terminals run below its daemon, under its own Node or its app.
	leaf := "81280a2b-f802-435b-b7a0-4d67b76cae1e"
	orcaEnv := map[string]string{"LC_SIMPLETERM_TAB": mkA, "TERM_PROGRAM": "Orca", "ORCA_PANE_KEY": "5e80e60a-d8ac-4eae-9688-0c41f78be507:" + leaf}
	chatEnv := map[string]string{"ORCA_PANE_KEY": "structured-agent-session-76e33f1b-c69a-4194-beff-19f716d85267:" + leaf}
	orcaTmux := map[string]string{"TMUX": tmuxEnv["TMUX"], "TMUX_PANE": "%3", "ORCA_PANE_KEY": orcaEnv["ORCA_PANE_KEY"]}
	daemon := p(70, 1, "node", "/d/orca/runtimes/node-ba70/bin/node --max-semi-space-size=4 /d/orca/0.1.0/daemon-entry.js --socket /d/orca/daemon/daemon-v75.sock")
	helper := p(70, 1, "Orca Helper", "/Applications/Orca.app/Contents/Frameworks/Orca Helper.app/Contents/MacOS/Orca Helper /d/app.asar.unpacked/daemon-entry.js --socket /d/orca/daemon/daemon-v75.sock")
	inherited := Tab{St: "c", Why: "daemon", Mux: "unknown", N: -1}
	for _, c := range []struct {
		name  string
		procs table
		env   map[string]string
		want  Tab
	}{
		{"in tmux", under(p(70, 1, "tmux", "tmux new -s w")), tmuxEnv, mux("tmux", "%3", "", "/tmp/tmux-501/default")},
		{"in tmux, Linux", under(p(70, 1, "tmux: server", "tmux new -s w")), tmuxEnv, mux("tmux", "%3", "", "/tmp/tmux-501/default")},
		{"in herdr", under(p(70, 60, "herdr", "/opt/homebrew/bin/herdr server"), p(60, 1, "herdr", "herdr")), herdrEnv,
			Tab{St: "c", Why: "mux", Mux: "herdr", Pane: "w1:p1", MSess: "s2", N: 0}}, // (no client of the session s2)
		// Out of the pane: an app or a run that left it keeps its variables.
		{"tmux variables outside tmux", under(), tmuxEnv, inherited},
		{"herdr variables outside herdr", under(), herdrEnv, inherited},
		{"herdr variables under a herdr client only", under(p(70, 1, "herdr", "herdr --session s2")), herdrEnv, inherited},
		// Inside another multiplexer: that one, without the pane it does not run in.
		{"tmux variables inside herdr", under(p(70, 1, "herdr", "herdr server")), tmuxEnv, mux("herdr", "", "", "")},
		{"tmux variables inside dtach", under(p(70, 1, "dtach", "dtach -c /tmp/d bash")), tmuxEnv, mux("", "", "", "")},
		// What cannot be read leaves them.
		{"a parent that cannot be read", table{p(100, 90, "sh", "sh -c hook"), p(90, 999, "claude", "claude")}, tmuxEnv, mux("tmux", "%3", "", "/tmp/tmux-501/default")},
		// Zellij: the marker in its pane is that of the tab that started its server.
		{"in Zellij", under(p(70, 1, "zellij", "/opt/homebrew/bin/zellij --server /tmp/z/contract_version_1/bbfe833db359")), zellijEnv, mux("zellij", "terminal_3", "bbfe833db359", "")},
		{"in Zellij before the session id", under(p(70, 1, "zellij", "zellij --server /tmp/z/w")),
			map[string]string{"LC_SIMPLETERM_TAB": mkA, "ZELLIJ": "0", "ZELLIJ_PANE_ID": "3", "ZELLIJ_SESSION_NAME": "w"}, mux("zellij", "terminal_3", "w", "")},
		{"in Zellij, no number of a pane", under(p(70, 1, "zellij", "zellij --server /tmp/z/w")), map[string]string{"LC_SIMPLETERM_TAB": mkA, "ZELLIJ": "0"}, mux("zellij", "", "", "")},
		{"in Zellij, its variables dropped (sudo)", under(p(70, 1, "zellij", "zellij --server /tmp/z/w")), map[string]string{"LC_SIMPLETERM_TAB": mkA}, mux("zellij", "", "", "")},
		{"Zellij variables outside Zellij", under(), zellijEnv, inherited},
		{"Zellij variables under a Zellij client only", under(p(70, 1, "zellij", "zellij attach w")), zellijEnv, inherited},
		// One inside the other, each keeping the other's variables: the nearest server's pane.
		{"tmux inside Zellij", under(p(70, 1, "tmux: server", "tmux")), both, mux("tmux", "%3", "", "/tmp/tmux-501/default")},
		{"Zellij inside tmux", under(p(70, 1, "zellij", "zellij --server /tmp/z/w")), both, mux("zellij", "terminal_3", "bbfe833db359", "")},
		{"tmux and Zellij, a parent that cannot be read", table{p(100, 90, "sh", "sh -c hook"), p(90, 999, "claude", "claude")}, both, mux("unknown", "", "", "")},
		// Orca: the leaf of its pane key is the pane.
		{"in an Orca terminal", under(daemon), orcaEnv, mux("orca", leaf, "", "")},
		{"in a terminal of the Orca app", under(helper), orcaEnv, mux("orca", leaf, "", "")},
		{"in an Orca chat", under(p(70, 1, "Orca", "/Applications/Orca.app/Contents/MacOS/Orca")), chatEnv, mux("orca", leaf, "", "")},
		{"in a chat of an Orca started inside tmux", under(p(70, 60, "node", "node /d/orca/orcad-server.js"), p(60, 1, "tmux: server", "tmux")),
			map[string]string{"TMUX": tmuxEnv["TMUX"], "TMUX_PANE": "%3", "ORCA_PANE_KEY": chatEnv["ORCA_PANE_KEY"]}, mux("orca", leaf, "", "")},
		{"in a chat of the Linux app started inside tmux", under(p(70, 60, "orca-ide", "/opt/Orca/orca-ide --type=x --serve"), p(60, 1, "tmux: server", "tmux")),
			map[string]string{"TMUX": tmuxEnv["TMUX"], "TMUX_PANE": "%3", "ORCA_PANE_KEY": chatEnv["ORCA_PANE_KEY"]}, mux("orca", leaf, "", "")},
		{"in a chat of orcad.js started inside tmux", under(p(70, 60, "node", "node /d/orca/orcad.js serve"), p(60, 1, "tmux: server", "tmux")),
			map[string]string{"TMUX": tmuxEnv["TMUX"], "TMUX_PANE": "%3", "ORCA_PANE_KEY": chatEnv["ORCA_PANE_KEY"]}, mux("orca", leaf, "", "")},
		{"in a chat of orcad.js on Linux started inside tmux", under(p(70, 60, "MainThread", "node /d/orca/orcad.js serve"), p(60, 1, "tmux: server", "tmux")),
			map[string]string{"TMUX": tmuxEnv["TMUX"], "TMUX_PANE": "%3", "ORCA_PANE_KEY": chatEnv["ORCA_PANE_KEY"]}, mux("orca", leaf, "", "")},
		{"in an Orca terminal on Linux", under(p(70, 1, "MainThread", "/d/orca/node /d/orca/daemon-entry.js --socket /d/s.sock")), orcaEnv, mux("orca", leaf, "", "")},
		{"in an Orca terminal on Linux, Node 26", under(p(70, 1, "node-MainThread", "/d/orca/node /d/orca/daemon-entry.js --socket /d/s.sock")), orcaEnv, mux("orca", leaf, "", "")},
		{"in a chat of orcad alone started inside tmux", under(p(70, 60, "orcad", "/usr/lib/orca/orcad serve"), p(60, 1, "tmux: server", "tmux")),
			map[string]string{"TMUX": tmuxEnv["TMUX"], "TMUX_PANE": "%3", "ORCA_PANE_KEY": chatEnv["ORCA_PANE_KEY"]}, mux("orca", leaf, "", "")},
		{"tmux started by an Orca chat", under(p(70, 60, "tmux: server", "tmux"), p(60, 1, "node", "node /d/orca/orcad-server.js")),
			map[string]string{"TMUX": tmuxEnv["TMUX"], "TMUX_PANE": "%3", "ORCA_PANE_KEY": chatEnv["ORCA_PANE_KEY"]}, mux("tmux", "%3", "", "/tmp/tmux-501/default")},
		{"Orca variables outside Orca", under(), orcaEnv, inherited},
		{"Orca variables under another node", under(p(70, 1, "node", "node server.js")), orcaEnv, inherited},
		{"tmux inside an Orca terminal", under(p(70, 1, "tmux: server", "tmux")), orcaTmux, mux("tmux", "%3", "", "/tmp/tmux-501/default")},
		{"Orca started inside tmux", under(daemon), orcaTmux, mux("orca", leaf, "", "")},
		{"tmux and Orca, a parent that cannot be read", table{p(100, 90, "sh", "sh -c hook"), p(90, 999, "claude", "claude")}, orcaTmux, mux("unknown", "", "", "")},
		// No variables: abduco and dtach among the ancestors, else the marker.
		{"inside abduco", under(p(70, 1, "abduco", "abduco -c w zsh")), map[string]string{"LC_SIMPLETERM_TAB": mkA}, mux("", "", "", "")},
		{"a tmux server without its variables", under(p(70, 1, "tmux", "tmux new -s w")), map[string]string{"LC_SIMPLETERM_TAB": mkA}, mux("tmux", "", "", "")},
		{"a tab of an sshd started in a tmux pane", under(p(70, 60, "sshd-session", "sshd-session: u@ttys001"), p(60, 50, "sshd", "sshd -D"), p(50, 1, "tmux", "tmux new -s w")),
			map[string]string{"LC_SIMPLETERM_TAB": mkA}, Tab{St: "a", Tm: mkA, N: -1}},
	} {
		env := c.env
		d := &detector{in: Input{Agent: "claude"}, p: newMemo(c.procs), start: 100, env: func(k string) string { return env[k] }}
		d.root, d.proc = t.TempDir(), t.TempDir()
		if d.run(); !reflect.DeepEqual(d.t, c.want) {
			t.Errorf("%s: %+v, want %+v", c.name, d.t, c.want)
		}
	}
	// An OpenCode 2.x hook bound to one TUI has that TUI's variables, not its service's.
	env := herdrEnv
	d := &detector{in: Input{Agent: "opencode", OC2: true, Claims: "one"}, p: newMemo(under()), start: 100, env: func(k string) string { return env[k] }}
	d.root, d.proc = t.TempDir(), t.TempDir()
	if d.run(); d.t.Mux != "herdr" || d.t.Pane != "w1:p1" || d.t.Why != "mux" {
		t.Errorf("OpenCode 2.x bound to one TUI: %+v", d.t)
	}
	// With the variables of two multiplexers, the TUI's ancestors say which count, whatever
	// the service runs under.
	for _, c := range []struct {
		server fake
		want   Tab
	}{
		{p(41, 1, "tmux: server", "tmux"), mux("tmux", "%3", "", "/tmp/tmux-501/default")},
		{p(41, 1, "zellij", "zellij --server /tmp/z/w"), mux("zellij", "terminal_3", "bbfe833db359", "")},
		{p(41, 1, "dtach", "dtach -c /tmp/d opencode"), mux("", "", "", "")},
		{p(41, 1, "-zsh", "-zsh"), inherited},
	} {
		procs := append(under(p(70, 1, "zellij", "zellij --server /tmp/z/x")), p(40, 41, "opencode", "opencode"), c.server)
		d := &detector{in: Input{Agent: "opencode", OC2: true, Claims: "one", Pid: 40}, off: true, p: newMemo(procs), start: 100, env: func(k string) string { return both[k] }}
		if d.run(); !reflect.DeepEqual(d.t, c.want) {
			t.Errorf("OpenCode 2.x, its TUI under %s: %+v, want %+v", c.server.Comm, d.t, c.want)
		}
	}
}

func TestZellijClient(t *testing.T) {
	type got struct {
		shows, other bool
		sess         string
	}
	for args, want := range map[string]got{
		"zellij": {true, false, ""}, "zellij -s work": {true, false, "work"}, "zellij --session=work": {true, false, "work"},
		"zellij attach work": {true, false, "work"}, "zellij a -c work": {true, false, "work"}, "zellij attach": {true, false, ""},
		"zellij --config-dir /c attach work": {true, false, "work"}, "/opt/homebrew/bin/zellij -l action": {true, false, ""},
		"zellij --server /tmp/z/w": {}, "zellij -s work action list-panes": {}, "zellij events": {}, "zellij ls": {}, "zellij run -- top": {},
		// A value with a blank comes split.
		"zellij -s my work": {false, true, ""}, "zellij --config-dir /Users/u/Library/Application Support/z attach work": {false, true, ""},
		"zellij terminal work": {false, true, ""}, "zellij web --start": {false, true, ""}, "zellij watch work": {false, true, ""},
	} {
		if shows, other, sess := zellijClient(args); (got{shows, other, sess}) != want {
			t.Errorf("%q: %v %v %q, want %v", args, shows, other, sess, want)
		}
	}
}

// A script (simpleterm notify or ask, the doctor) that an agent's session runs has that
// session's environment: the place is the one that agent's hook would say, so a shared host's
// inherited marker never names a tab (if/hook-tab-identity#shared-host, if/event-v2#script).
func TestScriptOrigin(t *testing.T) {
	p := func(pid, ppid int, comm, args string) fake {
		return fake{sys.Proc{Pid: pid, Ppid: ppid, Comm: comm}, args, "", nil}
	}
	plain := map[string]string{"LC_SIMPLETERM_TAB": mkA, "SIMPLETERM": "1"}
	tm := map[string]string{"LC_SIMPLETERM_TAB": mkA, "SIMPLETERM": "1", "TMUX": "/tmp/tmux-501/default,99,0", "TMUX_PANE": "%3"}
	script := p(100, 95, "bash", "bash ./deploy.sh")
	daemon := "/Users/u/.codex/packages/app-server-daemon/releases/0.177.4-aarch64-apple-darwin/bin/codex app-server --listen unix:// --analytics-default-enabled --managed-daemon"
	for _, c := range []struct {
		name  string
		procs table
		hook  Input // that agent's own hook
		st    string
		why   string
	}{
		// Codex's daemon (parent 1, started from tab A), its command's sandbox and shell.
		{"codex daemon", table{script, p(95, 92, "zsh", "/bin/zsh -lc ./deploy.sh"), p(92, 90, "sandbox-exec", "/usr/bin/sandbox-exec -p x -- /bin/zsh -lc ./deploy.sh"),
			p(90, 1, "codex", daemon)}, Input{Agent: "codex"}, "c", "daemon"},
		{"codex daemon, an older binary", table{script, p(95, 90, "zsh", "/bin/zsh -lc ./deploy.sh"),
			p(90, 1, "codex", "/opt/homebrew/bin/codex app-server --listen unix://")}, Input{Agent: "codex"}, "c", "daemon"},
		{"another app's codex app-server", table{script, p(95, 90, "zsh", "/bin/zsh -lc ./deploy.sh"), p(90, 80, "codex", "/opt/homebrew/bin/codex app-server"),
			p(80, 1, "node", "node app.js")}, Input{Agent: "codex"}, "b", ""},
		{"an OpenCode 2.x service", table{script, p(95, 90, "zsh", "/bin/zsh -c ./deploy.sh"), p(90, 1, "opencode", "opencode serve --port 4096")},
			Input{Agent: "opencode", OC2: true}, "c", "daemon"},
		{"claude background session", table{script, p(95, 90, "zsh", "/bin/zsh -c ./deploy.sh"), p(90, 80, "claude", "claude --bg-spare"),
			p(80, 1, "claude", "claude daemon run --origin transient")}, Input{Agent: "claude"}, "c", "daemon"},
		// The tab's own sessions: its marker (tmux: the pane).
		{"codex in a tab", table{script, p(95, 90, "zsh", "/bin/zsh -lc ./deploy.sh"), p(90, 30, "codex", "codex"), p(30, 31, "-zsh", "-zsh"),
			p(31, 1, "sshd", "sshd: u@ttys002")}, Input{Agent: "codex"}, "a", ""},
		{"claude in a tab", table{script, p(95, 90, "zsh", "/bin/zsh -c ./deploy.sh"), p(90, 30, "claude", "claude"), p(30, 31, "-zsh", "-zsh"),
			p(31, 1, "sshd", "sshd: u@ttys002")}, Input{Agent: "claude"}, "a", ""},
		{"no agent", table{script, p(95, 30, "-zsh", "-zsh"), p(30, 1, "sshd", "sshd: u@ttys002")}, Input{Agent: "claude"}, "a", ""},
	} {
		for en, env := range map[string]map[string]string{"plain": plain, "tmux": tm} {
			detect := func(in Input) Tab {
				d := &detector{in: in, p: newMemo(c.procs), start: 100, env: func(k string) string { return env[k] }}
				d.root, d.proc = t.TempDir(), t.TempDir()
				d.run()
				return d.t
			}
			want := detect(c.hook)
			for _, agent := range []string{"notify", "ask"} {
				got := detect(Input{Agent: agent, Script: true})
				if !reflect.DeepEqual(got, want) {
					t.Errorf("%s, %s, %s: %+v, its agent's hook %+v", c.name, en, agent, got, want)
				}
				if en == "plain" && (got.St != c.st || got.Why != c.why || (c.st != "a" && got.Tm != "")) {
					t.Errorf("%s, %s: %+v, want st %q why %q", c.name, agent, got, c.st, c.why)
				}
			}
		}
	}
}

// A script runs deeper below its agent than a hook (npm run, make, shells): 12 processes between
// still find the host; a plain tab's deep chain ends at the way into the machine.
// The agent's own process, not that of what it ran the hook with, which is gone a moment later: a
// session is known to have ended by it.
func TestAgentProcess(t *testing.T) {
	p := func(pid, ppid int, comm, args string) fake {
		return fake{sys.Proc{Pid: pid, Ppid: ppid, Comm: comm}, args, "", nil}
	}
	shell := p(80, 1, "-zsh", "-zsh")
	for _, c := range []struct {
		name  string
		procs table
		want  int
	}{
		{"through a shell", table{p(100, 90, "sh", "sh -c hook"), p(90, 80, "claude", "claude"), shell}, 90},
		{"through a helper of its own", table{p(100, 95, "sh", "sh -c hook"), p(95, 90, "env", "env -i sh -c hook"), p(90, 80, "codex", "codex"), shell}, 90},
		{"none known by its name", table{p(100, 90, "sh", "sh -c hook"), p(90, 80, "runner", "runner"), shell}, 0},
		{"a host of several sessions", table{p(100, 90, "sh", "sh -c hook"), p(90, 80, "claude", "claude --bg-spare"), p(80, 1, "claude", "claude daemon run --origin transient")}, 0},
	} {
		l := &Look{detector{p: newMemo(c.procs), start: 100, env: func(string) string { return "" }}}
		if got := l.Agent(); got != c.want {
			t.Errorf("%s: %d, want %d", c.name, got, c.want)
		}
	}
}

func TestScriptOriginDeep(t *testing.T) {
	p := func(pid, ppid int, comm, args string) fake {
		return fake{sys.Proc{Pid: pid, Ppid: ppid, Comm: comm}, args, "", nil}
	}
	env := map[string]string{"LC_SIMPLETERM_TAB": mkA, "SIMPLETERM": "1"}
	chain := func(top fake, more ...fake) table {
		tb := table{p(100, 101, "bash", "bash ./deploy.sh")}
		for k := 101; k < 112; k++ {
			tb = append(tb, p(k, k+1, []string{"sh", "make", "node", "zsh"}[k%4], "x"))
		}
		tb = append(tb, p(112, top.Pid, "sandbox-exec", "/usr/bin/sandbox-exec -p x -- /bin/zsh -lc npm run deploy"), top)
		return append(tb, more...)
	}
	for _, c := range []struct {
		name  string
		procs table
		st    string
	}{
		{"codex daemon", chain(p(90, 1, "codex", "/opt/homebrew/bin/codex app-server --listen unix:// --managed-daemon")), "c"},
		{"claude background session", chain(p(90, 80, "claude", "claude --bg-spare"), p(80, 1, "claude", "claude daemon run --origin transient")), "c"},
		{"a plain tab", chain(p(90, 30, "-zsh", "-zsh"), p(30, 1, "sshd", "sshd: u@ttys002")), "a"},
	} {
		d := &detector{in: Input{Agent: "notify", Script: true}, p: newMemo(c.procs), start: 100, env: func(k string) string { return env[k] }}
		d.root, d.proc = t.TempDir(), t.TempDir()
		if d.run(); d.t.St != c.st || (c.st == "c" && d.t.Tm != "") {
			t.Errorf("%s: %+v", c.name, d.t)
		}
		// An agent's hook that deep below a host is not taken for its session's (6 steps).
		d = &detector{in: Input{Agent: "claude"}, p: newMemo(c.procs), start: 100, env: func(k string) string { return env[k] }}
		d.root, d.proc = t.TempDir(), t.TempDir()
		if d.run(); d.t.St != "a" {
			t.Errorf("%s, a hook: %+v", c.name, d.t)
		}
	}
}

func TestIsShell(t *testing.T) {
	for comm, want := range map[string]bool{"-tcsh": true, "/bin/csh": true, "zsh": true, "claude": false, "": false} {
		if IsShell(comm) != want {
			t.Errorf("IsShell(%q) is not %v", comm, want)
		}
	}
}
