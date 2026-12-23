package hook

import (
	"cmp"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/AhMunGa/simpleterm-agent-hooks/internal/links"
	"github.com/AhMunGa/simpleterm-agent-hooks/internal/sys"
	"github.com/AhMunGa/simpleterm-agent-hooks/internal/tabid"
	"github.com/AhMunGa/simpleterm-agent-hooks/internal/wire"
)

// Which sessions of this host may alert (if/session-alerts-hook#places). Three of the user's
// account do, one of them its end too: the app chooses them, writes a line for each on its host
// and, in the places line, how many of this host may alert in all. What its lines leave of that goes
// to the sessions that a person spoke to last here (spokenTo). Every other session is silent.
//
// One rule says what counts against a session that asks: a place is taken only by a session known to
// live (living), chosen by the app or not. In doubt it is not counted, and the one that asks alerts:
// more than three for a while are too many, an approval that nobody hears of is lost.

// maxPlaces is how many sessions alert where no app has said how many; maxBells, how many the app is told
// of: the lines of sessions long gone stay for a month (#continuity).
const maxPlaces, maxBells = 3, 64

// untoldBefore is by how much a prompt that nothing says a person gave counts as an earlier one: the
// hooks of Codex's shared server and of OpenCode 2.x's service are never told. heardFor is how long
// after its last hook event a session with no process of its own is known to live.
const untoldBefore, heardFor = 3600, 3600

// level is the level this session alerts at, on every device. A test build (-tags hooktest) takes
// SIMPLETERM_HOOK_TEST_RELAY_LEVEL for a session without a line, also in a run without
// SIMPLETERM_HOOK_TEST=1: tests/run_tests.py runs every case at all, so that its relay sees every
// event, but the cases of the levels themselves. A released program never reads it
// (t_release_build).
func (h *Hook) level() string {
	if h.Al.Found != "-" {
		return h.Al.Found
	}
	if v := os.Getenv("SIMPLETERM_HOOK_TEST_RELAY_LEVEL"); sys.Testing && links.IsLevel(v) {
		return v
	}
	for _, b := range h.bells() {
		if b.Agent == h.App && b.Sid != "-" && recName(b.Sid) == recName(h.Al.Sid) {
			return b.Level
		}
	}
	return "none"
}

// bells are the sessions of this host that alert now, each with its level: those the app chose, with
// whether they hold a place, and those in the places left over.
func (h *Hook) bells() (out []Chosen) {
	left := h.Al.Places
	if left < 0 {
		left = maxPlaces
	}
	seats := h.living()
	lined := map[string]bool{}
	for _, l := range h.Al.Lines {
		k := slices.IndexFunc(seats, func(s seat) bool {
			return s.agent == l.Agent && (l.Sid == "-" && s.marker == l.Marker || recName(s.sid) == recName(l.Sid))
		})
		if k >= 0 {
			// (Two lines can name one: by its id, and by the pane it runs in now.)
			name := seatName(seats[k].agent, seats[k].sid)
			l.Holds, l.Marker = l.Level != "none" && !lined[name], seats[k].marker
			lined[name] = true
		} else if l.Sid != "-" {
			l.Marker = "-" // its pane may be another's by now
		}
		if l.Holds {
			left--
		}
		if l.Level != "none" {
			out = append(out, l)
		}
	}
	for _, s := range seats {
		if left > 0 && s.at > 0 && !lined[seatName(s.agent, s.sid)] {
			out = append(out, Chosen{Agent: s.agent, Sid: s.sid, Marker: s.marker, Level: "needs-reply", By: "free", ByAt: s.at, Holds: true})
			left--
		}
	}
	// Those that hold a place, then the ones chosen last.
	slices.SortStableFunc(out, func(a, b Chosen) int {
		switch {
		case a.Holds && b.Holds:
			return 0
		case a.Holds != b.Holds:
			return map[bool]int{true: -1, false: 1}[a.Holds]
		}
		return cmp.Compare(b.ByAt, a.ByAt)
	})
	return out[:min(len(out), maxBells)]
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

// bellTexts are they as the app reads them: <agent> <sid> <level> <why> <when> <1: it holds a place>, and
// the marker where there is one: the app may know a pane and not its session yet.
func bellTexts(bs []Chosen) (w []string) {
	for _, b := range bs {
		s := strings.Join([]string{b.Agent, b.Sid, b.Level, b.By, itoa(b.ByAt), map[bool]string{true: "1", false: "0"}[b.Holds]}, " ")
		if b.Marker != "" && b.Marker != "-" {
			s += " " + b.Marker
		}
		w = append(w, s)
	}
	return w
}

// maxLive is how many sessions state names at most, those spoken to last.
const maxLive = 64

// Live are the sessions known to live here, for simpleterm-hook state: the app shows also those begun
// in no tab or pane that it reads. <agent> <sid> <waiting, running, idle or -, and +<seconds it has been so>
// where that is known> <terminal, ssh or -> <marker or ->, and nothing that was said in them. One that ended is not among them (living).
func Live() []string {
	h := New("notify", "")
	if h == nil {
		return nil
	}
	return h.live()
}

func (h *Hook) live() (w []string) {
	asks := h.asking()
	for _, s := range h.living() {
		if len(w) < maxLive {
			w = append(w, strings.Join([]string{s.agent, s.sid, h.doing(s, asks), s.began, s.marker}, " "))
		}
	}
	return w
}

// doing is what session s does now, "-" where nothing tells more than its record. What its agent says goes
// before a request that no hook ended.
func (h *Hook) doing(s seat, asks map[string]int64) string {
	for name, app := range apps {
		if a := agents[name]; a != nil && app == s.agent {
			st, since := a.doing(h, s.sid, s.pid)
			if at := asks[name+"."+sidKey(s.sid)]; st == "" && at > 0 {
				st, since = "waiting", at
			}
			if st != "" && since > 0 {
				st += "+" + itoa(max(h.Now-since, 0))
			}
			return cmp.Or(st, "-")
		}
	}
	return "-"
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
// began and its marker), and run/spoke.<session>, by a prompt alone (at, sign). A process has one file, and the
// conversation it was heard with last (/clear, a new one) is in it, whatever the clock says. A session
// with no process of its own has one for itself, with 0.
type seat struct {
	seen, at           int64
	pid                int
	sign               tabid.Sign
	agent, sid, marker string
	began              string // terminal, ssh, or - for a tab of the app, a multiplexer and what is not known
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
// within an hour of its last hook event. OpenCode and Antigravity CLI never tell a session's end, Codex
// not when its terminal was closed.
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
		pid, _ := sys.Uint(w[1])
		s := seat{seen: seen, pid: int(pid), agent: w[2], sid: w[3], began: w[4], marker: strings.Join(w[5:], " ")}
		name := seatName(s.agent, s.sid)
		s.at, s.sign = h.spoken(name)
		all = append(all, s)
	}
	// Another conversation of its process may have written over what it told a moment ago.
	if wire.IsID(h.Al.Sid) && h.Event != "SessionEnd" && h.Event != "sessionEnd" &&
		!slices.ContainsFunc(all, func(s seat) bool { return seatName(s.agent, s.sid) == own }) {
		s := seat{seen: h.Now, agent: h.App, sid: h.Al.Sid, began: "-", marker: cmp.Or(h.Al.Mk, "-")}
		s.at, s.sign = h.spoken(own)
		all = append(all, s)
	}
	slices.SortFunc(all, func(a, b seat) int { return cmp.Compare(b.seen, a.seen) })
	had, pane := map[string]bool{}, map[string]bool{}
	for _, s := range all {
		name := seatName(s.agent, s.sid)
		switch {
		case had[name]: // it went on in another process
			continue
		case name == own:
		case s.pid == 0 && max(h.Now-s.seen, s.seen-h.Now) >= heardFor:
			continue
		case s.pid > 0 && !agentRuns(h, s.agent, s.pid):
			continue
		}
		had[name] = true
		if pane[s.marker] {
			s.marker = "-" // another session is in that pane now
		}
		pane[s.marker] = true
		out = append(out, s)
	}
	slices.SortStableFunc(out, func(a, b seat) int { return cmp.Compare(b.order(), a.order()) })
	return out
}

// agentRuns tells whether process pid runs that agent, and not another program that got its number;
// agentProcess is the process of this session's agent, 0 where nothing tells it and where it serves
// many sessions. (Variables for the tests.)
var agentRuns = func(h *Hook, agent string, pid int) bool {
	for name, app := range apps {
		if app == agent && alive(pid) && h.look().Runs(name, pid) {
			return true
		}
	}
	return false
}

var agentProcess = func(h *Hook) int {
	if h.Agent == "opencode" || h.tab().Many {
		return 0
	}
	return h.look().Agent()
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
	// After every prompt there was, also while the clock is behind what it was.
	now := seat{at: h.Now, sign: sign}
	fs, _ := filepath.Glob(h.run("spoke.*"))
	for _, f := range fs {
		at, _ := h.spoken(strings.TrimPrefix(filepath.Base(f), "spoke."))
		now.at = max(now.at, at+1)
	}
	name := seatName(h.App, h.Al.Sid)
	was := seat{}
	// One of which nothing is told does not take away what a person's before it gives.
	if was.at, was.sign = h.spoken(name); was.at == 0 || now.order() >= was.order() {
		_ = sys.Write(h.run("spoke."+name), itoa(now.at)+" "+itoa(int64(now.sign))+"\n")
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
	if w := strings.Fields(sys.Line(f, 1)); len(w) > 3 && w[3] == id && !anew {
		if seen, _ := sys.Uint(w[0]); h.Now >= seen && h.Now-seen < 30 {
			return
		}
	}
	if origin(h).Headless {
		return // no conversation
	}
	at, _ := h.began()
	_ = sys.Write(f, strings.Join([]string{itoa(h.Now), strconv.Itoa(pid), h.App, id, cmp.Or(at, "-"), h.alertMarker()}, " ")+"\n")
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
