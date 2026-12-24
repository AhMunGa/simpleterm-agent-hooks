package hook

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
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

// What the relays hear of this host's sessions, and when (if/relay-seats#said, #told).

// An event of a session carries who may ring here; the same again without an event is not sent. Another pick is, and another
// word to one that nobody picked, once to each relay, and to one that failed until it took it.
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
		if len(c) != 1 || c[0].Host != h.hostID() || c[0].Seat != h.seatID("claude-code.s1") || len(c[0].Seats) != 1 || c[0].Seats[0].ID != c[0].Seat || c[0].Seats[0].Chosen != 0 {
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
	told("spoken to again", 2, 3)
	putSeat(h, seat{agent: "codex", sid: "s2", pid: 7, marker: "-", seen: h.Now, at: h.Now, sign: tabid.Person})
	told("the picked one was spoken to: its pick counts", 2, 3)
	_ = sys.Remove(h.run("spoke.codex.s2"))
	for _, f := range []string{liveName("codex", "s2", 7), liveName("claude-code", "s1", 0)} {
		_ = sys.Remove(h.run(f))
	}
	h.Ev = evEnd
	h.seatsLater()
	if len(h.jobs) != 1 || h.jobs[0].Kind != "seats" {
		t.Errorf("what is due: %+v", h.jobs)
	}
	told("both ended", 3, 4)
	if h.seatsLater(); len(h.jobs) != 1 {
		t.Error("told, and due again")
	}
	if c := ra.calls("/v1/seats")[2]; c.Seats == nil || len(c.Seats) != 0 {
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

// Events that are of no session carry no seat. One of a session that is not among the three says all the same whose it is:
// the relay has to know, or it rings.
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
	if got := h.seatsOf(&Event{Ev: "permission"}); got == nil || len(got.Seats) != 0 || got.Seat != h.seatID("claude-code.s1") || got.At == 0 {
		t.Errorf("not among them: %+v", got)
	}
	script := *h
	script.App = "script"
	if got := script.seatsOf(&Event{Ev: "permission"}); got != nil {
		t.Errorf("a script's: %+v", got)
	}
}

// Every event of a session says to every link which one it is, by the number that the relays hear, and since when its bell is
// as it is: a phone whose app is closed keeps a session silent by that number, and lets it ring again by a later time.
func TestEventSaysWhose(t *testing.T) {
	said := func(set func(h *Hook), ev string) (string, string) {
		t.Helper()
		h := seatRun(t)
		seatProcs(t, func(int) string { return "codex" }, func() int { return 0 })
		set(h)
		asEvent(h, ev, false)
		var got []string
		for _, tunnel := range []bool{false, true} {
			p, _ := h.plain(&links.Link{ID: idR, Tunnel: tunnel}, h.newEvent(ev, h.Rid))
			var j struct {
				Seat   string
				Chosen int64
			}
			if err := json.Unmarshal([]byte(p), &j); err != nil {
				t.Fatal(err, p)
			}
			if j.Seat != "" && j.Seat != h.seatID("claude-code.s1") {
				t.Errorf("%s: another's number %q", ev, j.Seat)
			}
			got = append(got, map[bool]string{true: "its own", false: "none"}[j.Seat != ""]+" "+itoa(j.Chosen))
		}
		return got[0], got[1]
	}
	line := func(text string) func(h *Hook) {
		return func(h *Hook) { costAlerts(t, h, "v=1\n"+text) }
	}
	for name, c := range map[string]struct {
		set      func(h *Hook)
		ev, want string
	}{
		"nobody set its bell": {func(*Hook) {}, "permission", "its own 0"},
		"picked":              {line("claude-code\ts1\t-\tneeds-reply\t900\t7\n"), "permission", "its own 7"},
		"a done, turned off":  {line("claude-code\ts1\t-\tnone\t900\t8\n"), "done", "its own 8"},
		"another one's line":  {line("claude-code\ts2\t-\tall\t900\t9\n"), "question", "its own 0"},
		"a script's":          {func(h *Hook) { h.App = "script" }, "permission", "none 0"},
		"no number is kept":   {func(h *Hook) { h.StDir += "/gone" }, "permission", "none 0"},
	} {
		if relay, tunnel := said(c.set, c.ev); relay != c.want || tunnel != c.want {
			t.Errorf("%s: a relay reads %q, a tunnel %q, want %q", name, relay, tunnel, c.want)
		}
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

// The app's own calls tell them too: they start with no links in hand.
func TestSeatsToldByTheApp(t *testing.T) {
	runJobsHere(t)
	r, h := newFake(t), seatRun(t)
	seatProcs(t, func(int) string { return "codex" }, func() int { return 0 })
	costLink(t, h, idR, r.URL, false, false)
	putSeat(h, seat{agent: "codex", sid: "s2", pid: 7, marker: "-", seen: time.Now().Unix(), at: time.Now().Unix(), sign: tabid.Person})
	for _, want := range []int{1, 1} {
		if TellSeats(false); len(r.got("/v1/seats")) != want {
			t.Errorf("told %d times, want %d", len(r.got("/v1/seats")), want)
		}
	}
	_ = sys.Remove(h.run(liveName("codex", "s2", 7)))
	if TellSeats(false); len(r.got("/v1/seats")) != 2 || len(r.calls("/v1/seats")[1].Seats) != 0 {
		t.Errorf("killed: %+v", r.calls("/v1/seats"))
	}
}

// A call that the relay had no room for told nothing: it is due still, also where it does not know the other link, or cut it.
func TestSeatsNotTaken(t *testing.T) {
	for said, want := range map[string]bool{"sent": true, "taken": true, "no-seat": true, "limited": false, "revoked": false, "unauthorized": false, "": false} {
		if got := tookSeats(relay.Reply{Code: 200, Links: map[string]string{idR: said, idR2: "limited"}}); (len(got) == 1 && got[0] == idR) != want || !want && len(got) > 0 {
			t.Errorf("%q: %v", said, got)
		}
	}
	for _, said := range []string{"revoked", "unauthorized"} {
		if got := tookSeats(relay.Reply{Code: 200, Links: map[string]string{idR: said}}); len(got) != 1 {
			t.Errorf("%q alone: nothing will change for it, and it is due still", said)
		}
	}
}

// Relays are asked side by side, and each call looks who lives here: with the machine's own process table.
func TestSeatsSideBySide(t *testing.T) {
	h := seatRun(t)
	t.Setenv("SIMPLETERM_HOOK_TEST_RELAY_LEVEL", "")
	for k, pid := range []int{os.Getpid(), os.Getppid(), 1} {
		putSeat(h, seat{agent: "codex", sid: "c" + strconv.Itoa(k), pid: pid, marker: "-", seen: h.Now, at: h.Now, sign: tabid.Person})
	}
	h.look()
	var wg sync.WaitGroup
	for range 8 {
		c := *h
		wg.Go(func() {
			if c.seatsOf(&Event{Ev: "permission"}) == nil {
				_ = c.bells()
			}
		})
	}
	wg.Wait()
}

// An agent that exits is not held up by a relay that does not answer: one round, and what is left is for a child.
func TestLeavingIsShort(t *testing.T) {
	hang := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		<-r.Context().Done()
	}))
	t.Cleanup(hang.Close)
	for name, c := range map[string]struct {
		url  string
		most time.Duration
	}{"refused": {closedURL(t), time.Second}, "no answer": {hang.URL, 6 * time.Second}} {
		t.Run(name, func(t *testing.T) {
			h := costRun(t)
			defer func() {
				if h.limit != nil {
					h.limit.Stop()
				}
			}()
			for n, id := range []string{idR, idR2} {
				rid := strings.Repeat(strconv.Itoa(n+1), 16)
				f := costLink(t, h, id, c.url, false, false).File
				_ = h.owes(owed{Rid: rid, To: []owe{{File: f, ID: id, Rid: rid, May: true}}, Until: time.Now().Unix(), Why: "terminal"})
			}
			h.later(Job{Kind: "results"})
			began := time.Now()
			h.inline()
			if took := time.Since(began); took > c.most {
				t.Errorf("held for %v", took)
			}
			if len(h.jobs) != 1 || h.jobs[0].Kind != "results" || h.jobs[0].H.leaving() {
				t.Errorf("left for a child: %+v", h.jobs)
			}
		})
	}
}

// Where nothing can be written down the run itself says how it ended, once the agent has its answer.
func TestEndUnwritten(t *testing.T) {
	ra := newFake(t)
	r, k, cancel := routeRequest(t, "shared", map[string]*fakeLink{"ra": ra})
	defer cancel()
	if err := os.Mkdir(r.h.owedFile(r.h.Rid), 0o700); err != nil {
		t.Fatal(err)
	}
	r.askRelays(route{}, "")
	r.replayDone(<-r.replays)
	if !k["ra"].waiting {
		t.Fatal("not asked")
	}
	r.finish("terminal", nil, "")
	if c := ra.calls("/v1/end"); len(c) != 1 || c[0].Why != "terminal" || c[0].Rid != k["ra"].rid {
		t.Errorf("its end: %+v", c)
	}
}
