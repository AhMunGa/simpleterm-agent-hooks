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

// Where the levels do not apply (no file, a later format, no line of the agent's own), the relay
// links are at the file's default line, else needs-reply; where they apply, at the session's
// level, else the default line's, else needs-reply. Explicit all and none lines are as before, and
// a session's line always wins over the default.
func TestLevelWithoutFile(t *testing.T) {
	type c struct {
		ev   string
		asks bool
		want bool
	}
	const held, none = true, false
	for _, f := range []struct {
		name, text, alerts string
		cases              []c
	}{
		{"no file", "", "needs-reply", []c{{"done", false, held}, {"error", false, held}, {"done", true, none},
			{"question", false, none}, {"permission", false, none}, {"auth", false, none}, {"notify", false, none}, {"resolved", false, none}}},
		{"a later format", "v=2\nagent\tclaude-code\tv=1\nclaude-code\ts1\t-\tall\t100\n", "needs-reply",
			[]c{{"done", false, held}, {"question", false, none}}},
		{"another agent's line only", "v=1\nagent\tcodex\tv=1\nclaude-code\ts1\t-\tall\t100\n", "needs-reply",
			[]c{{"done", false, held}}},
		{"the agent's line, no session line", "v=1\nagent\tclaude-code\tv=1\n", "needs-reply",
			[]c{{"done", false, held}, {"error", false, held}, {"done", true, none}, {"question", false, none}}},
		{"all", "v=1\nagent\tclaude-code\tv=1\nclaude-code\ts1\t-\tall\t100\n", "all",
			[]c{{"done", false, none}, {"error", false, none}, {"question", false, none}}},
		{"none", "v=1\nagent\tclaude-code\tv=1\nclaude-code\ts1\t-\tnone\t100\n", "none",
			[]c{{"done", true, held}, {"question", false, held}, {"permission", false, held}, {"resolved", false, none}}},
		// The default line: the device's default level, for a session without a line of its own.
		{"default all, no agent line", "v=1\ndefault\tall\n", "all",
			[]c{{"done", false, none}, {"error", false, none}, {"question", false, none}}},
		{"default none, no agent line", "v=1\ndefault\tnone\n", "none",
			[]c{{"done", true, held}, {"question", false, held}, {"permission", false, held}, {"auth", false, held},
				{"notify", false, none}, {"resolved", false, none}, {"test", false, none}, {"usage", false, none}}},
		{"default none, another agent's line only", "v=1\ndefault\tnone\nagent\tcodex\tv=1\nclaude-code\ts1\t-\tall\t100\n", "none",
			[]c{{"question", false, held}}},
		{"default all, the agent's line, no session line", "v=1\nagent\tclaude-code\tv=1\ndefault\tall\n", "all",
			[]c{{"done", false, none}, {"error", false, none}}},
		{"default none, the session's line all wins", "v=1\ndefault\tnone\nagent\tclaude-code\tv=1\nclaude-code\ts1\t-\tall\t100\n", "all",
			[]c{{"done", false, none}, {"question", false, none}}},
		{"default all, the session's line none wins", "v=1\ndefault\tall\nagent\tclaude-code\tv=1\nclaude-code\ts1\t-\tnone\t100\n", "none",
			[]c{{"done", true, held}, {"question", false, held}}},
		{"default needs-reply", "v=1\ndefault\tneeds-reply\n", "needs-reply",
			[]c{{"done", false, held}, {"done", true, none}, {"question", false, none}}},
		{"the last default line that is read counts", "v=1\ndefault\tnone\ndefault\tall\ndefault\tloud\n", "all",
			[]c{{"done", false, none}}},
		{"a default line of another form is not read", "v=1\ndefault\tloud\ndefault\tall\tx\ndefault\t\nDEFAULT\tall\n", "needs-reply",
			[]c{{"done", false, held}, {"question", false, none}}},
		{"a default line in a later format is not read", "v=2\ndefault\tall\n", "needs-reply",
			[]c{{"done", false, held}}},
	} {
		t.Run(f.name, func(t *testing.T) {
			h := costRun(t)
			costLink(t, h, idR, "http://127.0.0.1:1", false, false)
			costLink(t, h, idR2, "http://127.0.0.1:1", false, false)
			if f.text != "" {
				costAlerts(t, h, f.text)
			}
			for _, x := range f.cases {
				asEvent(h, x.ev, x.asks)
				if got := h.holdRelays(x.ev, h.Rid); got != x.want {
					t.Errorf("%s (asks %v): held %v, want %v", x.ev, x.asks, got, x.want)
				}
				// One answer per event: asked again, the same.
				if got := h.holdRelays(x.ev, h.Rid); got != x.want {
					t.Errorf("%s asked again: held %v, want %v", x.ev, got, x.want)
				}
			}
			ps := h.alertParams()
			if len(ps) == 0 || ps[0].K != "alerts" || ps[0].V != f.alerts {
				t.Errorf("state alerts %+v, want %s", ps, f.alerts)
			}
		})
	}
}

// The default line decides before the route: at none a done goes to no relay link, also one with
// tunnel_routing=1 and no tunnel here (its app is away); at all it goes there, with fast.
func TestDefaultLevelRouting(t *testing.T) {
	for _, c := range []struct {
		text     string
		n        int
		withFast bool
	}{{"v=1\ndefault\tnone\n", 0, false}, {"v=1\ndefault\tall\n", 1, true}} {
		ra := newFake(t)
		h := costRun(t)
		costLink(t, h, idR, ra.URL, true, false)
		costAlerts(t, h, c.text)
		asEvent(h, "done", false)
		h.deliver(&Job{Kind: "send", Ev: h.newEvent("done", h.Rid), Scope: "all", Hold: h.holdRelays("done", h.Rid)})
		if g := ra.got("/v1/ingest"); len(g) != c.n || (c.n > 0 && fast(g[0].body) != c.withFast) {
			t.Errorf("%q: relay %+v", c.text, g)
		}
	}
}

// A script's alerts (simpleterm notify, simpleterm ask) are of no agent session: a default line
// keeps none of them from the relay links.
func TestDefaultLevelScript(t *testing.T) {
	h := costRun(t)
	costLink(t, h, idR, "http://127.0.0.1:1", false, false)
	costAlerts(t, h, "v=1\ndefault\tnone\n")
	h.App = "script"
	for _, ev := range []string{"notify", "permission", "question"} {
		asEvent(h, ev, false)
		if h.holdRelays(ev, h.Rid) {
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
	if h.holdRelays("done", h.Rid) {
		t.Error("held with no relay link there")
	}
	if sys.IsFile(filepath.Join(h.skipDir(), "log")) {
		t.Error("counted with no relay link there")
	}
	costLink(t, h, idR, "http://127.0.0.1:1", false, false)
	asEvent(h, "done", false)
	if !h.holdRelays("done", h.Rid) {
		t.Error("a done that asks nothing went to a relay at needs-reply")
	}
	b, _ := os.ReadFile(filepath.Join(h.skipDir(), "log"))
	c, _ := os.ReadFile(filepath.Join(h.skipDir(), "claude-code", "s1"))
	if !strings.HasSuffix(string(b), " claude-code done needs-reply\n") || string(c) != "1 0 0\n" {
		t.Errorf("log %q, counts %q", b, c)
	}
}

// deliver leaves out the relay links the level keeps the event from; the tunnels get it.
func TestDeliverHold(t *testing.T) {
	r, tu := newFake(t), newFake(t)
	h := costRun(t)
	costLink(t, h, idR, r.URL, false, false)
	costLink(t, h, idT, tu.URL, false, true)
	asEvent(h, "done", false)
	h.deliver(&Job{Kind: "send", Ev: h.newEvent("done", h.Rid), Scope: "all", Hold: true})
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
			if s := idle("open"); len(s) != 1 || s[0].Ev.Ev != "question" || s[0].Scope != "tunnel" || s[0].Hold {
				t.Fatalf("a turn without an end: %+v", s)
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
