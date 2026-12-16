package hook

import (
	"bytes"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestParseNotify(t *testing.T) {
	for _, c := range []struct {
		args []string
		want NotifyOpts
		err  bool
	}{
		{[]string{"Build"}, NotifyOpts{Title: "Build"}, false},
		{[]string{"Build", "done"}, NotifyOpts{Title: "Build", Body: "done", HasBody: true}, false},
		{[]string{"Build", "-"}, NotifyOpts{Title: "Build", HasBody: true, Stdin: true}, false},
		{[]string{"--strict", "Build", "done"}, NotifyOpts{Title: "Build", Body: "done", HasBody: true, Strict: true}, false},
		{[]string{"Build", "done", "--strict"}, NotifyOpts{Title: "Build", Body: "done", HasBody: true, Strict: true}, false},
		{[]string{"Build", "--strict", "-"}, NotifyOpts{Title: "Build", HasBody: true, Stdin: true, Strict: true}, false},
		// Any other word is text, as it always was; -- ends --strict.
		{[]string{"--x", "-y"}, NotifyOpts{Title: "--x", Body: "-y", HasBody: true}, false},
		{[]string{"--", "--strict", "-"}, NotifyOpts{Title: "--strict", HasBody: true, Stdin: true}, false},
		{[]string{"-", "body"}, NotifyOpts{Title: "-", Body: "body", HasBody: true}, false},
		{[]string{"a", "b", "c"}, NotifyOpts{Title: "a", Body: "b", HasBody: true}, false},
		{[]string{"--help"}, NotifyOpts{Help: true}, false},
		{[]string{"-h"}, NotifyOpts{Help: true}, false},
		{[]string{"--help", "x"}, NotifyOpts{Title: "--help", Body: "x", HasBody: true}, false},
		{nil, NotifyOpts{}, true},
		{[]string{"--strict"}, NotifyOpts{}, true},
		{[]string{"--"}, NotifyOpts{}, true},
	} {
		got, err := ParseNotify(c.args)
		if (err != nil) != c.err || (!c.err && got != c.want) {
			t.Errorf("%q: %+v %v, want %+v", c.args, got, err, c.want)
		}
	}
}

// blocked is standard input that never says anything: a pipe the program only inherited.
type blocked struct{ ch chan struct{} }

func (b blocked) Read([]byte) (int, error) { <-b.ch; return 0, io.EOF }

func TestNotifyBody(t *testing.T) {
	in := func(s string) io.Reader { return strings.NewReader(s) }
	for _, c := range []struct {
		name string
		o    NotifyOpts
		in   io.Reader
		kind string
		want string
		err  bool
	}{
		{"an argument", NotifyOpts{HasBody: true, Body: "b"}, in("piped"), "pipe", "b", false},
		{"- from a pipe", NotifyOpts{HasBody: true, Stdin: true}, in("line 1\nline 2\n"), "pipe", "line 1\nline 2\n", false},
		{"- from a file", NotifyOpts{HasBody: true, Stdin: true}, in("from a file"), "file", "from a file", false},
		{"- from /dev/null", NotifyOpts{HasBody: true, Stdin: true}, in(""), "other", "", false},
		{"- on a terminal", NotifyOpts{HasBody: true, Stdin: true}, in("x"), "tty", "", true},
		{"none, piped", NotifyOpts{}, in("piped in"), "pipe", "piped in", false},
		{"none, a file", NotifyOpts{}, in("a file"), "file", "a file", false},
		{"none, a terminal", NotifyOpts{}, in("typed"), "tty", "", false},
		{"none, /dev/null", NotifyOpts{}, in("x"), "other", "", false},
		{"none, a pipe nobody writes to", NotifyOpts{}, blocked{make(chan struct{})}, "pipe", "", false},
	} {
		start := time.Now()
		got, err := notifyBody(c.o, c.in, c.kind, 50*time.Millisecond)
		if got != c.want || (err != nil) != c.err || time.Since(start) > 2*time.Second {
			t.Errorf("%s: %q %v after %v", c.name, got, err, time.Since(start))
		}
	}
}

// counting is input of n bytes that tells how much of it was read.
type counting struct{ left, read int }

func (c *counting) Read(p []byte) (int, error) {
	if c.left == 0 {
		return 0, io.EOF
	}
	n := min(len(p), c.left)
	for k := range p[:n] {
		p[k] = 'x'
	}
	c.left -= n
	c.read += n
	return n, nil
}

// At most 64 KiB is kept. A pipe is read to its end (its writer is never cut off), a file not.
func TestReadBodyCap(t *testing.T) {
	c := &counting{left: 300000}
	if b, ok := readBody(c, true, 0); !ok || len(b) != notifyInMax || c.read != 300000 {
		t.Errorf("pipe: %d kept, %d read", len(b), c.read)
	}
	c = &counting{left: 300000}
	if b, ok := readBody(c, false, 0); !ok || len(b) != notifyInMax || c.read >= 300000 {
		t.Errorf("file: %d kept, %d read", len(b), c.read)
	}
	if b, ok := readBody(strings.NewReader(""), true, time.Second); !ok || b != "" {
		t.Errorf("empty: %q %v", b, ok)
	}
}

func TestStdinKind(t *testing.T) {
	no := func(*os.File) bool { return false }
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	defer w.Close()
	if k := stdinKind(r, no); k != "pipe" {
		t.Errorf("a pipe: %s", k)
	}
	f, err := os.Create(filepath.Join(t.TempDir(), "in"))
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if k := stdinKind(f, no); k != "file" {
		t.Errorf("a file: %s", k)
	}
	if k := stdinKind(f, func(*os.File) bool { return true }); k != "tty" {
		t.Errorf("a terminal: %s", k)
	}
	if n, err := os.Open(os.DevNull); err == nil {
		defer n.Close()
		if k := stdinKind(n, no); k != "other" {
			t.Errorf("%s: %s", os.DevNull, k)
		}
	}
}

// notify --strict sends while the program waits, a relay tried again after a 5xx, and its exit
// code says whether a link took it; without it the alert goes to the background child, exit 0.
func TestNotifyStrict(t *testing.T) {
	runJobsHere(t)
	noWaits(t)
	// Not a SimpleTerm session: nothing goes to this terminal.
	t.Setenv("SIMPLETERM", "")
	o := NotifyOpts{Title: "Build", Body: "done", HasBody: true, Strict: true}
	t.Run("502 503 200", func(t *testing.T) {
		s := newScripted(t, 502, 503)
		retryHome(t, s.URL, false)
		if code := Notify(o); code != NotifyOK || len(s.got()) != 3 {
			t.Errorf("exit %d, %d sent", code, len(s.got()))
		}
		var b map[string]any
		g := s.got()
		if err := json.Unmarshal([]byte(g[0]), &b); err != nil || b["ev"] != "notify" || g[1] != g[0] || g[2] != g[0] {
			t.Errorf("bodies %v", g)
		}
	})
	t.Run("500s", func(t *testing.T) {
		s := newScripted(t, 500, 500, 500)
		retryHome(t, s.URL, false)
		if code := Notify(o); code != NotifyFailed || len(s.got()) != 3 {
			t.Errorf("exit %d, %d sent", code, len(s.got()))
		}
	})
	t.Run("429", func(t *testing.T) {
		s := newScripted(t, 429, 429)
		retryHome(t, s.URL, false)
		if code := Notify(o); code != NotifyFailed || len(s.got()) != 1 {
			t.Errorf("exit %d, %d sent", code, len(s.got()))
		}
	})
	t.Run("no link", func(t *testing.T) {
		askHome(t)
		t.Setenv("SIMPLETERM", "")
		if code := Notify(o); code != NotifyFailed {
			t.Errorf("exit %d", code)
		}
	})
	t.Run("not strict", func(t *testing.T) {
		s := newScripted(t, 500, 500, 500)
		retryHome(t, s.URL, false)
		o := o
		o.Strict = false
		// (runJobsHere: the child's tries are made before Notify returns here.)
		if code := Notify(o); code != NotifyOK || len(s.got()) != 3 {
			t.Errorf("exit %d, %d sent", code, len(s.got()))
		}
	})
}

// The help names every option.
func TestNotifyHelp(t *testing.T) {
	var b bytes.Buffer
	b.WriteString(NotifyHelp)
	for _, w := range []string{"--strict", " - ", "exit 0", "1 --strict"} {
		if !strings.Contains(b.String(), w) {
			t.Errorf("no %q in the help", w)
		}
	}
}
