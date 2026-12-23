package hook

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/AhMunGa/simpleterm-agent-hooks/internal/links"
	"github.com/AhMunGa/simpleterm-agent-hooks/internal/sys"
	"github.com/AhMunGa/simpleterm-agent-hooks/internal/tabid"
	"github.com/AhMunGa/simpleterm-agent-hooks/internal/wire"
)

// The relay cost defenses: which sessions may alert, and at which level; an
// idle_prompt's reach; fast to a link with tunnel_routing=1 when there is no
// tunnel; a relay's 503 service_disabled; a session's relay cooldown for a done or an error;
// a subagent's Stop.

// costRun is a run of session s1 with no link yet.
func costRun(t *testing.T) *Hook {
	t.Helper()
	askHome(t)
	h := New("claude", "")
	if err := sys.MkPrivate(h.StDir, h.runDir(), h.linkDir()); err != nil {
		t.Fatal(err)
	}
	h.RawSid, h.Sid, h.Al.Sid, h.Al.Mk = "s1", "s1", "s1", "-"
	return h
}

// costLink adds a link file to url: tunnel_routing=1 with routing, a tunnel with tunnel.
func costLink(t *testing.T, h *Hook, id, url string, routing, tunnel bool) *links.Link {
	t.Helper()
	f := linkFile(t, h.linkDir(), id, url, tunnel)
	b, _ := os.ReadFile(f)
	s := string(b)
	if routing {
		s += "tunnel_routing=1\n"
	}
	if err := os.WriteFile(f, []byte(s), 0o600); err != nil {
		t.Fatal(err)
	}
	h.Links = append(h.Links, f)
	l, _ := links.Load(f, h.runDir())
	if l == nil {
		t.Fatal("no link")
	}
	return l
}

func costAlerts(t *testing.T, h *Hook, text string) {
	t.Helper()
	if err := os.WriteFile(h.alertFile(), []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
}

var (
	idR  = strings.Repeat("a1", 16)
	idR2 = strings.Repeat("b2", 16)
	idT  = strings.Repeat("c3", 16)
)

// asEvent makes the run's event ev; a done that asks with asks.
func asEvent(h *Hook, ev string, asks bool) {
	h.Rid = wire.RandHex(8)
	if ev == "done" {
		h.prep(h.turnParams("done", map[bool]string{true: "true", false: "false"}[asks], false))
		return
	}
	h.prep(nil)
}

// costSession gives session s1 a line with a level.
func costSession(t *testing.T, h *Hook, level string) {
	t.Helper()
	costAlerts(t, h, "v=1\nclaude-code\ts1\t-\t"+level+"\t"+itoa(h.Now)+"\n")
}

// Which events of session s1 go to the relays: by its line; without one by the places that the
// lines of this host leave, for the sessions the user spoke to last; none for every other.
func TestLevels(t *testing.T) {
	const needs, all = "question permission auth asks error", "question permission auth asks error done"
	now := time.Now().Unix()
	line := func(sid, level string) string {
		return "claude-code\t" + sid + "\t-\t" + level + "\t" + itoa(now) + "\n"
	}
	for _, f := range []struct {
		name, text string
		spoken     string // the sessions spoken to, the latest first, a minute between them
		over       string // the sessions that ended
		untold     string // spoken to just now, with nothing to say by whom
		alerts     string
		sent       string
	}{
		{"its line: all", "v=1\n" + line("s1", "all"), "", "", "", "all", all},
		{"its line: needs-reply", "v=1\n" + line("s1", "needs-reply"), "", "", "", "needs-reply", needs},
		{"its line: none, though spoken to", "v=1\nplaces\t3\tv=1\n" + line("s1", "none"), "s1", "", "", "none", ""},
		{"no line, never spoken to", "v=1\nplaces\t3\tv=1\n", "", "", "", "none", ""},
		{"no line, the last one spoken to", "v=1\nplaces\t1\tv=1\n", "s1 s2", "", "", "needs-reply", needs},
		{"no line, another was spoken to after it", "v=1\nplaces\t1\tv=1\n", "s2 s1", "", "", "none", ""},
		{"no places here", "v=1\nplaces\t0\tv=1\n", "s1", "", "", "none", ""},
		{"the lines take the places", "v=1\nplaces\t2\tv=1\n" + line("s2", "all") + line("s3", "needs-reply"), "s1", "", "", "none", ""},
		{"a session with a line ended", "v=1\nplaces\t2\tv=1\n" + line("s2", "all") + line("s3", "needs-reply"), "s1", "s3", "", "needs-reply", needs},
		{"one that is off takes none, and one with a line stands in nobody's way",
			"v=1\nplaces\t2\tv=1\n" + line("s2", "none") + line("s3", "needs-reply"), "s2 s3 s1", "", "", "needs-reply", needs},
		{"no file: three", "", "s2 s3 s1", "", "", "needs-reply", needs},
		{"no file: not a fourth", "", "s2 s3 s4 s1", "", "", "none", ""},
		{"a file that says no places: three less the lines", "v=1\n" + line("s2", "all") + line("s3", "all"), "s4 s1", "", "", "none", ""},
		{"a later format", "v=2\n" + line("s1", "none"), "s1", "", "", "needs-reply", needs},
		{"one of which nothing is told comes after a person's of the same hour", "v=1\nplaces\t1\tv=1\n", "- s2", "", "s1", "none", ""},
		{"and before one of an hour ago", "v=1\nplaces\t1\tv=1\n", strings.Repeat("- ", 61) + "s2", "", "s1", "needs-reply", needs},
		{"and takes what they leave", "v=1\nplaces\t2\tv=1\n", "s2", "", "s1", "needs-reply", needs},
	} {
		t.Run(f.name, func(t *testing.T) {
			h := costRun(t)
			t.Setenv("SIMPLETERM_HOOK_TEST_RELAY_LEVEL", "")
			h.Now = now
			costLink(t, h, idR, "http://127.0.0.1:1", false, false)
			costLink(t, h, idR2, "http://127.0.0.1:1", false, false)
			if f.text != "" {
				costAlerts(t, h, f.text)
			}
			// (One minute each; "-" for a minute with none.)
			for k, sid := range strings.Fields(f.spoken) {
				if sid != "-" {
					h.keepSpoken("claude-code."+sid, spoken{now - int64(k)*60, tabid.Person, "claude-code", sid, 0, "-"})
				}
			}
			for _, sid := range strings.Fields(f.untold) {
				h.keepSpoken("claude-code."+sid, spoken{now, tabid.Untold, "claude-code", sid, 0, "-"})
			}
			for _, sid := range strings.Fields(f.over) {
				_ = sys.Write(h.run("over.claude-code."+sid), "")
			}
			var sent []string
			for _, ev := range []string{"question", "permission", "auth", "asks", "error", "done"} {
				e := ev
				if ev == "asks" {
					e = "done"
				}
				asEvent(h, e, ev == "asks")
				held := h.holdRelays(e, h.Rid)
				// One answer per event, and for every relay link.
				if again := h.holdRelays(e, h.Rid); len(held) != len(again) || (len(held) != 0 && len(held) != 2) {
					t.Errorf("%s: held %v, then %v", ev, held, again)
				}
				if len(held) == 0 {
					sent = append(sent, ev)
				}
			}
			if got := strings.Join(sent, " "); got != f.sent {
				t.Errorf("sent %q, want %q", got, f.sent)
			}
			for _, ev := range []string{"notify", "resolved", "test", "usage"} {
				asEvent(h, ev, false)
				if len(h.holdRelays(ev, h.Rid)) > 0 {
					t.Errorf("%s kept back", ev)
				}
			}
			if ps := h.alertParams(); len(ps) == 0 || ps[0].K != "alerts" || ps[0].V != f.alerts {
				t.Errorf("state alerts %+v, want %s", ps, f.alerts)
			}
		})
	}
}

// Each ring says why it was chosen and where it runs, for the app; what the user chose there, by the
// bell or by writing, wakes a session marked as another's worker.
func TestBells(t *testing.T) {
	h := costRun(t)
	h.App = "claude-code"
	costAlerts(t, h, "v=1\nplaces\t3\tv=1\nclaude-code\ts1\t-\tall\t7\thand\t5\ncodex\t-\ttab x\tneeds-reply\t8\ncodex\toff\t-\tnone\t9\n")
	h.keepSpoken("codex.s7", spoken{h.Now - 60, tabid.Person, "codex", "s7", 0, "tmux %3 work"})
	// Its line names the pane alone: one session, not two.
	h.keepSpoken("codex.s8", spoken{h.Now, tabid.Person, "codex", "s8", 0, "tab x"})
	h.alertLevel(false, false, false)
	want := []string{"claude-code s1 all hand 5", "codex - needs-reply hand 8 tab x", "codex s7 needs-reply free " + itoa(h.Now-60) + " tmux %3 work"}
	if got := bellTexts(h.bells()); !slices.Equal(got, want) {
		t.Errorf("%q", got)
	}
	for line, want := range map[string]bool{"s1\t-\tneeds-reply\t7\thand\t5": true, "s1\t-\tall\t7\twritten\t5": true, "s1\t-\tnone\t7\thand\t5": false, "s2\t-\tall\t7": false} {
		costAlerts(t, h, "v=1\nclaude-code\t"+line+"\n")
		if got := h.belled(); got != want {
			t.Errorf("%s: %v", line, got)
		}
	}
}

// A prompt takes a place, not from a sub-agent and not where nobody typed it, until a day after the
// session's last event, or its agent's end; the session's end gives it up, and the next prompt takes
// it again.
func TestSpokenTo(t *testing.T) {
	h := costRun(t)
	t.Setenv("SIMPLETERM_HOOK_TEST_RELAY_LEVEL", "")
	h.App = "claude-code"
	may := func(when, want string) {
		t.Helper()
		h.alertLevel(false, false, false)
		if got := h.level(); got != want {
			t.Errorf("%s: %s, want %s", when, got, want)
		}
	}
	sub := *h
	sub.SubID = "sub1"
	sub.spokenTo()
	may("a sub-agent's prompt", "none")
	h.PromptBy = "schedule"
	h.spokenTo()
	may("a schedule's", "none")
	h.PromptBy = "user"
	t.Setenv("SIMPLETERM_SUBAGENT", "1")
	h.spokenTo()
	may("one to a session marked as a worker", "none")
	t.Setenv("SIMPLETERM_SUBAGENT", "")
	h.spokenTo()
	may("a prompt", "needs-reply")
	// (Neither when this machine started nor who runs the test decides anything here.)
	was, wasBooted := alive, booted
	t.Cleanup(func() { alive, booted = was, wasBooted })
	booted = func() time.Time { return time.Time{} }
	h.keepSpoken("claude-code.s1", spoken{h.Now, tabid.Person, "claude-code", "s1", 4242, "-"})
	alive = func(int) bool { return true }
	spoke := h.run("spoke.claude-code.s1")
	old := func(d time.Duration) {
		at := time.Now().Add(-d)
		_ = os.Chtimes(spoke, at, at)
	}
	h.Now += 90 * 3600
	old(23 * time.Hour)
	may("a job that works through the weekend", "needs-reply")
	h.placeSeen()
	if a, _ := sys.Age(spoke); a > time.Minute {
		t.Errorf("its last event was %v ago", a)
	}
	old(25 * time.Hour)
	may("a day after its last event", "none")
	h.spokenTo()
	may("spoken to again", "needs-reply")

	// The machine started again since: its process id says nothing.
	h.keepSpoken("claude-code.s1", spoken{h.Now, tabid.Person, "claude-code", "s1", 4242, "-"})
	old(time.Hour)
	booted = func() time.Time { return time.Now().Add(-time.Minute) }
	may("the machine started again", "none")
	booted = func() time.Time { return time.Time{} }

	// Its agent was killed: no hook tells that.
	alive = func(int) bool { return false }
	h.keepSpoken("claude-code.s1", spoken{h.Now, tabid.Person, "claude-code", "s1", 4242, "-"})
	may("its agent is gone", "none")
	h.placeBack()
	if s, _ := h.readSpoken("claude-code.s1"); s.pid == 4242 {
		t.Error("resumed: still the process it had")
	}
	h.keepSpoken("claude-code.s1", spoken{h.Now, tabid.Person, "claude-code", "s1", 0, "-"})
	may("one that has no process of its own", "needs-reply")
	alive = func(int) bool { return true }

	// One prompt of which nothing is told leaves the day's better sign.
	h.Began, h.BeganSign = true, tabid.Untold
	h.Tab.Pane = ""
	h.spokenTo()
	if s, _ := h.readSpoken("claude-code.s1"); s.sign != tabid.Person {
		t.Errorf("sign %d", s.sign)
	}
	h.Began = false

	h.T0 = time.Now().Add(time.Minute)
	h.placeLeft()
	may("ended", "none")
	if !sys.IsFile(h.run("over.claude-code.s1")) {
		t.Error("nothing says that it ended")
	}
	h.spokenTo()
	may("resumed and spoken to", "needs-reply")
	if sys.IsFile(h.run("over.claude-code.s1")) {
		t.Error("spoken to, and still over")
	}
	h.placeLeft()
	h.placeBack()
	if sys.IsFile(h.run("over.claude-code.s1")) {
		t.Error("resumed, and still over")
	}
	h.spokenTo()
	h.T0 = time.Now().Add(-time.Minute)
	h.placeLeft()
	may("an end that comes after the resume", "needs-reply")

	// The clock was ahead, and is right again: it keeps nobody else away.
	costAlerts(t, h, "v=1\nplaces\t1\tv=1\n")
	h.keepSpoken("codex.s2", spoken{h.Now + 40*86400, tabid.Person, "codex", "s2", 0, "-"})
	may("another's mark from the future", "needs-reply")
	_ = os.Remove(h.run("spoke.codex.s2"))
	if sys.Windows {
		return
	}
	// Whether somebody has its pane in front, as herdr says it.
	bin := t.TempDir()
	t.Setenv("SIMPLETERM_HOOK_TEST", "1")
	t.Setenv("SIMPLETERM_HOOK_TEST_IDBIN", bin)
	h.Tab.Mux, h.Tab.Pane, h.Began = "herdr", "w1:p1", false
	for _, c := range []struct{ out, want string }{
		{`{"result":{"pane":{"focused":false}}}`, "none"},
		{`{"result":{"pane":{"focused":true}}}`, "needs-reply"},
		{"no answer", "needs-reply"},
	} {
		_ = os.Remove(h.run("spoke.claude-code.s1"))
		if err := os.WriteFile(filepath.Join(bin, "herdr"), []byte("#!/bin/sh\necho '"+c.out+"'\n"), 0o700); err != nil {
			t.Fatal(err)
		}
		h.spokenTo()
		may("herdr says "+c.out, c.want)
	}
}

// A session with a line that ended holds no place, by its record or by what placeLeft kept, which
// outlives the line; its mark goes a day after its last event.
func TestPlaceOver(t *testing.T) {
	h := costRun(t)
	t.Setenv("SIMPLETERM_HOOK_TEST_RELAY_LEVEL", "")
	h.App, h.T0 = "claude-code", time.Now().Add(time.Minute)
	costAlerts(t, h, "v=1\nplaces\t1\tv=1\nclaude-code\ts2\t-\tall\t7\n")
	h.keepSpoken("claude-code.s1", spoken{h.Now, tabid.Person, "claude-code", "s1", 0, "-"})
	may := func(when, want string) {
		t.Helper()
		h.alertLevel(false, false, false)
		if got := h.level(); got != want {
			t.Errorf("%s: %s, want %s", when, got, want)
		}
	}
	may("the line holds the place", "none")
	end := filepath.Join(h.StDir, "sessions", "claude-code", "s2.ended")
	if err := sys.MkPrivate(filepath.Dir(filepath.Dir(end)), filepath.Dir(end)); err != nil {
		t.Fatal(err)
	}
	_ = os.WriteFile(end, nil, 0o600)
	may("its record says that it ended", "needs-reply")
	_ = os.Remove(end)
	may("resumed", "none")
	other := *h
	other.RawSid, other.Sid, other.Al.Sid = "s2", "s2", "s2"
	other.placeLeft()
	may("it ended with no record", "needs-reply")

	over, spoke := h.run("over.claude-code.s2"), h.run("spoke.claude-code.s1")
	for _, c := range []struct {
		days        int
		over, spoke bool
	}{{0, true, true}, {2, true, false}, {7, true, false}, {9, false, false}} {
		at := time.Now().Add(-time.Duration(c.days) * 24 * time.Hour)
		_, _ = os.Chtimes(over, at, at), os.Chtimes(spoke, at, at)
		h.turnCleanup()
		if a, b := sys.IsFile(over), sys.IsFile(spoke); a != c.over || b != c.spoke {
			t.Errorf("after %d days: over %v, spoken %v", c.days, a, b)
		}
	}
}

// A sub-agent raises no alert: no relay link gets its request, at any level. Its session alerts once
// while any of them waits, at its own level, and that is taken back after the last of them. The
// tunnel gets all of it.
func TestSubAgentAlert(t *testing.T) {
	spawn := spawnFed
	var wg sync.WaitGroup
	t.Cleanup(func() { wg.Wait(); spawnFed = spawn })
	ra, rb, tun := newFake(t), newFake(t), newFake(t)
	h := costRun(t)
	t.Setenv("SIMPLETERM_HOOK_TEST_SUB_GRACE", "0.01")
	t.Setenv("SIMPLETERM_HOOK_TEST_PW_EVERY", "0.01")
	spawnFed = func(_ string, _ *os.File, args ...string) error {
		wg.Go(func() { RunJobs(args[1]) })
		return nil
	}
	costLink(t, h, idR, ra.URL, false, false)
	costLink(t, h, idR2, rb.URL, false, false)
	costSession(t, h, "needs-reply")
	costLink(t, h, idT, tun.URL, false, true)
	got := func(when string, a, b, c int) {
		t.Helper()
		var x, y, z int
		for end := time.Now().Add(3 * time.Second); time.Now().Before(end); time.Sleep(5 * time.Millisecond) {
			if x, y, z = len(ra.got("/v1/ingest")), len(rb.got("/v1/ingest")), len(tun.got("/v1/ingest")); x == a && y == b && z == c {
				return
			}
		}
		t.Errorf("%s: the relays got %d and %d, the tunnel %d; want %d, %d and %d", when, x, y, z, a, b, c)
	}
	var subs []*Hook
	for _, who := range []string{"sub1", "sub2"} {
		c := *h
		c.AwSid, c.AwWho, c.SubID = "s1", "a"+who, who
		asEvent(&c, "question", false)
		c.keepAlert(c.Rid, "n")
		c.deliver(&Job{Kind: "send", Ev: c.newEvent("question", c.Rid), Scope: "all", Hold: c.holdRelays("question", c.Rid)})
		subs = append(subs, &c)
	}
	got("two ask", 1, 1, 3)
	for k, c := range subs {
		c.endWaits("terminal", false, "")
		c.flush()
		got("ended "+c.SubID, 1+k, 1+k, 4+2*k)
	}
}

// The level decides before the route: at none a done goes to no relay link, also one with
// tunnel_routing=1 and no tunnel here (its app is away); at all it goes there, with fast.
func TestLevelRouting(t *testing.T) {
	for _, level := range []string{"none", "all"} {
		r := newFake(t)
		h := costRun(t)
		costLink(t, h, idR, r.URL, true, false)
		costSession(t, h, level)
		asEvent(h, "done", false)
		h.deliver(&Job{Kind: "send", Ev: h.newEvent("done", h.Rid), Scope: "all", Hold: h.holdRelays("done", h.Rid)})
		if g := r.got("/v1/ingest"); (level == "none") != (len(g) == 0) || (level == "all" && !fast(g[0].body)) {
			t.Errorf("%s: relay %+v", level, g)
		}
	}
}

// A request of a session that is off goes to no relay link, and none of them hears its end.
func TestLevelRequest(t *testing.T) {
	ra := newFake(t)
	r, k, cancel := routeRequest(t, "shared", map[string]*fakeLink{"ra": ra})
	defer cancel()
	// An agent's: a script's request has no level.
	r.h.App, r.h.Al.Sid = "claude-code", "s1"
	costSession(t, r.h, "none")
	if left := r.relays(route{}, r.holds()); len(left) != 0 {
		t.Errorf("left %v", left)
	}
	r.pass("relay", true, "", 5*time.Second, false)
	if a := len(ra.got("/v1/ingest")); a != 0 || k["ra"].marked || k["ra"].told() {
		t.Errorf("sent %d; marked %v, told %v", a, k["ra"].marked, k["ra"].told())
	}
}

// The end of a plan question goes to no device whose question the level kept back (the record's
// line 6).
func TestLevelPlanEnd(t *testing.T) {
	for _, level := range []string{"none", "all"} {
		r := newFake(t)
		h := costRun(t)
		costLink(t, h, idR, r.URL, false, false)
		costSession(t, h, level)
		asEvent(h, "question", false)
		rid := h.Rid
		h.planOpen("the plan")
		h.jobs = nil
		if !h.planEnd(h.Sid, rid, "terminal") || len(h.jobs) != 1 {
			t.Fatalf("jobs %+v", h.jobs)
		}
		h.jobs[0].H.deliver(&h.jobs[0])
		if a := len(r.got("/v1/ingest")); (level == "none") != (a == 0) {
			t.Errorf("the end at %s: %d", level, a)
		}
	}
}

// A script's alerts (simpleterm notify, simpleterm ask) are of no agent session: no level keeps
// them back.
func TestLevelScript(t *testing.T) {
	h := costRun(t)
	costLink(t, h, idR, "http://127.0.0.1:1", false, false)
	costSession(t, h, "none")
	h.App = "script"
	for _, ev := range []string{"notify", "permission", "question"} {
		asEvent(h, ev, false)
		if len(h.holdRelays(ev, h.Rid)) > 0 {
			t.Errorf("a script's %s kept back", ev)
		}
	}
}

// What the level keeps from the relay links is counted and logged; nothing is where only
// tunnels are there (they get every event).
func TestLevelCounts(t *testing.T) {
	h := costRun(t)
	costSession(t, h, "needs-reply")
	costLink(t, h, idT, "http://127.0.0.1:1", false, true)
	asEvent(h, "done", false)
	if len(h.holdRelays("done", h.Rid)) > 0 {
		t.Error("held with no relay link there")
	}
	if sys.IsFile(filepath.Join(h.skipDir(), "log")) {
		t.Error("counted with no relay link there")
	}
	costLink(t, h, idR, "http://127.0.0.1:1", false, false)
	asEvent(h, "done", false)
	if len(h.holdRelays("done", h.Rid)) != 1 {
		t.Error("a done that asks nothing went to a relay at needs-reply")
	}
	b, _ := os.ReadFile(filepath.Join(h.skipDir(), "log"))
	c, _ := os.ReadFile(filepath.Join(h.skipDir(), "claude-code", "s1"))
	if !strings.HasSuffix(string(b), " claude-code done needs-reply\n") || string(c) != "1 0 0\n" {
		t.Errorf("log %q, counts %q", b, c)
	}
}

// deliver leaves out the relay links the levels keep the event from; the tunnels get it.
func TestDeliverHold(t *testing.T) {
	r, tu := newFake(t), newFake(t)
	h := costRun(t)
	costLink(t, h, idR, r.URL, false, false)
	costLink(t, h, idT, tu.URL, false, true)
	asEvent(h, "done", false)
	h.deliver(&Job{Kind: "send", Ev: h.newEvent("done", h.Rid), Scope: "all", Hold: holds{idR: true}})
	if a, b := len(r.got("/v1/ingest")), len(tu.got("/v1/ingest")); a != 0 || b != 1 {
		t.Errorf("held: relay %d, tunnel %d; want 0 and 1", a, b)
	}
	asEvent(h, "done", false)
	h.deliver(&Job{Kind: "send", Ev: h.newEvent("done", h.Rid), Scope: "all"})
	if a := len(r.got("/v1/ingest")); a != 1 {
		t.Errorf("not held: relay %d, want 1", a)
	}
}

// An idle_prompt reminds, once and to the tunnels alone, of a turn that began and whose end no hook
// told. Without such a turn it says nothing: Claude Code sends one 60 s after a /model or /effort of
// a session that has had no prompt at all [measured 2.1.354]. Claude Code and Grok Build alike.
func TestIdlePrompt(t *testing.T) {
	for _, agent := range []string{"claude", "grok"} {
		t.Run(agent, func(t *testing.T) {
			// No agent of this machine: the run looks for the agent's version on PATH.
			t.Setenv("PATH", t.TempDir())
			h := costRun(t)
			h.Agent = agent
			costLink(t, h, idR, "http://127.0.0.1:1", false, false)
			idle := func(at string) (sends []Job) {
				h.jobs = nil
				h.Event, h.NType, h.Last, h.In.Key = "Notification", "idle_prompt", "Should I use A or B?", at
				if agent == "claude" {
					h.claude()
				} else {
					h.grok()
				}
				for _, j := range h.jobs {
					if j.Kind == "send" {
						sends = append(sends, j)
					}
				}
				return sends
			}
			if s := idle("no turn"); len(s) != 0 {
				t.Fatalf("no turn ran: %+v", s)
			}
			h.PromptBy = "user"
			h.turnMark()
			if s := idle("open"); len(s) != 1 || s[0].Ev.Ev != "question" || s[0].Scope != "tunnel" || len(s[0].Hold) > 0 {
				t.Fatalf("a turn without an end: %+v", s)
			}
			// A reminder for the tunnels only: no level looked at, nothing counted as kept back.
			if sys.IsFile(filepath.Join(h.skipDir(), "log")) {
				t.Fatal("a reminder counted as kept from the relays")
			}
			if s := idle("again"); len(s) != 0 {
				t.Fatalf("reminded twice: %+v", s)
			}
			h.turnMark()
			h.turnClose()
			if s := idle("ended"); len(s) != 0 {
				t.Fatalf("the turn's end was told: %+v", s)
			}
		})
	}
}

// A relay link with tunnel_routing=1 gets fast when no tunnel link is there to ask (its app is
// away); a link without it waits for seen as before; with a tunnel that took the event and does
// not route, neither gets fast.
func TestTunnelRoutingFast(t *testing.T) {
	t.Run("no tunnel", func(t *testing.T) {
		ra, rb := newFake(t), newFake(t)
		h := costRun(t)
		costLink(t, h, idR, ra.URL, true, false)
		costLink(t, h, idR2, rb.URL, false, false)
		h.deliver(&Job{Kind: "send", Ev: h.newEvent("question", h.Rid), Scope: "all"})
		ga, gb := ra.got("/v1/ingest"), rb.got("/v1/ingest")
		if len(ga) != 1 || !fast(ga[0].body) || len(gb) != 1 || fast(gb[0].body) {
			t.Errorf("tunnel_routing: %+v; without: %+v", ga, gb)
		}
	})
	t.Run("a tunnel that does not route", func(t *testing.T) {
		ra, tu := newFake(t), newFake(t)
		h := costRun(t)
		costLink(t, h, idR, ra.URL, true, false)
		costLink(t, h, idT, tu.URL, false, true)
		h.deliver(&Job{Kind: "send", Ev: h.newEvent("question", h.Rid), Scope: "all"})
		if ga := ra.got("/v1/ingest"); len(ga) != 1 || fast(ga[0].body) {
			t.Errorf("%+v", ga)
		}
	})
	t.Run("a relay-only job", func(t *testing.T) {
		ra := newFake(t)
		h := costRun(t)
		costLink(t, h, idR, ra.URL, true, false)
		e := h.newEvent("question", h.Rid)
		e.NoTunnel = true
		h.deliver(&Job{Kind: "send", Ev: e, Scope: "relay"})
		if ga := ra.got("/v1/ingest"); len(ga) != 1 || !fast(ga[0].body) {
			t.Errorf("%+v", ga)
		}
	})
	t.Run("seal", func(t *testing.T) {
		h := costRun(t)
		l := askLink(false)
		l.TunnelRouting = true
		for _, c := range []struct {
			ev       string
			noTunnel bool
			want     bool
		}{{"done", true, true}, {"done", false, false}, {"resolved", true, false}, {"usage", true, false}} {
			e := h.newEvent(c.ev, h.Rid)
			e.NoTunnel = c.noTunnel
			if b, _ := h.seal(l, e); fast(b) != c.want {
				t.Errorf("%s no tunnel %v: %s", c.ev, c.noTunnel, b[:min(len(b), 100)])
			}
		}
		e := h.newEvent("done", h.Rid)
		e.NoTunnel = true
		l.TunnelRouting = false
		if b, _ := h.seal(l, e); fast(b) {
			t.Error("fast to a link without tunnel_routing")
		}
	})
}

// disabledRelay answers every request 503 service_disabled.
type disabledRelay struct {
	*httptest.Server
	mu sync.Mutex
	n  map[string]int
}

func newDisabled(t *testing.T, word string) *disabledRelay {
	t.Helper()
	d := &disabledRelay{n: map[string]int{}}
	d.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.ReadAll(r.Body)
		d.mu.Lock()
		d.n[r.URL.Path]++
		d.mu.Unlock()
		w.WriteHeader(503)
		_, _ = io.WriteString(w, "{\"ok\":false,\"error\":\""+word+"\"}")
	}))
	t.Cleanup(d.Close)
	return d
}

func (d *disabledRelay) hits(path string) int {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.n[path]
}

// A relay's 503 service_disabled is not tried again, ends a wait on it at once, and the link
// is left alone for a minute; any other 503 is tried again as before.
func TestServiceDisabled(t *testing.T) {
	noWaits(t)
	for _, word := range []string{"service_disabled", "service-disabled"} {
		t.Run(word, func(t *testing.T) {
			d := newDisabled(t, word)
			h, l := retryHome(t, d.URL, false)
			h.retry = true
			if a := h.post(context.Background(), l, "done", "{}", 0); a.code != 503 || a.tries != 1 || d.hits("/v1/ingest") != 1 {
				t.Fatalf("%+v, %d sent", a, d.hits("/v1/ingest"))
			}
			if h.loadLink(l.File) != nil {
				t.Error("the link is used again at once")
			}
			if !strings.Contains(readLog(t, h), "service-disabled") {
				t.Errorf("log: %s", readLog(t, h))
			}
			// A minute later it is used again.
			old := time.Now().Add(-2 * relayPause)
			if err := os.Chtimes(h.run(l.ID+".paused"), old, old); err != nil {
				t.Fatal(err)
			}
			if h.loadLink(l.File) == nil {
				t.Error("the link is still left alone after the pause")
			}
		})
	}
	t.Run("poll", func(t *testing.T) {
		d := newDisabled(t, "service_disabled")
		h, l := retryHome(t, d.URL, false)
		start := time.Now()
		v := h.poll(context.Background(), l, "0123456789abcdef", testNonce, time.Now().Add(30*time.Second), pollStep)
		if v.r != "none" || d.hits("/v1/decision") != 1 || time.Since(start) > 5*time.Second {
			t.Errorf("%+v after %d polls, %v", v, d.hits("/v1/decision"), time.Since(start))
		}
	})
	t.Run("a tunnel", func(t *testing.T) {
		d := newDisabled(t, "service_disabled")
		h, l := retryHome(t, d.URL, true)
		h.post(context.Background(), l, "done", "{}", 0)
		if sys.IsFile(h.run(l.ID + ".paused")) {
			t.Error("a tunnel was paused")
		}
	})
}

// A session's done that asks nothing goes to the relay links once within relay_cooldown (45 s)
// of the last done that went to them, and its error once within 45 s of the last error; the
// tunnels get every one. A done that asks, a question and the end of a turn a person started never
// wait; one the tunnels kept from every relay, or no relay link took, starts no cooldown.
func TestRelayCooldown(t *testing.T) {
	runJobsHere(t)
	noWaits(t)
	setup := func(t *testing.T, conf, relayURL string) (*Hook, *fakeLink, *fakeLink) {
		ra, tu := newFake(t), newFake(t)
		if relayURL == "" {
			relayURL = ra.URL
		}
		h := costRun(t)
		costLink(t, h, idR, relayURL, false, false)
		costLink(t, h, idT, tu.URL, false, true)
		costAlerts(t, h, "v=1\nagent\tclaude-code\tv=1\nclaude-code\ts1\t-\tall\t100\n")
		if conf != "" {
			if err := os.WriteFile(filepath.Join(h.StDir, "agent-hook.conf"), []byte(conf), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		h.Now = 1000
		return h, ra, tu
	}
	send := func(h *Hook, at int64, ev string, asks bool) {
		h.Now = at
		asEvent(h, ev, asks)
		h.send(ev, h.Rid, "all", "", "")
		h.flush()
	}
	evs := func(f *fakeLink) (out []string) {
		for _, x := range f.got("/v1/ingest") {
			_, r, _ := strings.Cut(x.body, "\"ev\":\"")
			ev, _, _ := strings.Cut(r, "\"")
			out = append(out, ev)
		}
		return out
	}
	t.Run("45 s", func(t *testing.T) {
		h, ra, tu := setup(t, "", "")
		send(h, 1000, "done", false)
		send(h, 1010, "done", false)
		send(h, 1020, "error", false)
		send(h, 1030, "error", false)
		if r, n := strings.Join(evs(ra), " "), len(evs(tu)); r != "done error" || n != 4 {
			t.Fatalf("relay %q, tunnel %d; want \"done error\" and 4", r, n)
		}
		if !strings.Contains(readLog(t, h), "route ev=done cooldown") || !strings.Contains(readLog(t, h), "route ev=error cooldown") {
			t.Errorf("log: %s", readLog(t, h))
		}
		send(h, 1035, "done", true)
		send(h, 1036, "question", false)
		if r := len(evs(ra)); r != 4 {
			t.Fatalf("relay %d after a done that asks and a question; want 4", r)
		}
		if sys.IsFile(filepath.Join(h.skipDir(), "claude-code", "s1")) {
			t.Error("the cooldown counted as kept back")
		}
		// 45 s after the last done that went (at 1000).
		send(h, 1044, "done", false)
		send(h, 1045, "done", false)
		if r := len(evs(ra)); r != 5 {
			t.Errorf("relay %d after the cooldown; want 5", r)
		}
		// The end of a turn a person started goes, and starts the cooldown again.
		h.TurnBy = "user"
		send(h, 1050, "done", false)
		h.TurnBy = ""
		send(h, 1060, "done", false)
		if r := len(evs(ra)); r != 6 {
			t.Errorf("relay %d after a person's turn and another; want 6", r)
		}
	})
	t.Run("another session", func(t *testing.T) {
		h, ra, _ := setup(t, "", "")
		send(h, 1000, "done", false)
		h.RawSid, h.Sid, h.Al.Sid, h.Common = "s2", "s2", "s2", false
		costAlerts(t, h, "v=1\nagent\tclaude-code\tv=1\nclaude-code\ts2\t-\tall\t100\n")
		send(h, 1001, "done", false)
		if r := len(evs(ra)); r != 2 {
			t.Errorf("relay %d; want 2", r)
		}
	})
	t.Run("kept from every relay by the tunnel", func(t *testing.T) {
		h, ra, tu := setup(t, "", "")
		tu.set(func(f *fakeLink) { f.answer = "{\"ok\":true,\"push\":\"sent\",\"skip_relay_links\":[\"" + idR + "\"]}" })
		send(h, 1000, "done", false)
		tu.set(func(f *fakeLink) { f.answer = "{\"ok\":true,\"push\":\"sent\"}" })
		send(h, 1010, "done", false)
		if r := len(evs(ra)); r != 1 || len(evs(tu)) != 2 {
			t.Errorf("relay %d, tunnel %d; want 1 and 2", r, len(evs(tu)))
		}
	})
	t.Run("no relay link took it", func(t *testing.T) {
		s := newScripted(t, 500, 500, 500)
		h, _, _ := setup(t, "", s.URL)
		send(h, 1000, "done", false)
		if sys.IsFile(h.coolFile("done")) {
			t.Error("a cooldown after a done no relay link took")
		}
		send(h, 1010, "done", false)
		if g := s.got(); len(g) != 4 {
			t.Errorf("%d ingests; want 3 tries, then the next done", len(g))
		}
	})
	t.Run("relay_cooldown=0", func(t *testing.T) {
		h, ra, _ := setup(t, "relay_cooldown=0\n", "")
		send(h, 1000, "done", false)
		send(h, 1001, "done", false)
		if r := len(evs(ra)); r != 2 {
			t.Errorf("relay %d; want 2", r)
		}
	})
}

// A Stop with agent_id is a subagent's: no done, no turn end, nothing written for the session.
func TestSubagentStop(t *testing.T) {
	h := costRun(t)
	costLink(t, h, idR, "http://127.0.0.1:1", false, false)
	h.Event, h.AgentID, h.Last = "Stop", "agent-1", "All tests pass."
	h.claude()
	if len(h.jobs) != 0 || sys.IsFile(h.run(h.Sid+".res")) || sys.IsFile(h.run(h.Sid+".turn")) {
		t.Errorf("jobs %+v", h.jobs)
	}
	h.AgentID = ""
	h.claude()
	if !sys.IsFile(h.run(h.Sid + ".res")) {
		t.Error("the session's own Stop ended no turn")
	}
}

// Two copies of a hook run at the same time for a question asked before, more than 30 seconds
// ago: one of them tells it.
func TestOnceTogether(t *testing.T) {
	h := costRun(t)
	for range 20 {
		if err := os.WriteFile(h.run("dd.k"), []byte(itoa(h.Now-60)+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		var wg sync.WaitGroup
		var got atomic.Int32
		for range 4 {
			c := h.fork()
			wg.Go(func() {
				if c.once("k") {
					got.Add(1)
				}
			})
		}
		wg.Wait()
		if got.Load() != 1 {
			t.Fatalf("%d of 4 tell it", got.Load())
		}
	}
}

// While an app's write holds session-alerts, a hook reads its session's level, the move of its
// line too, and writes nothing: it could take away the level just picked. The next event moves it.
func TestAlertsBusy(t *testing.T) {
	h := costRun(t)
	const text = "v=1\nagent\tclaude-code\tv=1\nclaude-code\ts0\ttmux %1\tnone\t100\n"
	costAlerts(t, h, text)
	h.Now = 200
	h.Al.Mk = "tmux %1"
	unlock, err := sys.Lock(WriteLock(h.StDir), 0)
	if err != nil {
		t.Fatal(err)
	}
	h.alertLevel(true, false, true)
	if b, _ := os.ReadFile(h.alertFile()); string(b) != text || h.Al.Found != "none" {
		t.Errorf("busy: level %q, file %q", h.Al.Found, b)
	}
	unlock()
	h.alertLevel(true, false, true)
	if b, _ := os.ReadFile(h.alertFile()); !strings.Contains(string(b), "claude-code\ts1\ttmux %1\tnone\t200\n") || h.Al.Found != "none" {
		t.Errorf("free: level %q, file %q", h.Al.Found, b)
	}
}
