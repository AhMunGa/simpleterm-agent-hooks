package hook

import (
	"cmp"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/AhMunGa/simpleterm-agent-hooks/internal/links"
	"github.com/AhMunGa/simpleterm-agent-hooks/internal/sys"
	"github.com/AhMunGa/simpleterm-agent-hooks/internal/tabid"
	"github.com/AhMunGa/simpleterm-agent-hooks/internal/wire"
)

// Which sessions of this host may alert (if/session-alerts-hook#places). Three of the user's
// account do, one of them its end too: the app chooses them, writes a line for each on its host
// and, in the places line, how many of this host may alert in all. What its lines leave of that, a
// session whose line ended too, goes to the sessions that a person spoke to last here (spokenTo).
// Every other session is silent. This is the one place that says so.

// maxPlaces is how many sessions alert where no app has said how many.
const maxPlaces = 3

// spokenFor is how long a session that was spoken to may take a place left over after its last hook
// event: a job may work through a weekend and ask then.
const spokenFor = 24 * time.Hour

// untoldBefore is by how much a prompt that nothing says a person gave counts as an earlier one. The
// hooks of Codex's shared server and of OpenCode 2.x's service are never told: they come after a
// person's of the same hour, not after every person's of the day.
const untoldBefore = time.Hour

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

// bells are the sessions of this host that alert now, each with its level: those with a line that
// have not ended, and those in the places left over.
func (h *Hook) bells() (out []Chosen) {
	left := h.Al.Places
	if left < 0 {
		left = maxPlaces
	}
	lined := map[string]bool{}
	for _, l := range h.Al.Lines {
		if l.Sid == "-" {
			lined[l.Agent+" "+l.Marker] = true
		} else {
			lined[seatName(l.Agent, l.Sid)] = true
		}
		if l.Level != "none" && !h.sessOver(l.Agent, l.Sid) {
			out = append(out, l)
			left--
		}
	}
	var all []spoken
	fs, _ := filepath.Glob(h.run("spoke.*"))
	for _, f := range fs {
		name := strings.TrimPrefix(filepath.Base(f), "spoke.")
		if w, ok := h.spokeAt(name); ok && !lined[name] && !lined[w.agent+" "+w.marker] {
			all = append(all, w)
		}
	}
	slices.SortFunc(all, func(a, b spoken) int {
		return cmp.Or(cmp.Compare(b.order(), a.order()), strings.Compare(a.sid, b.sid))
	})
	for _, s := range all[:min(len(all), max(int(left), 0))] {
		out = append(out, Chosen{Agent: s.agent, Sid: s.sid, Marker: s.marker, Level: "needs-reply", By: "free", ByAt: s.at})
	}
	return out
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

// bellTexts are they as the app reads them: <agent> <sid> <level> <why> <when>, and the marker where
// there is one: the app may know a pane and not its session yet.
func bellTexts(bs []Chosen) (w []string) {
	for _, b := range bs {
		s := strings.Join([]string{b.Agent, b.Sid, b.Level, b.By, itoa(b.ByAt)}, " ")
		if b.Marker != "" && b.Marker != "-" {
			s += " " + b.Marker
		}
		w = append(w, s)
	}
	return w
}

// spoken is what run/spoke.<session> keeps of a session: when it was spoken to, the sign, whose it
// is, its agent's process (0: none that is its own) and its marker. The file's own time is that of
// the session's last hook event (placeSeen).
type spoken struct {
	at         int64
	sign       tabid.Sign
	agent, sid string
	pid        int
	marker     string
}

// order is where it stands among the others, the latest first.
func (s spoken) order() int64 {
	if s.sign == tabid.Untold {
		return s.at - int64(untoldBefore/time.Second)
	}
	return s.at
}

// readSpoken reads it, however old.
func (h *Hook) readSpoken(name string) (s spoken, ok bool) {
	f := strings.Fields(sys.Line(h.run("spoke."+name), 1))
	if len(f) < 6 || !isAgentName(f[2]) || !wire.IsID(f[3]) {
		return s, false
	}
	at, ok1 := sys.Uint(f[0])
	n, ok2 := sys.Uint(f[1])
	pid, ok3 := sys.Uint(f[4])
	if at > h.Now+60 {
		at = 0 // the clock was ahead then: nobody knows when, and it keeps no other from a place
	}
	return spoken{at, tabid.Sign(n), f[2], f[3], int(pid), strings.Join(f[5:], " ")}, ok1 && ok2 && ok3
}

// spokeAt reads it where it counts: the session told something within the last day, and its agent,
// where it has a process of its own, lives. OpenCode and Antigravity CLI never tell a session's end,
// Codex not when its terminal was closed.
func (h *Hook) spokeAt(name string) (s spoken, ok bool) {
	age, is := sys.Age(h.run("spoke." + name))
	if s, ok = h.readSpoken(name); !ok || !is || age > spokenFor {
		return s, false
	}
	return s, s.pid == 0 || alive(s.pid) && !time.Now().Add(-age).Before(booted().Add(-5*time.Second))
}

func (h *Hook) keepSpoken(name string, s spoken) {
	_ = sys.Write(h.run("spoke."+name), strings.Join([]string{itoa(s.at), itoa(int64(s.sign)), s.agent, s.sid, itoa(int64(s.pid)), s.marker}, " ")+"\n")
}

// ownPid is the process of the session's agent; 0 where it serves many sessions, and in a test that
// plays the processes.
func (h *Hook) ownPid() int {
	if h.Agent == "opencode" || h.tab().Daemon || sys.TestEnv("PROC") != "" {
		return 0
	}
	pid, _ := agentPid()
	return pid
}

func seatName(agent, sid string) string { return agent + "." + recName(sid) }

// spokenTo is for a prompt that began a turn of this session: it takes a place left over, unless an
// agent or a script gave it (tabid.Began) or it is a sub-agent's. A session marked as another's
// worker (subordinate) takes none. A session where nothing says who gave the prompt comes after
// those where something does.
func (h *Hook) spokenTo() {
	h.common()
	if !wire.IsID(h.Al.Sid) || h.SubID != "" || h.AgentID != "" || (h.PromptBy != "" && h.PromptBy != "user") || subordinate() {
		return
	}
	name := seatName(h.App, h.Al.Sid)
	// It goes on, whether its start told so or not.
	_ = os.Remove(h.run("over." + name))
	_, sign := h.began()
	if sign == tabid.Untold {
		sign = h.tab().FrontNow()
	}
	if sign == tabid.Nobody {
		return
	}
	// Somebody was at it today: one prompt of which nothing is told changes nothing of that.
	if was, ok := h.spokeAt(name); ok && was.sign > sign {
		sign = was.sign
	}
	h.keepSpoken(name, spoken{h.Now, sign, h.App, h.Al.Sid, h.ownPid(), h.alertMarker()})
}

// placeSeen is for every hook event of a session, a sub-agent's too: it goes on.
func (h *Hook) placeSeen() {
	_, id := h.session()
	if !wire.IsID(id) {
		return
	}
	f := h.run("spoke." + seatName(h.App, id))
	if a, ok := sys.Age(f); ok && (a > 30*time.Second || a < 0) {
		now := time.Now()
		_ = os.Chtimes(f, now, now)
	}
}

// placeBack is for a session that begins or goes on: it has not ended any more, and what it was
// spoken to before counts again, with the process it has now.
func (h *Hook) placeBack() {
	_, id := h.session()
	if !wire.IsID(id) {
		return
	}
	name := seatName(h.App, id)
	_ = os.Remove(h.run("over." + name))
	if s, ok := h.readSpoken(name); ok {
		s.pid, s.marker = h.ownPid(), h.alertMarker()
		h.keepSpoken(name, s)
	}
}

// placeLeft gives up the session's place as it ends: its line stays for a resume, and counts no more.
// Not when it goes on already (sessEnd).
func (h *Hook) placeLeft() {
	h.common()
	if !wire.IsID(h.Al.Sid) {
		return
	}
	since := []string{h.run("spoke." + seatName(h.App, h.Al.Sid))}
	if f := h.sessFile(); f != "" {
		since = append(since, f+".beat")
	}
	for _, f := range since {
		if st, err := sys.Stat(f); err == nil && st.ModTime().After(h.T0) {
			return
		}
	}
	_ = os.Remove(h.run("spoke." + seatName(h.App, h.Al.Sid)))
	_ = sys.Write(h.run("over."+seatName(h.App, h.Al.Sid)), itoa(h.Now)+"\n")
}

// sessOver tells whether a session ended: its record says so, or what placeLeft kept where there
// is no record (outside a SimpleTerm session).
func (h *Hook) sessOver(agent, sid string) bool {
	return wire.IsID(sid) && (sys.IsFile(filepath.Join(h.StDir, "sessions", agent, recName(sid)+".ended")) ||
		sys.IsFile(h.run("over."+seatName(agent, sid))))
}
