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

// spokenFor is how long after a prompt a session may take a place left over.
const spokenFor = 24 * time.Hour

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
		lined[seatName(l.Agent, l.Sid)] = true
		if l.Level != "none" && !h.sessOver(l.Agent, l.Sid) {
			out = append(out, l)
			left--
		}
	}
	var all []spoken
	fs, _ := filepath.Glob(h.run("spoke.*"))
	for _, f := range fs {
		name := strings.TrimPrefix(filepath.Base(f), "spoke.")
		if w, ok := h.spokeAt(name); ok && !lined[name] {
			all = append(all, w)
		}
	}
	slices.SortFunc(all, func(a, b spoken) int {
		return cmp.Or(cmp.Compare(b.sign, a.sign), cmp.Compare(b.at, a.at), strings.Compare(a.sid, b.sid))
	})
	for _, s := range all[:min(len(all), max(int(left), 0))] {
		out = append(out, Chosen{Agent: s.agent, Sid: s.sid, Level: "needs-reply", By: "free", ByAt: s.at})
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

// bellTexts are they as the app reads them: <agent> <sid> <level> <why> <when>, and the marker of a
// line whose session is not known yet.
func bellTexts(bs []Chosen) (w []string) {
	for _, b := range bs {
		s := strings.Join([]string{b.Agent, b.Sid, b.Level, b.By, itoa(b.ByAt)}, " ")
		if b.Sid == "-" {
			s += " " + b.Marker
		}
		w = append(w, s)
	}
	return w
}

// spoken is what spoke kept of a session: when, the sign, whose.
type spoken struct {
	at         int64
	sign       tabid.Sign
	agent, sid string
}

// spokeAt reads it, false for nothing within the last day.
func (h *Hook) spokeAt(name string) (s spoken, ok bool) {
	f := strings.Fields(sys.Line(h.run("spoke."+name), 1))
	if len(f) != 4 || !isAgentName(f[2]) || !wire.IsID(f[3]) {
		return s, false
	}
	at, ok := sys.Uint(f[0])
	n, is := sys.Uint(f[1])
	return spoken{at, tabid.Sign(n), f[2], f[3]}, ok && is && h.Now-at <= int64(spokenFor/time.Second)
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
	_ = os.Remove(h.run("over." + seatName(h.App, h.Al.Sid)))
	_, sign := h.began()
	if sign == tabid.Untold {
		sign = h.tab().FrontNow()
	}
	if sign == tabid.Nobody {
		return
	}
	name := seatName(h.App, h.Al.Sid)
	// Somebody was at it today: one prompt of which nothing is told changes nothing of that.
	if was, ok := h.spokeAt(name); ok && was.sign > sign {
		sign = was.sign
	}
	_ = sys.Write(h.run("spoke."+name), itoa(h.Now)+" "+itoa(int64(sign))+" "+h.App+" "+h.Al.Sid+"\n")
}

// placeLeft gives up the session's place as it ends: its line stays for a resume, and counts no more.
func (h *Hook) placeLeft() {
	h.common()
	if !wire.IsID(h.Al.Sid) {
		return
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
