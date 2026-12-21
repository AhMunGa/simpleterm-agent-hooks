package hook

import (
	"bytes"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/AhMunGa/simpleterm-agent-hooks/internal/jsonx"
	"github.com/AhMunGa/simpleterm-agent-hooks/internal/links"
	"github.com/AhMunGa/simpleterm-agent-hooks/internal/sys"
	"github.com/AhMunGa/simpleterm-agent-hooks/internal/version"
	"github.com/AhMunGa/simpleterm-agent-hooks/internal/wire"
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

// untouched is standard input that fails a test when it is read.
type untouched struct{ t *testing.T }

func (u untouched) Read([]byte) (int, error) { u.t.Error("standard input was read"); return 0, io.EOF }

// Standard input is read for - alone: a title-only notify in a script's loop
// (while read l; do simpleterm notify "$l"; done) leaves the loop its input.
func TestNotifyBody(t *testing.T) {
	in := func(s string) io.Reader { return strings.NewReader(s) }
	kind := func(k string) func() string { return func() string { return k } }
	for _, c := range []struct {
		name string
		o    NotifyOpts
		in   io.Reader
		kind string
		want string
		err  bool
	}{
		{"an argument", NotifyOpts{HasBody: true, Body: "b"}, untouched{t}, "pipe", "b", false},
		{"- from a pipe", NotifyOpts{HasBody: true, Stdin: true}, in("line 1\nline 2\n"), "pipe", "line 1\nline 2\n", false},
		{"- from a file", NotifyOpts{HasBody: true, Stdin: true}, in("from a file"), "file", "from a file", false},
		{"- from /dev/null", NotifyOpts{HasBody: true, Stdin: true}, in(""), "other", "", false},
		{"- on a terminal", NotifyOpts{HasBody: true, Stdin: true}, untouched{t}, "tty", "", true},
		{"no body, piped", NotifyOpts{}, untouched{t}, "pipe", "", false},
		{"no body, a file", NotifyOpts{}, untouched{t}, "file", "", false},
		{"no body, a terminal", NotifyOpts{}, untouched{t}, "tty", "", false},
	} {
		got, err := notifyBody(c.o, c.in, kind(c.kind))
		if got != c.want || (err != nil) != c.err {
			t.Errorf("%s: %q %v", c.name, got, err)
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
	if b := readBody(c, true); len(b) != notifyInMax || c.read != 300000 {
		t.Errorf("pipe: %d kept, %d read", len(b), c.read)
	}
	c = &counting{left: 300000}
	if b := readBody(c, false); len(b) != notifyInMax || c.read >= 300000 {
		t.Errorf("file: %d kept, %d read", len(b), c.read)
	}
	if b := readBody(strings.NewReader(""), true); b != "" {
		t.Errorf("empty: %q", b)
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
	for _, w := range []string{"--strict", " - ", "exit 0", "1 --strict", "a script's loop keeps its input"} {
		if !strings.Contains(b.String(), w) {
			t.Errorf("no %q in the help", w)
		}
	}
}

// notifyHome is a run of simpleterm notify --strict with a relay link and a tunnel link to one
// server, the plaintexts written to the folder it gives (one file per link).
func notifyHome(t *testing.T) (plain string, relay, tunnel string) {
	t.Helper()
	askHome(t)
	runJobsHere(t)
	noWaits(t)
	plain = t.TempDir()
	t.Setenv("SIMPLETERM_HOOK_TEST_PLAIN", plain)
	s := newScripted(t)
	h := New("notify", "")
	if err := sys.MkPrivate(h.StDir, h.runDir(), h.linkDir()); err != nil {
		t.Fatal(err)
	}
	linkFile(t, h.linkDir(), idV2, s.URL, false)
	linkFile(t, h.linkDir(), idT, s.URL, true)
	return plain, idV2[:8], idT[:8]
}

// sentPlain is the plaintext the run sent to the link whose id starts with short, as ev.
func sentPlain(t *testing.T, dir, short, ev string) (string, map[string]any) {
	t.Helper()
	fs, _ := filepath.Glob(filepath.Join(dir, short+"."+ev+".*"))
	if len(fs) != 1 {
		t.Fatalf("%s %s: %d plaintexts", short, ev, len(fs))
	}
	b, _ := os.ReadFile(fs[0])
	_ = os.Remove(fs[0])
	var j map[string]any
	if err := json.Unmarshal(b, &j); err != nil {
		t.Fatalf("%s: %v", b, err)
	}
	return string(b), j
}

// agentFields are those of an agent session: no script's event carries one (if/event-v2#script).
var agentFields = []string{"sid", "tid", "sub", "turn", "st", "alerts", "alerts_skipped", "av", "avs", "mdl", "eff", "pm", "cfg", "bg", "req", "nonce"}

// simpleterm notify goes through wire.Build as every event does: the v1 fields first, as they
// always were, then the place of where it ran (if/event-v2#script), each field on its own paths:
// a relay carries mux, pane and msess, a tunnel dir, msock, tab and tms too.
func TestNotifyPlace(t *testing.T) {
	plain, relay, tunnel := notifyHome(t)
	t.Setenv("SIMPLETERM", "")
	wd, _ := os.Getwd()
	v1 := "{\"v\":1,\"rid\":\"0123456789abcdef\",\"ev\":\"notify\",\"app\":\"script\",\"host\":\"dev-box\",\"cwd\":\"" +
		jsonx.Text(filepath.Base(wd), 64, 256) + "\",\"title\":\"Build done\",\"msg\":\"exit 0\",\"fmt\":2,\"pv\":\"" + version.Version + "\","
	tab := ",\"tab\":{\"st\":\"c\",\"why\":\"mux\"},\"tms\":1793232000123,\"ts\":1793232000}"
	for _, c := range []struct {
		name          string
		env           []string
		relay, tunnel string
	}{
		{"tmux", []string{"TMUX", "/tmp/tmux-501/default,4242,0", "TMUX_PANE", "%7"},
			v1 + "\"mux\":\"tmux\",\"pane\":\"%7\",\"ts\":1793232000}",
			v1 + "\"dir\":\"" + jsonx.TextAll(wd) + "\",\"mux\":\"tmux\",\"pane\":\"%7\",\"msock\":\"/tmp/tmux-501/default\"" + tab},
		{"herdr", []string{"HERDR_ENV", "1", "HERDR_PANE_ID", "w3:p152", "HERDR_SESSION", "main"},
			v1 + "\"mux\":\"herdr\",\"pane\":\"w3:p152\",\"msess\":\"main\",\"ts\":1793232000}",
			v1 + "\"dir\":\"" + jsonx.TextAll(wd) + "\",\"mux\":\"herdr\",\"pane\":\"w3:p152\",\"msess\":\"main\"" + tab},
		{"a SimpleTerm tab", []string{"LC_SIMPLETERM_TAB", "st1-0123456789abcdef"},
			v1 + "\"ts\":1793232000}",
			v1 + "\"dir\":\"" + jsonx.TextAll(wd) + "\",\"tab\":{\"st\":\"a\",\"tm\":\"st1-0123456789abcdef\"},\"tms\":1793232000123,\"ts\":1793232000}"},
	} {
		placeEnv(t, c.env...)
		if code := Notify(NotifyOpts{Title: "Build done", Body: "exit 0", HasBody: true, Strict: true}); code != NotifyOK {
			t.Fatalf("%s: exit %d", c.name, code)
		}
		if p, _ := sentPlain(t, plain, relay, "notify"); p != c.relay {
			t.Errorf("%s: relay\n%s\nwant\n%s", c.name, p, c.relay)
		}
		if p, _ := sentPlain(t, plain, tunnel, "notify"); p != c.tunnel {
			t.Errorf("%s: tunnel\n%s\nwant\n%s", c.name, p, c.tunnel)
		}
	}
	// The text keeps its limits through wire.Build: title 64 and body 200 characters, " and \
	// escaped, nothing cut there (simpleterm notify cut it already).
	placeEnv(t, "TMUX", "/tmp/tmux-501/default,4242,0", "TMUX_PANE", "%7")
	for _, c := range []struct{ title, body, wantT, wantB string }{
		{strings.Repeat("\"", 100), strings.Repeat("\\", 300), strings.Repeat("\"", 64), strings.Repeat("\\", 200)},
		{strings.Repeat("한", 70), strings.Repeat("😀", 201), strings.Repeat("한", 64), strings.Repeat("😀", 200)},
		{"배포 끝 \"prod\"", "경로 C:\\work\\app; 완료", "배포 끝 \"prod\"", "경로 C:\\work\\app, 완료"},
	} {
		if code := Notify(NotifyOpts{Title: c.title, Body: c.body, HasBody: true, Strict: true}); code != NotifyOK {
			t.Fatalf("%q: exit %d", c.title, code)
		}
		for _, short := range []string{relay, tunnel} {
			p, j := sentPlain(t, plain, short, "notify")
			if j["title"] != c.wantT || j["msg"] != c.wantB || j["cut"] != nil || j["fmt"] != float64(2) || j["mux"] != "tmux" {
				t.Errorf("%s %q: %s", short, c.title, p)
			}
			if !strings.HasSuffix(p, ",\"ts\":1793232000}") || len(p) > wire.RelayMax {
				t.Errorf("%s %q: %d bytes, %s", short, c.title, len(p), p)
			}
			for _, k := range agentFields {
				if _, has := j[k]; has {
					t.Errorf("%s: %s is sent: %s", short, k, p)
				}
			}
		}
	}
}

// An event made without a spec (none is sent so) gets the v1 fields alone, in their order: within
// their limits byte for byte what the hand-made v1 path wrote before (if/event-envelope#fields).
// Over a limit wire.Build records the cut, as for every other event.
func TestPlainWithoutSpec(t *testing.T) {
	askHome(t)
	h := New("notify", "")
	h.CwdF = "proj"
	for _, l := range []*links.Link{askLink(false, true), askLink(true, true), askLink(false, false)} {
		for ev, want := range map[string]string{
			"notify": "{\"v\":1,\"rid\":\"0123456789abcdef\",\"ev\":\"notify\",\"app\":\"script\",\"host\":\"dev-box\",\"cwd\":\"proj\",\"title\":\"T \\\"q\\\"\",\"msg\":\"M \\\\ b\",\"ts\":1793232000}",
			"test":   "{\"v\":1,\"rid\":\"0123456789abcdef\",\"ev\":\"test\",\"app\":\"script\",\"host\":\"dev-box\",\"cwd\":\"proj\",\"msg\":\"M \\\\ b\",\"ts\":1793232000}",
		} {
			e := &Event{Rid: h.Rid, Ev: ev, TS: "1793232000", TitleF: "T \\\"q\\\"", MsgF: "M \\\\ b"}
			if p, m := h.plain(l, e); p != want || m.HasRequest {
				t.Errorf("tunnel %v fmt2 %v: %s\nwant %s", l.Tunnel, l.Fmt2, p, want)
			}
		}
	}
}
