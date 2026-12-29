package hook

import (
	"cmp"
	"context"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/AhMunGa/simpleterm-agent-hooks/internal/links"
	"github.com/AhMunGa/simpleterm-agent-hooks/internal/relay"
	"github.com/AhMunGa/simpleterm-agent-hooks/internal/sys"
	"github.com/AhMunGa/simpleterm-agent-hooks/internal/tabid"
	"github.com/AhMunGa/simpleterm-agent-hooks/internal/wire"
)

// Which sessions may ring the user's devices (if/session-alerts-hook#places, if/relay-seats). Three of an account do,
// whatever hosts they run on: those the user picked by their bell in the app, the latest first, then those that a person
// spoke to last (spokenTo). This host knows its own and tells its relays the first three of them; the relay, which hears
// of all hosts, says no-seat to a fourth. Every other session is silent.
//
// One rule says what counts against a session that asks: a seat is taken only by a session known to live (living),
// picked or not. The one that asks lives, and is counted from then on: no fourth rings.

// maxSeats is how many sessions of an account ring; maxBells, how many the app is told of: the lines of sessions long
// gone stay for a month (#continuity).
const maxSeats, maxBells = 3, 64

// untoldBefore is by how much a prompt that nothing says a person gave counts as an earlier one: the
// hooks of Codex's shared server and of OpenCode 2.x's service are never told. heardFor is how long
// after its last hook event a session with no process of its own is known to live, pickedFor one that
// the user picked: Codex runs so by default, and a pick outlasts lunch.
const untoldBefore, heardFor, pickedFor = 3600, 3600, 86400

// level is the level this session alerts at, on every device. A test build (-tags hooktest) takes
// SIMPLETERM_HOOK_TEST_RELAY_LEVEL for a session without a line, also in a run without
// SIMPLETERM_HOOK_TEST=1: tests/run_tests.py runs every case at all, so that its relay sees every
// event, but the cases of the levels themselves. A released program never reads it
// (t_release_build).
func (h *Hook) level() string {
	if h.Al.Found == "none" {
		return "none"
	}
	if v := os.Getenv("SIMPLETERM_HOOK_TEST_RELAY_LEVEL"); h.Al.Found == "-" && sys.Testing && links.IsLevel(v) {
		return v
	}
	bs, own := h.bells(), seatName(h.App, h.Al.Sid)
	switch k := slices.IndexFunc(bs, func(b Bell) bool { return b.Lives && seatName(b.Agent, b.Sid) == own }); {
	case k >= maxSeats, k < 0 && h.Al.Found == "-":
		return "none"
	case h.Al.Found == "-":
		return bs[k].Level
	}
	return h.Al.Found
}

// bells are the sessions of this host that may ring: the picked ones, and of the others those among the first three, in the
// order in which they have seats (if/relay-seats#order); after them the picks whose session is not known to live, for the
// app's list.
func (h *Hook) bells() (out []Bell) {
	living, had, mine := h.living(), make([]bool, len(h.Al.Lines)), seatName(h.App, h.Al.Sid)
	for _, s := range living {
		if s.worker {
			continue // it rings no device, whoever wrote to it
		}
		b := Bell{Agent: s.agent, Sid: s.sid, Marker: s.marker, Level: "needs-reply", Spoke: max(s.order(), 0)}
		if seatName(s.agent, s.sid) == mine && h.Al.Mk != "" {
			s.pane = h.Al.Mk
		}
		if l, ok := lineOf(h.Al.Lines, s, had); ok {
			b.Level, b.At = l.Level, l.At
		} else if s.at == 0 {
			continue
		}
		if b.Level != "none" {
			b.Lives, b.Seat = true, h.seatID(seatName(s.agent, s.sid))
			out = append(out, b)
		}
	}
	slices.SortStableFunc(out, func(a, b Bell) int { return cmp.Or(cmp.Compare(b.At, a.At), cmp.Compare(b.Spoke, a.Spoke)) })
	// Of those that nobody picked no fourth can ring, and a host may have a hundred: every state carries this list.
	for n := maxSeats; n < len(out); n++ {
		if out[n].At == 0 {
			out = out[:n]
		}
	}
	var gone []Bell
	for k, l := range h.Al.Lines {
		if had[k] || l.Level == "none" {
			continue
		}
		if l.Sid != "-" {
			l.Marker = "-" // its pane may be another's by now
		}
		gone = append(gone, l)
	}
	slices.SortStableFunc(gone, func(a, b Bell) int { return cmp.Compare(b.At, a.At) })
	out = append(out, gone...)
	return out[:min(len(out), maxBells)]
}

// lineOf is the line of session s, as alertRun finds it for the session whose hook this is: each hook has to see the same
// order, also where no line moves with its session (session-alerts is a link, or too large). had marks those that are of no
// session else.
func lineOf(ls []Bell, s seat, had []bool) (Bell, bool) {
	own, next, last, served := -1, -1, -1, servedApp(s.agent)
	for k, l := range ls {
		switch {
		case l.Agent != s.agent:
		case l.Sid != "-" && recName(l.Sid) == recName(s.sid):
			own, had[k] = k, true
		case l.Marker == "-" || l.Marker != s.pane:
		case l.Sid == "-":
			if last, had[k] = k, true; next < 0 || l.At >= ls[next].At {
				next = k
			}
		case !served: // of the conversation that the pane had before
			last = k
		}
	}
	switch {
	case own >= 0:
		l := ls[own]
		if !served && next >= 0 && l.Marker != s.pane && laterPick(ls[next].At, next, l.At, own) {
			l.Level, l.At = ls[next].Level, ls[next].At // set where it runs now
		}
		return l, true
	case last >= 0:
		had[last] = true
		return ls[last], true
	}
	return Bell{}, false
}

// laterPick tells whether what was picked at a, in line i, stands over what was picked at b in line j: the later one, and
// of two at once the one written last (if/session-alerts-file#places).
func laterPick(a int64, i int, b int64, j int) bool { return a > b || a == b && i > j }

// seated are those of bells that this host tells the relays of: no fourth one here can have a seat.
func seated(bs []Bell) []Bell {
	n := 0
	for n < min(len(bs), maxSeats) && bs[n].Lives {
		n++
	}
	return bs[:n]
}

// Bells are they for simpleterm-hook state.
func Bells() []string {
	h := New("notify", "")
	if h == nil {
		return nil
	}
	h.alertLevel(false, false, false)
	return bellTexts(h.bells())
}

// bellTexts are they as the app reads them: <agent> <sid> <level> <when it was picked, 0> <when a person last spoke to it,
// 0> <its number for the relays, ->, and the marker where there is one: the app may know a pane and not its session yet.
func bellTexts(bs []Bell) (w []string) {
	for _, b := range bs {
		s := strings.Join([]string{b.Agent, b.Sid, b.Level, itoa(b.At), itoa(b.Spoke), cmp.Or(b.Seat, "-")}, " ")
		if b.Marker != "" && b.Marker != "-" {
			s += " " + b.Marker
		}
		w = append(w, s)
	}
	return w
}

// --- what the relays hear

// salt is this host's own random number: every number of a session, and that of the host, is made with it, so that they
// are always the same and say nothing. "" where it cannot be kept: then the relays hear of no seats, and what this host
// lets ring does.
func (h *Hook) salt() string {
	f := filepath.Join(h.StDir, "seat-salt")
	for try := range 6 {
		switch s := sys.Line(f, 1); {
		case wire.IsHex(s, 32):
			return s
		case sys.Claim(f, wire.RandHex(16)+"\n"):
		case !sys.IsFile(f):
			return ""
		case try < 4:
			time.Sleep(20 * time.Millisecond) // another run writes it just now
		default:
			_ = sys.Replace(f, wire.RandHex(16)+"\n", 0o600) // not one of ours
		}
	}
	return ""
}

func (h *Hook) seatID(name string) string {
	s := h.salt()
	if s == "" {
		return ""
	}
	return wire.Sha256(s + "\n" + name)[:16]
}

// whose are the number of this session, the one by which the relays and the app know it, and when its bell was turned last
// (if/event-v2#fields): a phone that keeps a session silent rings again where another device turned it on since, also while
// its app is closed.
func (h *Hook) whose(a []wire.Param) []wire.Param {
	if !wire.IsID(h.Al.Sid) {
		return a
	}
	if a = at(a, "seat", h.seatID(seatName(h.App, h.Al.Sid))); h.Al.At > 0 {
		a = at(a, "chosen", itoa(h.Al.At))
	}
	return a
}

// hostID is this host's number: another one on each machine that has the same salt, where they share a home or one was
// copied from the other. Else the word of one would stand for both.
func (h *Hook) hostID() string { return h.seatID("host\n" + sys.Machine()) }

// seats are the sessions of this host as the relays hear of them (if/relay-seats#said), nil where nothing can be said.
func (h *Hook) seats() *relay.Seats {
	host := h.hostID()
	if host == "" {
		return nil
	}
	// Not before the last prompt it knows of, where the clock was set back since: each keeps the second it was spoken to
	// (if/relay-seats#said).
	now := clock()
	if last := time.Unix(h.lastSpoken(), 0); last.After(now) {
		now = last
	}
	c := *h // (sends side by side ask)
	c.alertLevel(false, false, false)
	out := &relay.Seats{Host: host, At: now.UnixMilli(), Seats: []relay.Seat{}}
	for _, b := range seated(c.bells()) {
		out.Seats = append(out.Seats, relay.Seat{ID: b.Seat, Chosen: b.At, Ago: max(now.Unix()-b.Spoke, 0)})
	}
	return out
}

// clock is the time now, also in a child that began long ago (h.Now is when its hook did).
func clock() time.Time {
	if n := testInt("NOW", 0); n > 0 {
		return time.Unix(n, 0)
	}
	return time.Now()
}

// seatsOf is what goes with event e, nil for one that no level holds back either (holdRelays): those ring by themselves.
// Whose it is goes with it also where that one is not among them: it lost its seat, or its bell was turned off, since it
// asked, and the relay has to say no-seat.
func (h *Hook) seatsOf(e *Event) *relay.Seats {
	if noLevel(e.Ev) || h.App == "script" || !wire.IsID(h.Al.Sid) {
		return nil
	}
	s := h.seats()
	if s != nil {
		s.Seat = h.seatID(seatName(h.App, h.Al.Sid))
	}
	return s
}

// heardFile is what relay url took last (seatsKey).
func (h *Hook) heardFile(url string) string { return h.run("seats." + wire.Key(url)) }

// seatsKey is what of a list makes it another one: who is in it, when each was picked, and of one that nobody picked when it
// was spoken to last. The order over all hosts goes by that.
func seatsKey(s *relay.Seats) string {
	k := s.Host
	for _, x := range s.Seats {
		k += " " + x.ID + ":" + itoa(x.Chosen)
		if x.Chosen == 0 {
			k += ":" + itoa(s.At/1000-x.Ago)
		}
	}
	return k
}

// tookSeats are the links that relay is done with, sorted: those for which it counts what went with a call, and those that it
// does not know or that were cut: telling it again would change nothing for them. None where it had no room for the only
// ones that it serves: it has not heard the list.
func tookSeats(r relay.Reply) (ids []string) {
	served, later := false, false
	for id, v := range r.Links {
		switch {
		case r.Code != 200 || v == "":
		case v == "limited":
			later = true
		default:
			ids = append(ids, id)
			served = served || v != "revoked" && v != "unauthorized"
		}
	}
	if later && !served {
		return nil
	}
	slices.Sort(ids)
	return ids
}

// heard writes down that relay url took s for the links ids: the list, and every link that it knows this host by. It counts
// a host by all of them (if/relay-seats#order), so a new one is told of although the list is the same.
func (h *Hook) heard(url string, ids []string, s *relay.Seats) {
	if s == nil || len(ids) == 0 {
		return
	}
	f := h.heardFile(url)
	was := strings.Fields(sys.Line(f, 2))
	all := append(slices.Clone(was), ids...)
	slices.Sort(all)
	all = slices.Compact(all)
	if n := len(all) - maxHeard; n > 0 {
		all = slices.Clone(ids) // links long gone
	}
	if sys.Line(f, 1) != seatsKey(s) || !slices.Equal(all, was) {
		_ = sys.Write(f, seatsKey(s)+"\n"+strings.Join(all, " ")+"\n")
	}
}

// maxHeard is how many links of a relay are kept as told: a phone that installs the app anew is another one each time.
const maxHeard = 64

// seatsDue are the relays, each with its links, that heard otherwise last than what may ring here now, s
// (if/relay-seats#told). One that was told of nothing and has nothing to hear is left alone.
func (h *Hook) seatsDue() (s *relay.Seats, due [][]*links.Link) {
	all := relay.By(h.relayLinks(), func(l *links.Link) *links.Link { return l })
	if len(all) == 0 {
		return nil, nil
	}
	if s = h.seats(); s == nil {
		return nil, nil
	}
	for _, same := range all {
		f := h.heardFile(same[0].URL)
		was, ids := sys.Line(f, 1), strings.Fields(sys.Line(f, 2))
		isNew := slices.ContainsFunc(same, func(l *links.Link) bool { return !slices.Contains(ids, l.ID) })
		if (was != seatsKey(s) || isNew) && (was != "" || len(s.Seats) > 0) {
			due = append(due, same)
		}
	}
	return s, due
}

// seatsLater has the child tell them, where one is due.
func (h *Hook) seatsLater() {
	if _, due := h.seatsDue(); len(due) > 0 {
		h.later(Job{Kind: "seats"})
	}
}

func (h *Hook) tellSeats() {
	// One at a time: what another child just told is not due any more. An agent that exits waits for no other.
	wait := 10 * time.Second
	if h.leaving() {
		wait = 0
	}
	if unlock, err := sys.Lock(h.run("tell.lock"), wait); err == nil {
		defer unlock()
	}
	s, due := h.seatsDue()
	var wg sync.WaitGroup
	for _, same := range due {
		wg.Go(func() {
			r := relay.Tell(context.Background(), s, same, h.inTime(4*time.Second))
			h.log("seats n="+strconv.Itoa(len(s.Seats)), "link="+same[0].Short(), "http="+code3(r.Code))
			for _, l := range same {
				h.saidOf(l, r)
			}
			h.heard(same[0].URL, tookSeats(r), s)
		})
	}
	wg.Wait()
}

// TellSeats has a child of simpleterm-hook alerts set and state do that, and say what earlier hooks still owe: nobody else
// comes by on a host that started again until an agent runs there. onlyWrote: it said that the user wrote to one, as a prompt
// in a terminal does (seatsSoon).
func TellSeats(onlyWrote bool) {
	if h := New("notify", ""); h != nil {
		h.refreshLinks()
		if onlyWrote {
			h.seatsSoon()
		} else {
			h.seatsLater()
		}
		h.carryOn()
		h.flush()
	}
}

// maxLive is how many sessions state names at most, those spoken to last.
const maxLive = 64

// Live are the sessions known to live here, for simpleterm-hook state: the app shows also those begun
// in no tab or pane that it reads. <agent> <sid> <waiting, running, idle or -, and +<seconds it has been so>
// where that is known> <terminal, ssh or -> [worker ]<marker or ->, and nothing that was said in them. One that ended is not among them (living).
func Live() []string {
	h := New("notify", "")
	if h == nil {
		return nil
	}
	h.alertLevel(false, false, false)
	return h.live()
}

func (h *Hook) live() (w []string) {
	asks := h.asking()
	for _, s := range h.living() {
		if len(w) < maxLive {
			w = append(w, strings.Join([]string{s.agent, s.sid, h.doing(s, asks), s.began, placed(s.worker, s.marker)}, " "))
		}
	}
	return w
}

// doing is what session s does now, "-" where nothing tells. The last word stands: what its agent says for sure goes before a
// request that no hook ended, and that before its turn. Of the turn the hooks tell the beginning and the end (heardDoing), and
// the agent's own record what they did not hear: that one was stopped, or began by itself (a /goal of Codex).
func (h *Hook) doing(s seat, asks map[string]int64) string {
	name, a := byApp(s.agent)
	if a == nil {
		return "-"
	}
	st, since := a.doing(h, s.sid, s.pid)
	if st == "" || st == turnGoes {
		goes, began := st == turnGoes, since
		heard, at := h.heardDoing(s.sid)
		if asked := asks[name+"."+sidKey(s.sid)]; asked > 0 {
			st, since = "waiting", asked
		} else if goes && (heard == "idle" && began >= at || heard == "" && a.keepsTurns()) {
			st, since = "running", began
		} else {
			st, since = heard, at
		}
	}
	if st != "" && since > 0 {
		st += "+" + itoa(max(h.Now-since, 0))
	}
	return cmp.Or(st, "-")
}

// asking are the sessions that a request stands in, their own or a sub-agent's, and since when the first of
// them does (run/aw...).
func (h *Hook) asking() map[string]int64 {
	asks := map[string]int64{}
	put := func(key string, at int64) {
		if was := asks[key]; was == 0 || at < was {
			asks[key] = at
		}
	}
	es, _ := os.ReadDir(h.runDir())
	for _, e := range es {
		// aw.<agent>.<session>.<who>.<rid>
		if p := strings.Split(e.Name(), "."); len(p) == 5 && p[0] == "aw" && wire.IsHex(p[4], 16) {
			st, err := e.Info()
			if err != nil {
				continue
			}
			put(p[1]+"."+p[2], st.ModTime().Unix())
			if rec, err := sys.Head(h.run(e.Name()), 65536); err == nil {
				if s, ok := subOf(h.run(e.Name()), rec); ok {
					put(p[1]+"."+s.key, st.ModTime().Unix())
				}
			}
		}
	}
	return asks
}

// seat is what this host keeps of a session, in two files that no two events write from what they
// read: run/live.<its agent's process>, by every hook event (seen, that process, whose it is, where it
// began and its marker, after "worker" where it is one), and run/spoke.<session>, by a prompt alone (at, sign). A process has one file, and the
// conversation it was heard with last (/clear, a new one) is in it, whatever the clock says. A session
// with no process of its own has one for itself, with the process that serves it, as -<number>, or 0.
type seat struct {
	seen, at           int64
	pid                int  // 0: it has no process of its own
	server             int  // then the one that serves it with others, 0 where that is not known
	isOld              bool // no process is known, and the system was started again since it was heard
	sign               tabid.Sign
	agent, sid, marker string
	began              string // terminal, ssh, or - for a tab of the app, a multiplexer and what is not known
	worker             bool   // it answers to the session that started it (Hook.Worker)
	pane               string // as marker, which of two sessions in one pane only the one heard last keeps; this the last of each agent (lineOf)
}

// worker is the role of a session that answers to the one that started it (subordinate), as the app is told it.
const worker = "worker"

// placed is where a session runs, by its marker, and before it that it is a worker.
func placed(isWorker bool, marker string) string {
	if isWorker {
		return worker + " " + marker
	}
	return marker
}

func seatName(agent, sid string) string { return agent + "." + recName(sid) }

func liveName(agent, sid string, pid int) string {
	if pid > 0 {
		return "live." + agent + ".+" + strconv.Itoa(pid)
	}
	return "live." + seatName(agent, sid)
}

// order is where it stands among the others, the latest first.
func (s seat) order() int64 {
	if s.sign == tabid.Untold {
		return s.at - untoldBefore
	}
	return s.at
}

// living are the sessions known to live, the one spoken to last first. The session whose hook this is
// does. Another one does while its agent's process runs that agent; one with no process of its own,
// within an hour of its last hook event, or a day where the user picked it (by h.Al.Lines), unless something
// tells that it is over (gone): Antigravity CLI never tells a session's end, OpenCode only that one was deleted,
// Codex not when the terminal of one with a process of its own was closed; its shared server does, a minute after the
// last screen went (thread_unload_delay_secs; measured with 0.180.0).
func (h *Hook) living() (out []seat) {
	own := seatName(h.App, h.Al.Sid)
	fs, _ := filepath.Glob(h.run("live.*"))
	var all []seat
	for _, f := range fs {
		w := strings.Fields(sys.Line(f, 1))
		if len(w) < 6 || !isAgentName(w[2]) || !wire.IsID(w[3]) {
			continue
		}
		seen, _ := sys.Uint(w[0])
		s := seat{seen: seen, agent: w[2], sid: w[3], began: w[4]}
		s.marker, s.worker = strings.CutPrefix(strings.Join(w[5:], " "), worker+" ")
		if n, isServer := strings.CutPrefix(w[1], "-"); isServer {
			v, _ := sys.Uint(n)
			s.server = int(v)
		} else {
			v, _ := sys.Uint(n)
			s.pid = int(v)
		}
		name := seatName(s.agent, s.sid)
		s.isOld = s.pid == 0 && s.server == 0 && beforeBoot(f)
		s.at, s.sign = h.spoken(name)
		all = append(all, s)
	}
	// Another conversation of its process may have written over what it told a moment ago.
	if wire.IsID(h.Al.Sid) && h.Ev != evEnd &&
		!slices.ContainsFunc(all, func(s seat) bool { return seatName(s.agent, s.sid) == own }) {
		s := seat{seen: h.Now, agent: h.App, sid: h.Al.Sid, began: "-", worker: h.Worker, marker: cmp.Or(h.Al.Mk, "-")}
		s.at, s.sign = h.spoken(own)
		all = append(all, s)
	}
	slices.SortFunc(all, func(a, b seat) int { return cmp.Compare(b.seen, a.seen) })
	had, pane, last := map[string]bool{}, map[string]bool{}, map[string]string{}
	for _, s := range all {
		name := seatName(s.agent, s.sid)
		if last[s.marker] == "" {
			last[s.marker] = s.agent // heard there last, whether it lives or not
		}
		if s.pane = s.marker; pane[s.agent+"\t"+s.pane] {
			s.pane = "-"
		}
		switch {
		case had[name]: // it went on in another process
			continue
		case name == own:
		case h.gone(s, last[s.marker]):
			continue
		}
		had[name] = true
		pane[s.agent+"\t"+s.pane] = true
		if pane[s.marker] {
			s.marker = "-" // another session is in that pane now
		}
		pane[s.marker] = true
		out = append(out, s)
	}
	slices.SortStableFunc(out, func(a, b seat) int { return cmp.Compare(b.order(), a.order()) })
	return out
}

// gone tells whether session s, another one than this hook's, is over, or too long quiet to be known to live. last is the
// agent that was heard last in its pane.
func (h *Hook) gone(s seat, last string) bool {
	if s.pid > 0 {
		return !agentRuns(h, s.agent, s.pid)
	}
	if s.server > 0 && !agentRuns(h, s.agent, s.server) {
		return true
	}
	// (One of its own agent may be another tab of the same screen: OpenCode.)
	return s.isOld || s.marker != "-" && last != s.agent || max(h.Now-s.seen, s.seen-h.Now) >= h.quietFor(s)
}

// beforeBoot tells whether file f was written before this system started. Only for what no process tells: on Linux the start
// moves when a machine that slept (a virtual one, WSL) sets its clock.
func beforeBoot(f string) bool {
	age, ok := sys.Age(f)
	return ok && time.Now().Add(-age).Before(booted().Add(-5*time.Second))
}

// quietFor is for how many seconds after its last hook event session s, which has no process of its own, is known to live.
func (h *Hook) quietFor(s seat) int64 {
	if l, ok := lineOf(h.Al.Lines, s, make([]bool, len(h.Al.Lines))); ok && l.Level != "none" {
		return pickedFor
	}
	return heardFor
}

// agentRuns tells whether process pid runs that agent, and not another program that got its number;
// agentProcess is the process of this session's agent, 0 where nothing tells it and where it serves
// many sessions. agentServer is that one then. (Variables for the tests.)
var agentRuns = func(h *Hook, agent string, pid int) bool {
	name, _ := byApp(agent)
	return name != "" && alive(pid) && h.look().Runs(name, pid)
}

var agentProcess = func(h *Hook) int {
	if h.agent().served() || h.tab().Many {
		return 0
	}
	return h.look().Agent()
}

var agentServer = func(h *Hook) int {
	if p := h.look().Server(); p > 0 && agentRuns(h, h.App, p) {
		return p
	}
	return 0
}

// spoken is when a person last spoke to the session, 0 for never.
func (h *Hook) spoken(name string) (at int64, sign tabid.Sign) {
	w := strings.Fields(sys.Line(h.run("spoke."+name), 1))
	if len(w) != 2 {
		return 0, 0
	}
	at, _ = sys.Uint(w[0])
	n, _ := sys.Uint(w[1])
	return at, tabid.Sign(n)
}

// spokenTo is for a prompt that began a turn of this session: it takes a place left over, unless an
// agent or a script gave it (tabid.Began) or it is a sub-agent's. A session marked as another's
// worker (subordinate) takes none. atMost: what the agent itself says of who gave it.
func (h *Hook) spokenTo(atMost tabid.Sign) {
	h.common()
	if !wire.IsID(h.Al.Sid) || h.SubID != "" || h.AgentID != "" || (h.PromptBy != "" && h.PromptBy != "user") || subordinate() {
		return
	}
	_, sign := h.began()
	if sign == tabid.Untold {
		sign = h.tab().FrontNow()
	}
	if sign = min(sign, atMost); sign == tabid.Nobody {
		return
	}
	h.spoke(seatName(h.App, h.Al.Sid), sign)
	h.seatsSoon()
}

// seatsSoon has the child tell the relays of a person's prompt, or of a session that goes on. The person waits for this
// hook: whether it changes anything the child looks (tellSoon).
func (h *Hook) seatsSoon() {
	if len(h.relayLinks()) > 0 {
		h.jobs = slices.DeleteFunc(h.jobs, func(j Job) bool { return j.Kind == "seats" && len(j.A) > 0 })
		h.later(Job{Kind: "seats", A: []string{"soon"}})
	}
}

// tellSoon waits a moment first. Where somebody wrote again meanwhile the child of that prompt tells it: a queue of
// prompts that is emptied is one call, with the last word.
func (h *Hook) tellSoon() {
	was := h.lastSpoken()
	time.Sleep(testSeconds("SEATS_WAIT", 3))
	if h.lastSpoken() == was {
		h.tellSeats()
	}
}

// lastSpoken is when a person last spoke to any session here: another number after each prompt (spoke).
func (h *Hook) lastSpoken() (last int64) {
	fs, _ := filepath.Glob(h.run("spoke.*"))
	for _, f := range fs {
		at, _ := h.spoken(strings.TrimPrefix(filepath.Base(f), "spoke."))
		last = max(last, at)
	}
	return last
}

// spoke writes down that a session was spoken to now, after every other one, also while the clock is behind what it was.
func (h *Hook) spoke(name string, sign tabid.Sign) {
	now, was := seat{at: max(h.Now, h.lastSpoken()+1), sign: sign}, seat{}
	// One of which nothing is told does not take away what a person's before it gives.
	if was.at, was.sign = h.spoken(name); was.at == 0 || now.order() >= was.order() {
		_ = sys.Write(h.run("spoke."+name), itoa(now.at)+" "+itoa(int64(now.sign))+"\n")
	}
}

// Wrote is for what the user wrote to sessions in the app: its chat sends by ways that no hook can tell from a script's
// (tmux send-keys to a pane nobody has in front). One that is not known by its id is the one that lives at the marker.
func Wrote(to []AlertSet) {
	h := New("notify", "")
	if h == nil {
		return
	}
	living := h.living()
	for _, s := range to {
		if s.Sid == "-" {
			k := slices.IndexFunc(living, func(l seat) bool { return l.agent == s.Agent && l.marker == s.Marker })
			if k < 0 {
				continue
			}
			s.Sid = living[k].sid
		}
		h.spoke(seatName(s.Agent, s.Sid), tabid.Person)
	}
}

// placeSeen is for every hook event of a session but its end, a sub-agent's too: it lives. anew: it
// begins or goes on, maybe in another process.
func (h *Hook) placeSeen(anew bool) {
	_, id := h.session()
	if !wire.IsID(id) {
		return
	}
	name := seatName(h.App, id)
	pid := agentProcess(h)
	f := h.run(liveName(h.App, id, pid))
	w := strings.Fields(sys.Line(f, 1))
	isKnown, quiet := len(w) > 3 && w[3] == id && (w[1] != "0" || !beforeBoot(f)), int64(0)
	if isKnown {
		seen, _ := sys.Uint(w[0])
		if quiet = h.Now - seen; !anew && quiet >= 0 && quiet < 30 {
			return
		}
	}
	if origin(h).Headless {
		return // no conversation
	}
	// It goes on after it was over, or counted so: with its pick, or what a person wrote to it, it takes its place again.
	num := strconv.Itoa(pid)
	if pid == 0 {
		num = strconv.Itoa(-agentServer(h))
	}
	if h.starts() || !isKnown || w[1] != num || pid == 0 && quiet >= heardFor {
		h.seatsSoon()
	}
	at, _ := h.began()
	_ = sys.Write(f, strings.Join([]string{itoa(h.Now), num, h.App, id, cmp.Or(at, "-"), placed(h.Worker, h.alertMarker())}, " ")+"\n")
	// (turnCleanup goes by its time.)
	now := time.Now()
	_ = os.Chtimes(h.run("spoke."+name), now, now)
}

// placeLeft is for its end. Not when it goes on already here (its end can come late), or another
// conversation does. Its line and when it was spoken to stay for a resume.
func (h *Hook) placeLeft() {
	h.common()
	if !wire.IsID(h.Al.Sid) {
		return
	}
	f := h.run(liveName(h.App, h.Al.Sid, agentProcess(h)))
	st, err := sys.Stat(f)
	if w := strings.Fields(sys.Line(f, 1)); err != nil || st.ModTime().After(h.T0) || len(w) > 3 && w[3] != h.Al.Sid {
		return
	}
	_ = sys.Remove(f)
}
