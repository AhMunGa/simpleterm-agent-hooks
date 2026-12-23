package hook

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/AhMunGa/simpleterm-agent-hooks/internal/links"
	"github.com/AhMunGa/simpleterm-agent-hooks/internal/sys"
	"github.com/AhMunGa/simpleterm-agent-hooks/internal/wire"
)

// The relay cost defenses: the level where the session-alerts file does not apply; an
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

// costLevel gives a relay link's device a level (alerts of its link file).
func costLevel(t *testing.T, l *links.Link, level string) {
	t.Helper()
	b, _ := os.ReadFile(l.File)
	if err := os.WriteFile(l.File, append(b, []byte("alerts="+level+"\n")...), 0o600); err != nil {
		t.Fatal(err)
	}
}

// What a relay link gets: the session's own level where the levels apply to its agent, for every
// link; else the level of the link's device, needs-reply for one that says none (or no level).
func TestLinkLevels(t *testing.T) {
	const agent = "v=1\nagent\tclaude-code\tv=1\n"
	type c struct {
		ev   string
		asks bool
		held string // of a (idR) and b (idR2), the links the event is kept from
	}
	for _, f := range []struct {
		name, text, a, b, alerts string
		cases                    []c
	}{
		{"no file, no level", "", "", "", "default", []c{{"done", false, "ab"}, {"error", false, ""}, {"done", true, ""},
			{"question", false, ""}, {"permission", false, ""}, {"auth", false, ""}, {"notify", false, ""}, {"resolved", false, ""}}},
		{"a later format", "v=2\nagent\tclaude-code\tv=1\nclaude-code\ts1\t-\tall\t100\n", "", "", "default",
			[]c{{"done", false, "ab"}, {"question", false, ""}}},
		{"another agent's line only", "v=1\nagent\tcodex\tv=1\nclaude-code\ts1\t-\tall\t100\n", "", "", "default",
			[]c{{"done", false, "ab"}}},
		{"the agent's line, no session line", agent, "", "", "default",
			[]c{{"done", false, "ab"}, {"error", false, ""}, {"done", true, ""}, {"question", false, ""}}},
		// Two devices: a phone at none keeps nothing from a tablet.
		{"none and all", agent, "none", "all", "default", []c{{"done", false, "a"}, {"error", false, "a"}, {"done", true, "a"},
			{"question", false, "a"}, {"permission", false, "a"}, {"auth", false, "a"}, {"notify", false, ""}, {"resolved", false, ""}, {"test", false, ""}, {"usage", false, ""}}},
		{"none and one that says nothing, no file", "", "none", "", "default", []c{{"done", false, "ab"}, {"question", false, "a"}}},
		{"needs-reply and all", agent, "needs-reply", "all", "default", []c{{"done", false, "a"}, {"done", true, ""}, {"question", false, ""}}},
		{"a word that is no level is needs-reply", "", "loud", "All", "default", []c{{"done", false, "ab"}, {"question", false, ""}}},
		// The session's own level is for every device.
		{"the session's all, over none", agent + "claude-code\ts1\t-\tall\t100\n", "none", "", "all",
			[]c{{"done", false, ""}, {"error", false, ""}, {"question", false, ""}}},
		{"the session's needs-reply, over all and none", agent + "claude-code\ts1\t-\tneeds-reply\t100\n", "none", "all", "needs-reply",
			[]c{{"done", false, "ab"}, {"done", true, ""}, {"question", false, ""}}},
		{"the session's none, over all", agent + "claude-code\ts1\t-\tnone\t100\n", "all", "", "none",
			[]c{{"done", true, "ab"}, {"question", false, "ab"}, {"permission", false, "ab"}, {"resolved", false, ""}}},
		{"a session line without its agent's line is no level", "v=1\nagent\tcodex\tv=1\nclaude-code\ts1\t-\tnone\t100\n", "all", "", "default",
			[]c{{"done", false, "b"}, {"question", false, ""}}},
	} {
		t.Run(f.name, func(t *testing.T) {
			h := costRun(t)
			for id, level := range map[string]string{idR: f.a, idR2: f.b} {
				if l := costLink(t, h, id, "http://127.0.0.1:1", false, false); level != "" {
					costLevel(t, l, level)
				}
			}
			if f.text != "" {
				costAlerts(t, h, f.text)
			}
			held := func(ev string) string {
				got := ""
				for _, id := range h.holdRelays(ev, h.Rid).ids() {
					got += map[string]string{idR: "a", idR2: "b"}[id]
				}
				return got
			}
			for _, x := range f.cases {
				asEvent(h, x.ev, x.asks)
				if got := held(x.ev); got != x.held {
					t.Errorf("%s (asks %v): kept from %q, want %q", x.ev, x.asks, got, x.held)
				}
				// One answer per event: asked again, the same.
				if got := held(x.ev); got != x.held {
					t.Errorf("%s asked again: kept from %q, want %q", x.ev, got, x.held)
				}
			}
			ps := h.alertParams()
			if len(ps) == 0 || ps[0].K != "alerts" || ps[0].V != f.alerts {
				t.Errorf("state alerts %+v, want %s", ps, f.alerts)
			}
		})
	}
}

// Once: the first done goes to a link at needs-reply, also for a session that was off, and the next
// does not, though a writer that holds the lock keeps the line from changing; then the level that
// was there is back.
func TestOnceWithoutLock(t *testing.T) {
	const agent = "v=1\nagent\tclaude-code\tv=1\n"
	h := costRun(t)
	costLink(t, h, idR, "http://127.0.0.1:1", false, false)
	line := "claude-code\ts1\t-\tnone\t" + itoa(h.Now)
	costAlerts(t, h, agent+line+"\tonce\n")
	unlock, err := sys.Lock(WriteLock(h.StDir), time.Second)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []int{0, 1} {
		asEvent(h, "done", false)
		if got := h.holdRelays("done", h.Rid); len(got) != want {
			t.Errorf("held %v, want %d", got, want)
		}
		h.onceOver()
	}
	if h.ownLevel() != "none" {
		t.Errorf("level %q", h.ownLevel())
	}
	unlock()
	h.alertLevel(false, false, false)
	b, _ := os.ReadFile(h.alertFile())
	if string(b) != agent+line+"\n" || sys.IsFile(h.onceNote()) {
		t.Errorf("file %q, note %v", b, sys.IsFile(h.onceNote()))
	}
}

// A sub-agent raises no alert: no relay link gets its request, at any level. Its session alerts once
// while any of them waits, at its own level, and that is taken back after the last of them. The
// tunnel gets all of it.
func TestSubAgentAlert(t *testing.T) {
	spawn := spawnFed
	spawnFed = func(_ string, _ *os.File, args ...string) error { RunJobs(args[1]); return nil }
	t.Cleanup(func() { spawnFed = spawn })
	ra, rb, tun := newFake(t), newFake(t), newFake(t)
	h := costRun(t)
	costLevel(t, costLink(t, h, idR, ra.URL, false, false), "needs-reply")
	costLevel(t, costLink(t, h, idR2, rb.URL, false, false), "none")
	costLink(t, h, idT, tun.URL, false, true)
	got := func(when string, a, b, c int) {
		t.Helper()
		if x, y, z := len(ra.got("/v1/ingest")), len(rb.got("/v1/ingest")), len(tun.got("/v1/ingest")); x != a || y != b || z != c {
			t.Errorf("%s: the relays got %d and %d, the tunnel %d; want %d, %d and %d", when, x, y, z, a, b, c)
		}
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
	got("two ask", 1, 0, 3)
	for k, c := range subs {
		c.endWaits("terminal", false, "")
		c.flush()
		got("ended "+c.SubID, 1+k, 0, 4+2*k)
	}
}

// The levels decide before the route: at none a done goes to no relay link, also one with
// tunnel_routing=1 and no tunnel here (its app is away); at all it goes there, with fast.
func TestLinkLevelRouting(t *testing.T) {
	ra, rb := newFake(t), newFake(t)
	h := costRun(t)
	costLevel(t, costLink(t, h, idR, ra.URL, true, false), "none")
	costLevel(t, costLink(t, h, idR2, rb.URL, true, false), "all")
	asEvent(h, "done", false)
	h.deliver(&Job{Kind: "send", Ev: h.newEvent("done", h.Rid), Scope: "all", Hold: h.holdRelays("done", h.Rid)})
	if g := ra.got("/v1/ingest"); len(g) != 0 {
		t.Errorf("none: relay %+v", g)
	}
	if g := rb.got("/v1/ingest"); len(g) != 1 || !fast(g[0].body) {
		t.Errorf("all: relay %+v", g)
	}
}

// A request goes to, and waits on, the relay links whose level lets it through, and only they
// hear its end.
func TestLinkLevelRequest(t *testing.T) {
	ra, rb := newFake(t), newFake(t)
	r, k, cancel := routeRequest(t, "shared", map[string]*fakeLink{"ra": ra, "rb": rb})
	defer cancel()
	// An agent's: a script's request has no level.
	r.h.App = "claude-code"
	costLevel(t, k["ra"].l, "none")
	if left := r.relays(route{}, r.holds()); len(left) != 1 || left[0] != k["rb"] {
		t.Errorf("left %v", left)
	}
	r.pass("relay", true, "", 5*time.Second, false)
	if a, b := len(ra.got("/v1/ingest")), len(rb.got("/v1/ingest")); a != 0 || b != 1 || k["ra"].marked || k["ra"].told() || !k["rb"].marked {
		t.Errorf("sent to none %d, to the other %d; marked %v, told %v", a, b, k["ra"].marked, k["ra"].told())
	}
}

// The end of a plan question goes to the relay links that got the question, and to no device whose
// level kept it (the record's line 6).
func TestLinkLevelPlanEnd(t *testing.T) {
	ra, rb := newFake(t), newFake(t)
	h := costRun(t)
	costLevel(t, costLink(t, h, idR, ra.URL, false, false), "none")
	costLevel(t, costLink(t, h, idR2, rb.URL, false, false), "all")
	asEvent(h, "question", false)
	rid := h.Rid
	h.planOpen("the plan")
	if b, _ := os.ReadFile(h.run("pq." + h.Sid + "." + rid)); sys.LineOf(string(b), 6) != "relay "+idR {
		t.Errorf("record %q", b)
	}
	h.jobs = nil
	if !h.planEnd(h.Sid, rid, "terminal") || len(h.jobs) != 1 {
		t.Fatalf("jobs %+v", h.jobs)
	}
	h.jobs[0].H.deliver(&h.jobs[0])
	if a, b := len(ra.got("/v1/ingest")), len(rb.got("/v1/ingest")); a != 0 || b != 1 {
		t.Errorf("the end: %d to the link at none, %d to the other", a, b)
	}
}

// A script's alerts (simpleterm notify, simpleterm ask) are of no agent session: a device's level
// keeps none of them from its relay link.
func TestLinkLevelScript(t *testing.T) {
	h := costRun(t)
	costLevel(t, costLink(t, h, idR, "http://127.0.0.1:1", false, false), "none")
	h.App = "script"
	for _, ev := range []string{"notify", "permission", "question"} {
		asEvent(h, ev, false)
		if len(h.holdRelays(ev, h.Rid)) > 0 {
			t.Errorf("a script's %s kept back", ev)
		}
	}
}

// What needs-reply keeps from the relay links is counted and logged; nothing is where only
// tunnels are there (they get every event).
func TestLevelWithoutFileCounts(t *testing.T) {
	h := costRun(t)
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
	// Kept from one device and sent to another: not counted.
	costLevel(t, costLink(t, h, idR2, "http://127.0.0.1:1", false, false), "all")
	asEvent(h, "done", false)
	if got := h.holdRelays("done", h.Rid); len(got) != 1 || !got[idR] {
		t.Errorf("held %v", got)
	}
	if c, _ = os.ReadFile(filepath.Join(h.skipDir(), "claude-code", "s1")); string(c) != "1 0 0\n" {
		t.Errorf("counts %q", c)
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
	if b, _ := os.ReadFile(h.alertFile()); string(b) != text || h.Al.Found != "none" || !h.Al.Applies {
		t.Errorf("busy: level %q, file %q", h.Al.Found, b)
	}
	unlock()
	h.alertLevel(true, false, true)
	if b, _ := os.ReadFile(h.alertFile()); !strings.Contains(string(b), "claude-code\ts1\ttmux %1\tnone\t200\n") || h.Al.Found != "none" {
		t.Errorf("free: level %q, file %q", h.Al.Found, b)
	}
}
