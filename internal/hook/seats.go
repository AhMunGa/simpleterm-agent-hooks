package hook

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/AhMunGa/simpleterm-agent-hooks/internal/links"
	"github.com/AhMunGa/simpleterm-agent-hooks/internal/sys"
	"github.com/AhMunGa/simpleterm-agent-hooks/internal/wire"
)

// Which sessions of this host may alert (if/session-alerts-hook#places). Three of the user's
// account do, one of them its end too: the app chooses them, writes a line for each on its host
// and, in the places line, how many of this host may alert in all. What its lines leave of that, a
// session whose line ended too, goes to the sessions that were spoken to last here. Every other
// session is silent. This is the one place that says so.

// maxPlaces is how many sessions alert where no app has said how many.
const maxPlaces = 3

// spokenFor is how long after the user spoke to a session it may take a place left over.
const spokenFor = 24 * time.Hour

// level is the level this session alerts at, on every device: that of its line, needs-reply in a
// place left over, else none. A test build (-tags hooktest) takes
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
	if h.inPlace() {
		return "needs-reply"
	}
	return "none"
}

// inPlace tells whether this session, which has no line, has a place left over.
func (h *Hook) inPlace() bool {
	left := h.Al.Places
	if left < 0 {
		left = maxPlaces
	}
	lined := map[string]bool{}
	for _, l := range h.Al.Lines {
		name := seatName(l.Agent, l.Sid)
		lined[name] = true
		if l.Level != "none" && !h.sessOver(l.Agent, l.Sid) {
			left--
		}
	}
	me := seatName(h.App, h.Al.Sid)
	if left <= 0 || h.Al.Sid == "" {
		return false
	}
	type spoken struct {
		name string
		at   int64
	}
	var all []spoken
	fs, _ := filepath.Glob(h.run("spoke.*"))
	for _, f := range fs {
		name := strings.TrimPrefix(filepath.Base(f), "spoke.")
		at, ok := sys.Uint(sys.Line(f, 1))
		if !ok || lined[name] || h.Now-at > int64(spokenFor/time.Second) {
			continue
		}
		all = append(all, spoken{name, at})
	}
	slices.SortFunc(all, func(a, b spoken) int {
		if a.at != b.at {
			return int(b.at - a.at)
		}
		return strings.Compare(a.name, b.name)
	})
	k := slices.IndexFunc(all, func(s spoken) bool { return s.name == me })
	return k >= 0 && int64(k) < int64(left)
}

func seatName(agent, sid string) string { return agent + "." + recName(sid) }

// spokenTo notes that the user gave this session a prompt. Not a sub-agent's, nor one that came
// into a pane nobody looks at: another agent's, to its worker (tabid.Typed).
func (h *Hook) spokenTo() {
	h.common()
	if !wire.IsID(h.Al.Sid) || h.SubID != "" || h.AgentID != "" {
		return
	}
	_ = os.Remove(h.run("over." + seatName(h.App, h.Al.Sid)))
	if h.tab().Typed(time.Now().Unix()) {
		_ = sys.Write(h.run("spoke."+seatName(h.App, h.Al.Sid)), itoa(h.Now)+"\n")
	}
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
