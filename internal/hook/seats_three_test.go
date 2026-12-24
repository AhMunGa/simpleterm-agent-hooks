package hook

import (
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/AhMunGa/simpleterm-agent-hooks/internal/links"
	"github.com/AhMunGa/simpleterm-agent-hooks/internal/relay"
	"github.com/AhMunGa/simpleterm-agent-hooks/internal/sys"
	"github.com/AhMunGa/simpleterm-agent-hooks/internal/tabid"
)

// Found in the review of AhMunGa/simple-term#2211: ways on which a fourth session rang.

// threePicked has three sessions live that were picked by their bell just now.
func threePicked(t *testing.T, h *Hook) {
	t.Helper()
	text := "v=1\n"
	for i := range 3 {
		sid := "c" + strconv.Itoa(i)
		putSeat(h, seat{agent: "codex", sid: sid, pid: 10 + i, marker: "-", seen: h.Now, at: h.Now, sign: tabid.Person})
		text += "codex\t" + sid + "\t-\tneeds-reply\t5\t" + strconv.FormatInt(h.Now-100+int64(i), 10) + "\n"
	}
	costAlerts(t, h, text)
}

// lost tells whether a call says whose it is, and that this one has no seat any more.
func lost(h *Hook, seats []relay.Seat, seat string) bool {
	own := h.seatID("claude-code.s1")
	return seat == own && !slices.ContainsFunc(seats, func(s relay.Seat) bool { return s.ID == own })
}

// An event is made when its session has a seat, and sent when three others were picked: it says whose it is.
func TestSeatLostBeforeItIsSent(t *testing.T) {
	ra, h := newFake(t), seatRun(t)
	h.Now = time.Now().Unix()
	seatProcs(t, func(int) string { return "codex" }, func() int { return 0 })
	l := costLink(t, h, idR, ra.URL, false, false)
	putSeat(h, seat{agent: "claude-code", sid: "s1", marker: "-", seen: h.Now, at: h.Now, sign: tabid.Person})
	asEvent(h, "question", false)
	if got := h.level(); got == "none" {
		t.Fatal("it has a seat as it asks")
	}
	threePicked(t, h)
	h.relayAlert(h.newEvent("question", h.Rid), []*links.Link{l})
	if c := ra.calls("/v1/ingest"); len(c) != 1 || len(c[0].Seats) != 3 || !lost(h, c[0].Seats, c[0].Seat) {
		t.Errorf("sent %+v", c)
	}
}

// The same of a request that a relay had no room for, asked again; and of one whose bell was turned off meanwhile.
func TestSeatLostWhileItWaits(t *testing.T) {
	for _, how := range []string{"three others are picked", "its bell is turned off"} {
		t.Run(how, func(t *testing.T) {
			ra := newFake(t)
			r, k, cancel := routeRequest(t, "shared", map[string]*fakeLink{"ra": ra})
			defer cancel()
			h := r.h
			h.App, h.RawSid, h.Sid, h.Al.Sid, h.Al.Mk = "claude-code", "s1", "s1", "s1", "-"
			h.Now = time.Now().Unix()
			seatProcs(t, func(int) string { return "codex" }, func() int { return 0 })
			putSeat(h, seat{agent: "claude-code", sid: "s1", marker: "-", seen: h.Now, at: h.Now, sign: tabid.Person})
			ra.set(func(f *fakeLink) { f.answer = "{\"ok\":true,\"push\":\"limited\"}" })
			r.askRelays(route{}, "")
			r.replayDone(<-r.replays)
			if how == "its bell is turned off" {
				costAlerts(t, h, "v=1\nclaude-code\ts1\t-\tnone\t5\t"+itoa(h.Now)+"\n")
			} else {
				threePicked(t, h)
			}
			ra.set(func(f *fakeLink) { f.answer = "{\"ok\":true,\"push\":\"no-seat\"}" })
			k["ra"].next = time.Now()
			r.askAgain()
			r.replayDone(<-r.replays)
			c := ra.calls("/v1/ingest")
			if len(c) != 2 || lost(h, c[0].Seats, c[0].Seat) || !lost(h, c[1].Seats, c[1].Seat) {
				t.Errorf("asked %+v", c)
			}
			if k["ra"].waiting {
				t.Error("it waits on a relay that shows it to nobody")
			}
		})
	}
}

// The phone installed the app anew: its link is another one, of which the relay knows no host.
func TestNewLinkIsTold(t *testing.T) {
	ra, h := newFake(t), seatRun(t)
	seatProcs(t, func(int) string { return "codex" }, func() int { return 0 })
	told := func(when string, want int) {
		t.Helper()
		if h.tellSeats(); len(ra.got("/v1/seats")) != want {
			t.Errorf("%s: told %d times, want %d", when, len(ra.got("/v1/seats")), want)
		}
	}
	l := costLink(t, h, idR, ra.URL, false, false)
	threePicked(t, h)
	told("picked", 1)
	told("nothing new", 1)
	_ = os.Remove(l.File)
	_ = sys.Write(links.Revoked(h.runDir(), l.ID), "")
	h.Links = nil
	costLink(t, h, idR2, ra.URL, false, false)
	told("another link", 2)
	told("nothing new", 2)
	// An event that went to one device alone leaves nothing to say to the other: the relay knows both.
	h.Links = nil
	_ = sys.Remove(links.Revoked(h.runDir(), idR))
	costLink(t, h, idR, ra.URL, false, false)
	h.heard(ra.URL, []string{idR2}, h.seats())
	told("both are known", 2)
}

// A session with no process of its own that the user picked keeps its seat over a quiet hour, until its end is told or a
// day went by. One that was only written to does not.
func TestQuietPick(t *testing.T) {
	quiet := func(t *testing.T, picked bool, ago int64) *Hook {
		h := seatRun(t)
		seatProcs(t, func(int) string { return "" }, func() int { return 0 })
		text := "v=1\n"
		for i, app := range []string{"opencode", "codex", "opencode"} {
			sid := "q" + strconv.Itoa(i)
			putSeat(h, seat{agent: app, sid: sid, marker: "tmux %" + strconv.Itoa(i), seen: h.Now - ago, at: h.Now - ago, sign: tabid.Person})
			if picked {
				text += app + "\t" + sid + "\t-\tneeds-reply\t5\t" + strconv.FormatInt(h.Now-90000+int64(i), 10) + "\n"
			}
		}
		costAlerts(t, h, text)
		putSeat(h, seat{agent: "claude-code", sid: "s1", marker: "-", seen: h.Now, at: h.Now, sign: tabid.Person})
		return h
	}
	for _, c := range []struct {
		name   string
		picked bool
		ago    int64
		silent bool
	}{
		{"picked, quiet for two hours", true, 7200, true},
		{"picked, quiet for a day", true, 86400, false},
		{"written to, quiet for two hours", false, 7200, false},
		{"written to a while ago", false, 1800, false}, // (s1 was written to last)
	} {
		t.Run(c.name, func(t *testing.T) {
			h := quiet(t, c.picked, c.ago)
			if got := seatLevel(h); (got == "none") != c.silent {
				t.Errorf("s1 at %s: %q", got, bellTexts(h.bells()))
			}
			// Each of the three asks later, and has the seat that it had.
			if !c.silent {
				return
			}
			for i, app := range []string{"opencode", "codex", "opencode"} {
				k := *h
				k.App, k.Al.Sid, k.Now = app, "q"+strconv.Itoa(i), h.Now+60
				if got := seatLevel(&k); got == "none" {
					t.Errorf("%s is silent", k.Al.Sid)
				}
			}
		})
	}
	h := quiet(t, true, 7200)
	_ = sys.Remove(h.run(liveName("codex", "q1", 0))) // (placeLeft)
	if got := seatLevel(h); got == "none" {
		t.Error("the end of one was told, and s1 has not its seat")
	}
}

// What tells that a session with no process of its own is over: then a pick of a day holds no seat against one that lives.
func TestPickIsOver(t *testing.T) {
	apps := []string{"opencode", "codex", "opencode"}
	for _, c := range []struct {
		name   string
		does   func(h *Hook)
		silent bool
	}{
		{"nothing told", func(*Hook) {}, true},
		{"the system was started again", func(h *Hook) {
			for i, app := range apps {
				f := h.run(liveName(app, "q"+strconv.Itoa(i), 0))
				old := booted().Add(-time.Hour)
				_ = os.Chtimes(f, old, old)
			}
		}, false},
		{"its start moved, and the process that serves them runs", func(h *Hook) {
			for i, app := range apps {
				sid := "q" + strconv.Itoa(i)
				putSeat(h, seat{agent: app, sid: sid, server: map[string]int{"opencode": 71, "codex": 72}[app], marker: "-", seen: h.Now - 7200})
				old := booted().Add(-time.Hour)
				_ = os.Chtimes(h.run(liveName(app, sid, 0)), old, old)
			}
		}, true},
		{"its start moved, and each has a process that runs", func(h *Hook) {
			for i, app := range apps {
				sid, pid := "q"+strconv.Itoa(i), map[string]int{"opencode": 71, "codex": 72}[app]*10+i
				_ = sys.Remove(h.run(liveName(app, sid, 0)))
				putSeat(h, seat{agent: app, sid: sid, pid: pid, marker: "-", seen: h.Now - 7200})
				old := booted().Add(-time.Hour)
				_ = os.Chtimes(h.run(liveName(app, sid, pid)), old, old)
			}
		}, true},
		{"the process that served them is gone", func(h *Hook) {
			for i, app := range apps {
				putSeat(h, seat{agent: app, sid: "q" + strconv.Itoa(i), server: 70, marker: "-", seen: h.Now - 7200})
			}
		}, false},
		{"it serves them still", func(h *Hook) {
			for i, app := range apps {
				putSeat(h, seat{agent: app, sid: "q" + strconv.Itoa(i), server: map[string]int{"opencode": 71, "codex": 72}[app], marker: "-", seen: h.Now - 7200})
			}
		}, true},
		{"another agent was heard in the pane of one since, and ended", func(h *Hook) {
			putSeat(h, seat{agent: "grok-build", sid: "g1", pid: 9, marker: "tmux %1", seen: h.Now - 60})
		}, false},
		{"another agent was there before it", func(h *Hook) {
			putSeat(h, seat{agent: "grok-build", sid: "g1", pid: 9, marker: "tmux %1", seen: h.Now - 9000})
		}, true},
		{"another conversation is on the screen of one", func(h *Hook) {
			putSeat(h, seat{agent: "opencode", sid: "g1", marker: "tmux %0", seen: h.Now - 60})
		}, true},
		{"one was deleted in OpenCode", func(h *Hook) {
			k := New("opencode", "")
			k.Now, k.RawSid, k.Sid, k.Ev = h.Now, "q0", "q0", evEnd
			k.handle()
		}, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			h := seatRun(t)
			seatProcs(t, func(pid int) string {
				return map[int]string{71: "opencode", 72: "codex", 710: "opencode", 721: "codex", 712: "opencode"}[pid]
			}, func() int { return 0 })
			text := "v=1\n"
			for i, app := range apps {
				sid := "q" + strconv.Itoa(i)
				putSeat(h, seat{agent: app, sid: sid, marker: "tmux %" + strconv.Itoa(i), seen: h.Now - 7200, at: h.Now - 7200, sign: tabid.Person})
				text += app + "\t" + sid + "\t-\tneeds-reply\t5\t" + strconv.FormatInt(h.Now-90000+int64(i), 10) + "\n"
			}
			costAlerts(t, h, text)
			putSeat(h, seat{agent: "claude-code", sid: "s1", marker: "-", seen: h.Now, at: h.Now, sign: tabid.Person})
			c.does(h)
			if got := seatLevel(h); (got == "none") != c.silent {
				t.Errorf("s1 at %s: %q", got, bellTexts(h.bells()))
			}
		})
	}
}

// A session that a server of its agent has with others is kept with that server's process, and goes with it.
func TestSeatOfServer(t *testing.T) {
	h, bin, pid := seatRun(t), t.TempDir(), strconv.Itoa(os.Getpid())
	stat := filepath.Join(bin, "proc", pid, "stat")
	putFile(t, filepath.Join(bin, "proc", "1", "stat"), "1 (init) S 0 0 0\n")
	putFile(t, stat, pid+" (codex) S 1 0 0\n")
	t.Setenv("SIMPLETERM_HOOK_TEST_IDBIN", bin)
	t.Setenv("SIMPLETERM_HOOK_TEST_IDPPID", pid)
	h.Agent, h.App, h.Tab, h.Began, h.BeganAt = "codex", "codex", &tabid.Tab{Many: true}, true, "terminal"
	h.placeSeen(true)
	if w := strings.Fields(sys.Line(h.run(liveName("codex", "s1", 0)), 1)); len(w) < 2 || w[1] != "-"+pid {
		t.Fatalf("kept as %q", w)
	}
	lives := func() bool {
		k := New("notify", "")
		k.Now = h.Now + 60
		return len(k.live()) == 1
	}
	if !lives() {
		t.Error("its server runs, and it is over")
	}
	_ = os.Remove(stat)
	if lives() {
		t.Error("its server is gone, and it lives")
	}
}

// A person's prompt waits for no relay: a child tells it. Prompts one after the other are one call, with the last word.
func TestPromptIsTold(t *testing.T) {
	ra, h := newFake(t), seatRun(t)
	seatProcs(t, func(int) string { return "" }, func() int { return 0 })
	costLink(t, h, idR, ra.URL, false, false)
	h.Began, h.BeganSign = true, tabid.Person
	t.Setenv("SIMPLETERM_HOOK_TEST_SEATS_WAIT", "0.3")
	var wg sync.WaitGroup
	for i := range 4 {
		k := *h
		sid := "s" + strconv.Itoa(i)
		k.jobs, k.RawSid, k.Sid, k.Al.Sid, k.Now = nil, sid, sid, sid, h.Now+int64(i)
		k.placeSeen(true)
		at := time.Now()
		k.spokenTo(tabid.Person)
		if len(k.jobs) != 1 || time.Since(at) > 200*time.Millisecond {
			t.Fatalf("prompt %d took %v and left %+v", i, time.Since(at), k.jobs)
		}
		wg.Go(k.jobs[0].do)
		time.Sleep(20 * time.Millisecond)
	}
	if n := len(ra.got("/v1/seats")); n != 0 {
		t.Errorf("%d calls while prompts still come", n)
	}
	wg.Wait()
	c := ra.calls("/v1/seats")
	if len(c) != 1 || len(c[0].Seats) != 3 || c[0].Seats[0].ID != h.seatID("claude-code.s3") {
		t.Errorf("told %+v", c)
	}
	// Without a relay there is nothing to do.
	h.Links, h.jobs = nil, nil
	if h.spokenTo(tabid.Person); len(h.jobs) != 0 {
		t.Errorf("no link, and %+v", h.jobs)
	}
}

// A session that was over, or long quiet, and goes on without a prompt takes its place again, and the relays hear it.
func TestGoesOnIsTold(t *testing.T) {
	for _, c := range []struct {
		name string
		does func(h *Hook, f string)
		told bool
	}{
		{"resumed after its end", func(h *Hook, f string) { h.Ev = evStart; _ = sys.Remove(f) }, true},
		{"an event after its end", func(_ *Hook, f string) { _ = sys.Remove(f) }, true},
		{"an event after two quiet hours", func(h *Hook, _ string) { h.Now += 7200 }, true},
		{"the system was started again", func(_ *Hook, f string) { old := booted().Add(-time.Hour); _ = os.Chtimes(f, old, old) }, true},
		{"an event a minute later", func(h *Hook, _ string) { h.Now += 60 }, false},
	} {
		h := seatRun(t)
		seatProcs(t, func(int) string { return "" }, func() int { return 0 })
		costLink(t, h, idR, "http://127.0.0.1:1", false, false)
		h.Ev, h.Began = evToolEnd, true
		h.placeSeen(true)
		h.jobs = nil
		c.does(h, h.run(liveName("claude-code", "s1", 0)))
		if h.placeSeen(h.starts()); (len(h.jobs) == 1) != c.told {
			t.Errorf("%s: %+v", c.name, h.jobs)
		}
	}
}

// A link that the relay does not know, or that was cut, is one it was told of: else each look would call again.
func TestUnknownLinkIsTold(t *testing.T) {
	calls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		_, _ = io.WriteString(w, "{\"ok\":true,\"links\":{\""+idR+"\":\"taken\",\""+idR2+"\":\"unauthorized\"}}")
	}))
	t.Cleanup(srv.Close)
	h := seatRun(t)
	seatProcs(t, func(int) string { return "codex" }, func() int { return 0 })
	costLink(t, h, idR, srv.URL, false, false)
	costLink(t, h, idR2, srv.URL, false, false)
	threePicked(t, h)
	for range 4 {
		h.tellSeats()
	}
	if calls != 1 {
		t.Errorf("four looks at the same list are %d calls", calls)
	}
}

// The clock is set back after a prompt: what the relays hear of it stays the same second, and is no other list.
func TestClockSetBack(t *testing.T) {
	h := seatRun(t)
	seatProcs(t, func(int) string { return "" }, func() int { return 0 })
	putSeat(h, seat{agent: "claude-code", sid: "s1", marker: "-", seen: h.Now, at: h.Now, sign: tabid.Person})
	var keys []string
	for _, by := range []int64{5, -60, -20, 40} {
		t.Setenv("SIMPLETERM_HOOK_TEST_NOW", itoa(h.Now+by))
		s := h.seats()
		if len(s.Seats) != 1 || s.At/1000-s.Seats[0].Ago != h.Now || s.Seats[0].Ago < 0 {
			t.Fatalf("%d s: %+v", by, s)
		}
		keys = append(keys, seatsKey(s))
	}
	if len(slices.Compact(keys)) != 1 {
		t.Errorf("one list, told as %q", keys)
	}
}

// An agent that exits does not wait for a child that is at a relay just now.
func TestExitWaitsForNoOther(t *testing.T) {
	ra, h := newFake(t), seatRun(t)
	seatProcs(t, func(int) string { return "codex" }, func() int { return 0 })
	costLink(t, h, idR, ra.URL, false, false)
	threePicked(t, h)
	unlock, err := sys.Lock(h.run("tell.lock"), time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer unlock()
	h.later(Job{Kind: "seats"})
	at := time.Now()
	h.inline()
	if h.limit != nil {
		h.limit.Stop()
	}
	if n := len(ra.got("/v1/seats")); n != 1 || time.Since(at) > 2*time.Second {
		t.Errorf("held for %v, %d calls", time.Since(at), n)
	}
}

// Two machines with one salt, a shared home or a copy, are two hosts to the relay; a session has one number on both.
func TestTwoMachinesOneSalt(t *testing.T) {
	machine := sys.Machine
	t.Cleanup(func() { sys.Machine = machine })
	h := seatRun(t)
	seatProcs(t, func(int) string { return "codex" }, func() int { return 0 })
	threePicked(t, h)
	hosts := map[string]bool{}
	var seats [][]relay.Seat
	for _, name := range []string{"one", "two", "one"} {
		sys.Machine = func() string { return name }
		s := h.seats()
		hosts[s.Host] = true
		seats = append(seats, s.Seats)
	}
	if len(hosts) != 2 || seats[0][0].ID != seats[1][0].ID {
		t.Errorf("hosts %v, seats %+v", hosts, seats)
	}
}

// This machine has a number, and always the same.
func TestMachine(t *testing.T) {
	if m := sys.Machine(); m == "" || m != sys.Machine() {
		t.Skipf("nothing tells this machine from another: %q", m)
	}
}
