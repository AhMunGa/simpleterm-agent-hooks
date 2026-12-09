package tabid

import (
	"reflect"
	"testing"

	"github.com/AhMunGa/simpleterm-agent-hooks/internal/sys"
)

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
