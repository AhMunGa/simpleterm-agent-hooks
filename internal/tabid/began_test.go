package tabid

import (
	"strings"
	"testing"

	"github.com/AhMunGa/simpleterm-agent-hooks/internal/sys"
)

// Where a session began and who gives it its prompts, by what is above its agent.
func TestBegan(t *testing.T) {
	p := func(pid, ppid int, comm, args, tty string) fake {
		return fake{sys.Proc{Pid: pid, Ppid: ppid, Comm: comm}, args, tty, nil}
	}
	const own, other = "/dev/pts/3", "/dev/pts/9"
	hook := p(100, 90, "sh", "sh -c hook", own)
	claude := p(90, 80, "claude", "claude", own)
	zsh := p(80, 70, "-zsh", "-zsh", own)
	for _, c := range []struct {
		name  string
		procs table
		tab   Tab
		at    string
		sign  Sign
	}{
		{"a terminal window of macOS, whatever its name", table{claude, zsh, p(70, 60, "login", "login -fp u", own), p(60, 1, "cmux", "cmux", "")}, Tab{St: "b"}, "terminal", Person},
		{"a terminal window of Linux", table{claude, zsh, p(70, 1, "gnome-terminal-", "/usr/libexec/gnome-terminal-server", "")}, Tab{St: "b"}, "terminal", Person},
		{"VS Code's terminal", table{claude, zsh, p(70, 1, "Code Helper", "/A/Code Helper --type=utility", "")}, Tab{St: "b"}, "terminal", Person},
		{"the terminal of VS Code on a server", table{claude, p(80, 70, "bash", "/bin/bash --init-file /v/shellIntegration-bash.sh", own),
			p(70, 60, "node", "/v/node /v/out/bootstrap-fork --type=ptyHost --logsLevel=2", ""), p(60, 1, "sshd", "sshd: u@notty", "")}, Tab{St: "b"}, "terminal", Person},
		{"Windows Terminal", table{p(90, 80, "claude", "claude", ""), p(80, 70, "powershell", "powershell.exe -ExecutionPolicy Bypass", ""),
			p(70, 1, "WindowsTerminal", "WindowsTerminal.exe", "")}, Tab{St: "b"}, "terminal", Person},
		{"an SSH login", table{claude, zsh, p(70, 1, "sshd-session", "sshd-session: u@pts/3", "")}, Tab{St: "b"}, "ssh", Person},
		{"an SSH login, by a script of the user's", table{claude, p(80, 75, "bash", "bash ./start.sh", own), p(75, 70, "bash", "-bash", own), p(70, 1, "sshd", "sshd: u@pts/3", "")}, Tab{St: "b"}, "ssh", Person},
		{"an SSH login to Windows", table{p(90, 80, "claude", "claude", ""), p(80, 70, "cmd", "c:\\windows\\system32\\cmd.exe", ""),
			p(70, 1, "sshd", "sshd.exe -R", "")}, Tab{St: "b"}, "ssh", Person},
		{"SSH with a command", table{claude, p(80, 70, "zsh", "zsh -c claude", own), p(70, 1, "sshd", "sshd: u@pts/3", "")}, Tab{St: "b"}, "ssh", Untold},
		{"npx in a terminal", table{claude, p(80, 75, "node", "node /usr/bin/npx claude", own), p(75, 70, "-zsh", "-zsh", own), p(70, 1, "login", "login", own)}, Tab{St: "b"}, "terminal", Person},
		{"a script's pty", table{claude, zsh, p(70, 60, "python3.11", "python3 drive.py", other), p(60, 50, "-zsh", "-zsh", other), p(50, 1, "login", "login", other)}, Tab{St: "b"}, "", Nobody},
		{"a script's pty on Windows", table{p(90, 80, "claude", "claude", ""), p(80, 70, "cmd", "cmd.exe", ""), p(70, 1, "node", "node drive.js", "")}, Tab{St: "b"}, "", Nobody},
		{"a program nobody knows", table{claude, zsh, p(70, 1, "flurb", "flurb", "")}, Tab{St: "b"}, "", Untold},
		{"claude -p", table{p(90, 80, "claude", "claude -p x", own), zsh, p(70, 1, "sshd", "sshd: u@pts/3", "")}, Tab{St: "b"}, "", Nobody},
		{"claude for an SDK", table{p(90, 80, "claude", "claude --output-format stream-json --input-format stream-json --verbose", own), zsh, p(70, 1, "login", "login", own)}, Tab{St: "b"}, "terminal", Untold},
		{"claude for an SDK, of a program in no terminal: an editor's, a script's", table{p(90, 80, "claude", "claude --output-format stream-json --input-format stream-json --verbose", ""),
			p(80, 1, "node", "node bot.js", "")}, Tab{St: "b"}, "", Untold},
		{"another agent's", table{claude, p(80, 70, "zsh", "zsh -c claude", own), p(70, 1, "codex", "codex", own)}, Tab{St: "b"}, "", Nobody},
		{"the app's tab", table{claude, zsh, p(70, 1, "sshd", "sshd: u@pts/3", "")}, Tab{St: "a", Tm: mkA}, "", Person},
		{"a script in the app's tab", table{claude, p(80, 60, "python3.11", "python3 drive.py", other), p(60, 1, "sshd", "sshd: u@pts/3", "")}, Tab{St: "a", Tm: mkA}, "", Nobody},
		{"a tab the app cannot tell", table{claude, zsh, p(70, 1, "sshd", "sshd: u@pts/3", "")}, Tab{St: "c", Why: "refused"}, "", Untold},
		{"Codex's shared server, its screen in a terminal", table{p(90, 1, "codex", "codex app-server --managed-daemon", ""),
			p(200, 80, "codex", "codex", own), zsh, p(70, 1, "login", "login", own)}, Tab{St: "c", Why: "daemon", Daemon: true, TUI: 200}, "terminal", Untold},
		{"Codex's shared server, no screen known", table{p(90, 1, "codex", "codex app-server --managed-daemon", ""), zsh}, Tab{St: "c", Why: "daemon", Daemon: true}, "", Untold},
		{"Orca", table{claude, zsh}, Tab{St: "c", Why: "mux", Mux: "orca", Pane: "x"}, "", Person},
		{"screen", table{claude, zsh}, Tab{St: "c", Why: "mux", Mux: "screen"}, "", Untold},
		{"tmux, in front", table{claude, zsh}, Tab{St: "c", Why: "mux", Mux: "tmux", Pane: "%1", Front: Person}, "", Person},
		{"tmux, behind", table{claude, zsh}, Tab{St: "c", Why: "mux", Mux: "tmux", Pane: "%1", Front: Nobody}, "", Nobody},
	} {
		l := &Look{detector{p: envSpy{append(table{hook}, c.procs...), t}, start: 100, env: func(string) string { return "" }}}
		if at, sign := l.Began(c.tab); at != c.at || sign != c.sign {
			t.Errorf("%s: %q %d, want %q %d", c.name, at, sign, c.at, c.sign)
		}
	}
}

// Which runs take one prompt, and in which a program writes the prompts. Claude Code's VS Code extension
// starts it as a program does [measured], and so does Orca for a conversation of its own [static, 1.4.316]:
// a person is at both.
func TestDriven(t *testing.T) {
	const program = "claude --output-format stream-json --verbose --input-format stream-json"
	const orcaChat = "structured-agent-session-76e33f1b-c69a-4194-beff-19f716d85267:1"
	for _, c := range []struct {
		args, entry, orca string
		headless, driven  bool
	}{
		{args: "claude", entry: "cli"}, {args: "claude -p x", entry: "sdk-cli", headless: true}, {args: "claude --print x", headless: true},
		{args: "claude -p x", entry: "claude-vscode", headless: true}, {args: "claude --output-format stream-json", entry: "cli"},
		{args: program, entry: "sdk-ts", driven: true}, {args: program, entry: "sdk-py", driven: true}, {args: program, driven: true},
		{args: "claude --input-format=stream-json --output-format=stream-json", entry: "sdk-ts", driven: true}, {args: program, entry: "claude-vscode"},
		{args: program, entry: "sdk-ts", orca: orcaChat}, {args: program, entry: "orca", orca: orcaChat},
		{args: program, entry: "sdk-ts", orca: "3:1", driven: true}, // a script in a terminal of Orca's
		{args: "codex"}, {args: "codex exec x", headless: true}, {args: "codex app-server"}, {args: "opencode run x", headless: true},
	} {
		comm, _, _ := strings.Cut(c.args, " ")
		procs := table{{sys.Proc{Pid: 100, Ppid: 90, Comm: "sh"}, "sh -c hook", "", nil}, {sys.Proc{Pid: 90, Ppid: 1, Comm: comm}, c.args, "", nil}}
		l := &Look{detector{p: envSpy{procs, t}, start: 100, env: func(k string) string {
			return map[string]string{"CLAUDE_CODE_ENTRYPOINT": c.entry, "ORCA_PANE_KEY": c.orca}[k]
		}}}
		if got := l.Origin(); got.Headless != c.headless || got.Driven != c.driven {
			t.Errorf("%s, started as %q in Orca's %q: %+v", c.args, c.entry, c.orca, got)
		}
		// What that says of a prompt in Orca, where a person is.
		want := Person
		if c.driven {
			want = Untold
		} else if c.headless {
			want = Nobody
		}
		if _, sign := l.Began(Tab{St: "c", Why: "mux", Mux: "orca", Pane: "x"}); sign != want {
			t.Errorf("%s, started as %q in Orca's %q: %d, want %d", c.args, c.entry, c.orca, sign, want)
		}
	}
}

func TestPrompts(t *testing.T) {
	for _, c := range []struct {
		words string
		want  bool
	}{
		{"-zsh", true}, {"bash --login -i", true}, {"zsh -c claude", false}, {"bash -lc claude", false}, {"bash run.sh", false},
		{"cmd /K x.cmd", true}, {"cmd /C claude", false}, {"pwsh -NoLogo", true}, {"pwsh -NoExit -Command x", true}, {"pwsh -Command claude", false},
		{"powershell -ExecutionPolicy Bypass -File x.ps1", false}, {"", true},
	} {
		w := strings.Fields(c.words)
		name := ""
		if len(w) > 0 {
			name = strings.TrimPrefix(w[0], "-")
		}
		if got := prompts(name, w); got != c.want {
			t.Errorf("%q: %v", c.words, got)
		}
	}
}

// Who looks at the pane, as each multiplexer says it (tmux 3.8a, herdr 0.9.5, Zellij 0.46.1, measured).
func TestFront(t *testing.T) {
	const now = 1798019810
	for _, c := range []struct {
		name string
		got  Sign
		want Sign
	}{
		{"tmux: a key just now in this pane", tmuxFront("71:$0:1798019808:%1\n72:$1:1798000000:%2\n", "%1", now), Person},
		{"tmux: in front, and no key just now: a client in control mode, a slow start, another agent", tmuxFront("71:$0:1798019800:%1\n72:$1:1798019808:%2\n", "%1", now), Untold},
		{"tmux: another pane in front", tmuxFront("71:$0:1798019808:%2\n", "%1", now), Nobody},
		{"tmux: nobody attached", tmuxFront("", "%1", now), Nobody},
		{"herdr: in front", herdrFocused(`{"id":"x","result":{"pane":{"focused":true},"type":"pane"}}`), Person},
		{"herdr: behind", herdrFocused(`{"id":"x","result":{"pane":{"focused":false},"type":"pane"}}`), Nobody},
		{"herdr: not said", herdrFocused("{}"), Untold},
		{"Zellij: in front", zellijFront("CLIENT_ID  ZELLIJ_PANE_ID RUNNING_COMMAND\n3          terminal_0     claude\n", "terminal_0"), Person},
		{"Zellij: another pane", zellijFront("CLIENT_ID  ZELLIJ_PANE_ID RUNNING_COMMAND\n3          terminal_10    vim\n", "terminal_1"), Nobody},
	} {
		if c.got != c.want {
			t.Errorf("%s: %d, want %d", c.name, c.got, c.want)
		}
	}
}
