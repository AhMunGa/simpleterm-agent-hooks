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

// Which events of session s1 go to the relays: by its line, and by the seats: the picked ones first, the latest before
// the earlier, then those a person spoke to last; none for a fourth.
func TestLevels(t *testing.T) {
	const needs, all = "question permission auth asks error", "question permission auth asks error done"
	now := time.Now().Unix()
	line := func(sid, level string) string {
		return "claude-code\t" + sid + "\t-\t" + level + "\t" + itoa(now) + "\n"
	}
	// Picked so many seconds ago.
	pick := func(sid string, ago int64) string {
		return strings.TrimSuffix(line(sid, "needs-reply"), "\n") + "\t" + itoa(now-ago) + "\n"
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
		{"its line: none, though spoken to", "v=1\n" + line("s1", "none"), "s1", "", "", "none", ""},
		{"no line, never spoken to", "v=1\n", "", "", "", "none", ""},
		{"no line, the last one spoken to", "v=1\n", "s1 s2 s3 s4", "", "", "needs-reply", needs},
		{"three were picked", "v=1\n" + pick("s2", 9) + pick("s3", 8) + pick("s4", 7), "s1", "", "", "none", ""},
		{"three were picked, and one of them ended", "v=1\n" + pick("s2", 9) + pick("s3", 8) + pick("s4", 7), "s1", "s3", "", "needs-reply", needs},
		{"one that is off takes none", "v=1\n" + line("s2", "none") + pick("s3", 9), "s2 s3 s4 s1", "", "", "needs-reply", needs},
		{"picked, the last of four", "v=1\n" + pick("s1", 1) + pick("s2", 9) + pick("s3", 8) + pick("s4", 7), "s2 s3 s4", "", "", "needs-reply", needs},
		{"picked, and three others after it", "v=1\n" + pick("s1", 10) + pick("s2", 9) + pick("s3", 8) + pick("s4", 7), "s1", "", "", "none", ""},
		{"no file: three", "", "s2 s3 s1", "", "", "needs-reply", needs},
		{"no file: not a fourth", "", "s2 s3 s4 s1", "", "", "none", ""},
		{"a later format", "v=2\n" + line("s1", "none"), "s1", "", "", "needs-reply", needs},
		{"one of which nothing is told comes after a person's of the same hour", "v=1\n", "- s2 s3 s4", "", "s1", "none", ""},
		{"and before one of an hour ago", "v=1\n", "- s2 s3 " + strings.Repeat("- ", 61) + "s4", "", "s1", "needs-reply", needs},
		{"and takes what they leave", "v=1\n", "s2 s3", "", "s1", "needs-reply", needs},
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
			for _, sid := range []string{"s1", "s2", "s3", "s4"} {
				if slices.Contains(strings.Fields(f.over), sid) {
					continue
				}
				s := seat{agent: "claude-code", sid: sid, seen: now, marker: "-"}
				if k := slices.Index(strings.Fields(f.spoken), sid); k >= 0 {
					s.at, s.sign = now-int64(k)*60, tabid.Person
				} else if f.untold == sid {
					s.at, s.sign = now, tabid.Untold
				}
				putSeat(h, s)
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
			if x, y, z = len(ra.got("/v1/ingest"))+len(ra.got("/v1/end")), len(rb.got("/v1/ingest"))+len(rb.got("/v1/end")), len(tun.got("/v1/ingest")); x == a && y == b && z == c {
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
	r.askRelays(route{}, "")
	if r.relaysOver("terminal", nil) || ra.n() != 0 || k["ra"].ev != nil || sys.IsFile(r.h.owedFile(r.h.Rid)) {
		t.Errorf("sent %d; %+v", ra.n(), k["ra"])
	}
}

// The end of a plan question goes to no device whose question the level kept back, and to none where
// nobody has begun to send the question: that is taken back.
func TestLevelPlanEnd(t *testing.T) {
	for _, c := range []struct {
		level string
		sent  bool
		asked int
		ends  int
	}{{"none", true, 0, 0}, {"all", true, 1, 1}, {"all", false, 0, 0}} {
		r := newFake(t)
		h := costRun(t)
		costLink(t, h, idR, r.URL, false, false)
		costSession(t, h, c.level)
		asEvent(h, "question", false)
		rid := h.Rid
		h.planOpen("the plan")
		h.jobs = nil
		question := &Job{Ev: h.newEvent("question", rid), Scope: "all", Hold: h.holdRelays("question", rid)}
		if c.sent {
			h.deliver(question)
		}
		if !h.planEnd(h.Sid, rid, "terminal") {
			t.Fatal("no end")
		}
		for k := range h.jobs {
			h.jobs[k].do()
		}
		if !c.sent {
			h.deliver(question)
		}
		if a, e := len(r.got("/v1/ingest")), len(r.got("/v1/end")); a != c.asked || e != c.ends || sys.IsFile(h.owedFile(rid)) {
			t.Errorf("%+v: %d asked, %d ends", c, a, e)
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
				h.Ev, h.NType, h.Last, h.In.Key = evNotice, "idle_prompt", "Should I use A or B?", at
				h.agent().on(h)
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
		l := askLink(false)
		for _, c := range []struct{ fast, noTunnel, routing, want bool }{
			{false, true, true, true}, {false, false, true, false}, {false, true, false, false}, {true, false, false, true},
		} {
			l.TunnelRouting = c.routing
			if e := (&Event{Fast: c.fast, NoTunnel: c.noTunnel}); e.needsNow(l) != c.want {
				t.Errorf("%+v", c)
			}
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

// A relay's 503 service_disabled is not tried again, and the link is left alone for a minute; any other 503 is tried again
// as before. A wait on it ends at once where the agent asks in its own window only after the hook; elsewhere the request
// goes there once that minute is over, one that began in it too.
func TestServiceDisabled(t *testing.T) {
	noWaits(t)
	for _, word := range []string{"service-disabled"} {
		t.Run(word, func(t *testing.T) {
			d := newDisabled(t, word)
			h, l := retryHome(t, d.URL, false)
			h.retry = true
			if a := h.ingest(t.Context(), l, h.newEvent("done", h.Rid), 0); a.code != 503 || a.tries != 1 || d.hits("/v1/ingest") != 1 {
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
	t.Run("a request that waits", func(t *testing.T) {
		d := newDisabled(t, "service-disabled")
		r, _, cancel := routeRequest(t, "hidden", nil)
		defer cancel()
		costLink(t, r.h, idR, d.URL, false, false)
		l, _ := links.Load(r.h.Links[0], r.h.runDir())
		r.links = []*reqLink{{l: l}}
		if c, from, out, took := sendAndWait(r); c.act != "" || from != nil || out != "window" || d.hits("/v1/ingest") != 1 || d.hits("/v1/bell") != 0 || took > 5*time.Second {
			t.Errorf("%+v %v %s after %v, %d asked", c, from, out, took, d.hits("/v1/ingest"))
		}
	})
	for _, began := range []string{"before", "after"} {
		t.Run("switched off for a moment, asked "+began, func(t *testing.T) {
			was := relayPause
			relayPause = 400 * time.Millisecond
			t.Cleanup(func() { relayPause = was })
			s := newRelayScript(t, reply{503, "service-disabled"}, reply{200, ""})
			r, _, cancel := routeRequest(t, "shared", nil)
			defer cancel()
			l := costLink(t, r.h, idR, s.URL, false, false)
			k, want := &reqLink{l: l}, 2
			if began == "after" {
				// It heard so from another request a moment ago.
				r.h.relayOff(l)
				want = 1
				if got := r.h.linksFor(false); len(got) != 0 {
					t.Error("one that nobody is patient for has the link too")
				}
				if got := r.h.linksFor(r.patient()); len(got) != 1 || got[0].l.ID != l.ID {
					t.Fatalf("the request leaves the link out: %+v", got)
				}
				s.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, q *http.Request) {
					b, _ := io.ReadAll(q.Body)
					s.mu.Lock()
					s.paths = append(s.paths, q.URL.Path)
					s.mu.Unlock()
					_, _ = io.WriteString(w, saidSent(b))
				})
			}
			r.links, r.deadline = []*reqLink{k}, time.Now().Add(4*time.Second)
			r.askRelays(route{}, "")
			if began == "after" && (s.n() != 0 || k.mayShow()) {
				t.Error("asked while it is off, or taken for one that shows it")
			}
			for end := time.Now().Add(3 * time.Second); time.Now().Before(end) && !k.waiting; {
				r.askAgain()
				select {
				case d := <-r.replays:
					r.replayDone(d)
				case <-time.After(20 * time.Millisecond):
				}
				if r.answerable(true) != 1 {
					t.Fatal("the hook gave up on it")
				}
			}
			n := 0
			s.mu.Lock()
			for _, p := range s.paths {
				if p == "/v1/ingest" {
					n++
				}
			}
			s.mu.Unlock()
			if !k.waiting || n != want {
				t.Errorf("waiting %v after %d calls, want %d", k.waiting, n, want)
			}
		})
	}
	t.Run("a tunnel", func(t *testing.T) {
		d := newDisabled(t, "service-disabled")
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
	h.Ev, h.AgentID, h.Last = evStop, "agent-1", "All tests pass."
	h.agent().on(h)
	if len(h.jobs) != 0 || sys.IsFile(h.run(h.Sid+".res")) || sys.IsFile(h.run(h.Sid+".turn")) {
		t.Errorf("jobs %+v", h.jobs)
	}
	h.AgentID = ""
	h.agent().on(h)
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
