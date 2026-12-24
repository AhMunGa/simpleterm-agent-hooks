package hook

import (
	"os"
	"slices"
	"strconv"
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
