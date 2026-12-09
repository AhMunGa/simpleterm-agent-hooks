package tabid

import (
	"bufio"
	"encoding/json"
	"io"
	"os"
	"os/exec"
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
		d := &detector{in: Input{Agent: "claude"}, p: procs, home: "/home/u", env: func(k string) string { return env[k] }}
		d.run()
		if d.t.St != "c" || d.t.Why != "mux" || d.t.N != c.n || !reflect.DeepEqual(d.t.Cl, c.cl) {
			t.Errorf("%s: %+v, want n=%d cl=%v", c.name, d.t, c.n, c.cl)
		}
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
		{"claude", "/Users/u/Application Support/claude/versions/2.1.340 daemon run", true},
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
		{"bash", "bash -c claude --bg-spare", true}, // (the walk passes shells over by their command name)
		{"", "", false},
	} {
		if got := hostCmd(c.comm, c.args); got != c.want {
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
		// An agent started inside a host's session has the host's environment too.
		{"claude -p inside a grok leader's session", table{p(100, 95, "sh", "sh -c x"), p(95, 94, "2.1.340", "claude -p review"),
			p(94, 60, "zsh", "zsh -c claude -p review"), p(60, 1, "grok", "grok agent leader")}, stale, daemon},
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
	if d.t.St != "a" {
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
	host := func(start int) bool {
		d := &detector{in: Input{Agent: "claude"}, p: newMemo(sys.Table()), start: start}
		return d.sharedHost()
	}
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
		{"claude -p in a grok leader's session", [][]string{{"grok", "agent", "leader"}, {"claude", "-p", "review"}}},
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
		if a := pt.Args(pid); !ok || a == "" || hostCmd(p.Comm, a) {
			t.Errorf("process %d (%q, %q): a host", pid, p.Comm, a)
		}
	}
}
