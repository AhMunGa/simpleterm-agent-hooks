package hook

import (
	"strings"
	"testing"
	"time"

	"github.com/AhMunGa/simpleterm-agent-hooks/internal/sys"
	"github.com/AhMunGa/simpleterm-agent-hooks/internal/tabid"
)

// What the relays hear of this host's sessions, and when (if/relay-seats#said, #told).

// An event of a session carries who may ring here; the same again without an event is not sent, another pick is, once to
// each relay, and to one that failed until it took it.
func TestSeatsTold(t *testing.T) {
	ra, rb := newFake(t), newFake(t)
	h := seatRun(t)
	seatProcs(t, func(int) string { return "codex" }, func() int { return 0 })
	costLink(t, h, idR, ra.URL, false, false)
	costLink(t, h, idR2, rb.URL, false, false)
	putSeat(h, seat{agent: "claude-code", sid: "s1", marker: "-", seen: h.Now, at: h.Now, sign: tabid.Person})
	told := func(when string, a, b int) {
		t.Helper()
		h.tellSeats()
		if x, y := len(ra.got("/v1/seats")), len(rb.got("/v1/seats")); x != a || y != b {
			t.Errorf("%s: told %d and %d times, want %d and %d", when, x, y, a, b)
		}
	}
	asEvent(h, "question", false)
	h.deliver(&Job{Kind: "send", Ev: h.newEvent("question", h.Rid), Scope: "all", Hold: h.holdRelays("question", h.Rid)})
	for _, r := range []*fakeLink{ra, rb} {
		c := r.calls("/v1/ingest")
		if len(c) != 1 || c[0].Host != h.seatID("host") || c[0].Seat != h.seatID("claude-code.s1") || len(c[0].Seats) != 1 || c[0].Seats[0].ID != c[0].Seat || c[0].Seats[0].Chosen != 0 {
			t.Fatalf("the event carries %+v", c)
		}
	}
	told("they heard it with the event", 0, 0)
	putSeat(h, seat{agent: "codex", sid: "s2", pid: 7, marker: "-", seen: h.Now})
	costAlerts(t, h, "v=1\ncodex\ts2\t-\tall\t9\t8\n")
	rb.set(func(f *fakeLink) { f.noSeat = true })
	told("another one was picked", 1, 1)
	c := ra.calls("/v1/seats")[0]
	if len(c.Seats) != 2 || c.Seats[0].ID != h.seatID("codex.s2") || c.Seats[0].Chosen != 8 || c.Seat != "" || len(c.Links) != 1 || c.Links[0].Key == "" {
		t.Errorf("told of %+v", c)
	}
	rb.set(func(f *fakeLink) { f.noSeat = false })
	told("one had failed", 1, 2)
	told("nothing new", 1, 2)
	h.Now += 100
	putSeat(h, seat{agent: "claude-code", sid: "s1", marker: "-", seen: h.Now, at: h.Now, sign: tabid.Person})
	told("spoken to again alone", 1, 2)
	for _, f := range []string{liveName("codex", "s2", 7), liveName("claude-code", "s1", 0)} {
		_ = sys.Remove(h.run(f))
	}
	h.Ev = evEnd
	h.seatsLater()
	if len(h.jobs) != 1 || h.jobs[0].Kind != "seats" {
		t.Errorf("what is due: %+v", h.jobs)
	}
	told("both ended", 2, 3)
	if h.seatsLater(); len(h.jobs) != 1 {
		t.Error("told, and due again")
	}
	if c := ra.calls("/v1/seats")[1]; c.Seats == nil || len(c.Seats) != 0 {
		t.Errorf("at their end %+v", c)
	}
}

// A relay that never heard of this host has nothing to hear while no session may ring.
func TestSeatsNothingToTell(t *testing.T) {
	r, h := newFake(t), seatRun(t)
	costLink(t, h, idR, r.URL, false, false)
	h.Ev = evEnd
	if h.tellSeats(); r.n() != 0 {
		t.Errorf("told %+v", r.got("/v1/seats"))
	}
}

// Events that are of no session carry no seat, and one of a session that is not among the three told of rings by itself.
func TestSeatsOfEvent(t *testing.T) {
	h := seatRun(t)
	seatProcs(t, func(int) string { return "codex" }, func() int { return 0 })
	putSeat(h, seat{agent: "claude-code", sid: "s1", marker: "-", seen: h.Now, at: h.Now, sign: tabid.Person})
	for ev, want := range map[string]bool{"permission": true, "done": true, "notify": false, "test": false, "usage": false} {
		if got := h.seatsOf(&Event{Ev: ev}); (got != nil) != want {
			t.Errorf("%s: %+v", ev, got)
		}
	}
	_ = sys.Remove(h.run("spoke.claude-code.s1"))
	if got := h.seatsOf(&Event{Ev: "permission"}); got != nil {
		t.Errorf("not among them: %+v", got)
	}
	script := *h
	script.App = "script"
	if got := script.seatsOf(&Event{Ev: "permission"}); got != nil {
		t.Errorf("a script's: %+v", got)
	}
}

// The number of a session stays through a restart of its agent, and where none can be kept an approval rings all the same.
func TestSeatNumber(t *testing.T) {
	h := seatRun(t)
	one := h.seatID("claude-code.s1")
	if len(one) != 16 || one != h.seatID("claude-code.s1") || one == h.seatID("claude-code.s2") || strings.Contains(sys.Line(h.StDir+"/seat-salt", 1), one) {
		t.Errorf("numbers %q", one)
	}
	if err := sys.Write(h.StDir+"/seat-salt", "not one\n"); err != nil {
		t.Fatal(err)
	}
	if two := h.seatID("claude-code.s1"); len(two) != 16 || two != h.seatID("claude-code.s1") {
		t.Errorf("after another file: %q", two)
	}
	h.StDir += "/gone"
	if h.seatID("x") != "" || h.seats() != nil {
		t.Error("numbers that cannot be kept")
	}
	costSession := Bell{Agent: "claude-code", Sid: "s1", Marker: "-", Level: "needs-reply", At: 5}
	h.Al.Found, h.Al.Lines = "needs-reply", []Bell{costSession}
	if got := h.level(); got != "needs-reply" {
		t.Errorf("without a number it is at %s", got)
	}
}

// no-seat is what a level of none is: a request waits on no relay, nothing says there how it ended, and it is not asked again.
func TestNoSeat(t *testing.T) {
	ra := newFake(t)
	ra.set(func(f *fakeLink) { f.answer = "{\"ok\":true,\"push\":\"no-seat\"}" })
	r, k, cancel := routeRequest(t, "shared", map[string]*fakeLink{"ra": ra})
	defer cancel()
	r.askRelays(route{}, "")
	for end := time.Now().Add(3 * time.Second); time.Now().Before(end) && !k["ra"].took; {
		select {
		case d := <-r.replays:
			r.replayDone(d)
		case <-time.After(20 * time.Millisecond):
		}
	}
	if a := k["ra"].ans; a.push != "no-seat" || a.again() || a.mayShow() || k["ra"].waiting {
		t.Errorf("answered %+v, waiting %v", a, k["ra"].waiting)
	}
	if r.relaysOver("terminal", nil) {
		t.Error("its end is due")
	}
	h := costRun(t)
	costLink(t, h, idR, ra.URL, false, false)
	asEvent(h, "question", false)
	e := h.newEvent("question", h.Rid)
	e.TS = "1"
	if took := h.relayAlert(e, h.relayLinks()); took != 0 {
		t.Errorf("an alert nobody was told of counts as taken: %d", took)
	}
}
