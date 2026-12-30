package hook

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/AhMunGa/simpleterm-agent-hooks/internal/sys"
	"github.com/AhMunGa/simpleterm-agent-hooks/internal/version"
)

// doctor --send-test's alert says where the doctor ran, as notify does (if/event-v2#script): cwd
// and the common fields through wire.Build, each on its own paths, the links tried side by side
// from one spec (go test -race).
func TestSendTestPlace(t *testing.T) {
	askHome(t)
	placeEnv(t, "HERDR_ENV", "1", "HERDR_PANE_ID", "w3:p152", "HERDR_SESSION", "main")
	plain := t.TempDir()
	t.Setenv("SIMPLETERM_HOOK_TEST_PLAIN", plain)
	s := newScripted(t)
	h := New("notify", "")
	if err := sys.MkPrivate(h.StDir, h.runDir(), h.linkDir()); err != nil {
		t.Fatal(err)
	}
	ids := []string{idR, idR2, idT, strings.Repeat("d4", 16)}
	for k, id := range ids {
		linkFile(t, h.linkDir(), id, s.URL, k >= 2)
	}
	every := func(string) bool { return true }
	out := TestLinks(every)
	if len(out) != len(ids) {
		t.Fatalf("%+v", out)
	}
	for _, r := range out {
		if r.State != "ok" || r.Test != "sent" {
			t.Errorf("%+v", r)
		}
	}
	wd, _ := os.Getwd()
	for k, id := range ids {
		p, j := sentPlain(t, plain, id[:8], "test")
		tunnel := k >= 2
		if j["ev"] != "test" || j["app"] != "script" || j["cwd"] != filepath.Base(wd) || j["msg"] != "This is a test alert from simpleterm-hook doctor." ||
			j["fmt"] != float64(2) || j["pv"] != version.Version || j["mux"] != "herdr" || j["pane"] != "w3:p152" || j["msess"] != "main" ||
			j["title"] != nil || !strings.HasPrefix(p, "{\"v\":1,\"rid\":\"") || !strings.HasSuffix(p, ",\"ts\":1793232000}") {
			t.Errorf("%s: %s", id[:8], p)
		}
		if tunnel != (j["dir"] == wd) || tunnel != (j["tab"] != nil) || tunnel != (j["tms"] != nil) {
			t.Errorf("tunnel %v: %s", tunnel, p)
		}
		for _, k := range agentFields {
			if _, has := j[k]; has {
				t.Errorf("%s: %s is sent: %s", id[:8], k, p)
			}
		}
	}
	// Only the device that checks hears of it: every link is asked, its own alone gets the alert.
	for _, r := range TestLinks(func(link string) bool { return link == idT }) {
		if own := r.Link == idT[:8]; r.State != "ok" || own != (r.Test == "sent") {
			t.Errorf("%+v", r)
		}
	}
	sentPlain(t, plain, idT[:8], "test")
	// Without --send-test nothing is sent.
	if out := TestLinks(func(string) bool { return false }); len(out) != len(ids) || out[0].Test != "" {
		t.Errorf("%+v", out)
	}
	if fs, _ := filepath.Glob(filepath.Join(plain, "*")); len(fs) != 0 {
		t.Errorf("sent %v", fs)
	}
}

// An end has the common fields whatever made it: resultEvent makes them when none were made.
func TestResultEventCommon(t *testing.T) {
	askHome(t)
	placeEnv(t, "TMUX", "/tmp/tmux-501/default,4242,0", "TMUX_PANE", "%3")
	h := New("ask", "")
	e := h.resultEvent(byForm, "req", "st-0123456789abcdef", h.Rid, "gone", "")
	if !h.Common || e.Spec.S("pv") != version.Version || e.Spec.S("mux") != "tmux" || e.Spec.S("pane") != "%3" || e.Spec.S("res.out") != "gone" {
		t.Errorf("%v", e.Spec.Lines)
	}
}

// A script's event is of no agent session: its run reads and writes no alert level
// (if/session-alerts-hook#levels), and a level holds none of its requests back.
func TestScriptNoLevel(t *testing.T) {
	h := costRun(t)
	costLink(t, h, idR, "http://127.0.0.1:1", false, false)
	costAlerts(t, h, "v=1\nagent\tclaude-code\tv=1\nclaude-code\ts1\t-\tnone\t1793232000\n")
	before, _ := os.ReadFile(h.alertFile())
	for _, agent := range []string{"notify", "ask"} {
		s := New(agent, "")
		s.Links = h.Links
		s.common()
		if s.Al.Synced {
			t.Errorf("%s: the alert lines were read", agent)
		}
		// (No script sends a done: the level would hold it from a relay, with no file line.)
		for _, ev := range []string{"permission", "question", "done"} {
			if len(s.holdRelays(ev, "0123456789abcdef")) > 0 {
				t.Errorf("%s %s: held", agent, ev)
			}
		}
	}
	if fs, _ := filepath.Glob(filepath.Join(h.runDir(), "alh.*")); len(fs) != 0 {
		t.Errorf("%v", fs)
	}
	if after, _ := os.ReadFile(h.alertFile()); string(after) != string(before) {
		t.Errorf("%q", after)
	}
	// An agent's run does read them.
	h.common()
	if !h.Al.Synced {
		t.Error("claude: not read")
	}
}

// doctor's alerts: the file's state and its lines.
func TestAlertsDoctor(t *testing.T) {
	askHome(t)
	h := New("notify", "")
	if a := Alerts(); a.File != "none" {
		t.Errorf("no file: %+v", a)
	}
	if err := sys.MkPrivate(h.StDir); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		text, file string
		lines      int
	}{
		{"v=1\nagent\tcodex\tv=1\nagent\tclaude-code\tv=1\n", "ok", 2},
		{"v=2\nx\n", "newer", 0},
		{"garbage\n", "unreadable", 0},
	} {
		if err := os.WriteFile(h.alertFile(), []byte(c.text), 0o600); err != nil {
			t.Fatal(err)
		}
		if a := Alerts(); a.File != c.file || a.Lines != c.lines {
			t.Errorf("%q: %+v", c.text, a)
		}
	}
}
