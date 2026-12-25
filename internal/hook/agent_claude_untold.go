package hook

import (
	"errors"
	"io/fs"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/AhMunGa/simpleterm-agent-hooks/internal/jsonx"
	"github.com/AhMunGa/simpleterm-agent-hooks/internal/sys"
)

// Claude Code asks at three places that no PermissionRequest tells of [measured 2.1.358], where nobody away from the
// terminal would hear of it: the approval of a call that auto mode could not check; the card under a call that the sandbox or
// auto mode stopped, which comes once the turn is over; and a menu that auto mode opens itself. A Notification tells of each,
// about six seconds after. The session file says what stands and that it is gone; which call it is about, the transcript.

// standing is what of it stands, "": nothing that a person must answer. A card is no wait of the session: takesClicks
// is there for as long as it is.
func (s claudeStatus) standing() string {
	switch {
	case !s.mine:
	case s.clicks:
		return "card"
	case s.waiting:
		return s.waitingFor + " " + s.wat
	}
	return ""
}

// claudeStands is what stands at this session now, and its process; "" where a request that was told stands there.
func (h *Hook) claudeStands() (what string, pid int) {
	pid, _ = agentPid()
	if s, ok := h.claudeStatus(pid); ok && h.AgentID == "" && !h.waitsNow() {
		what = s.standing()
	}
	return what, pid
}

// asksLater: a card stands (the notice of it comes seconds after the turn's end).
func (claude) asksLater(h *Hook, pid int) bool {
	s, ok := h.claudeStatus(pid)
	return ok && s.standing() == "card"
}

// untold asks for the window or the card that stands: with its call where that is certain, else with the words of the notice.
func (h *Hook) untold() {
	what, pid := h.claudeStands()
	if what != "card" && !strings.HasPrefix(what, "permission prompt ") {
		return
	}
	// One that the app answered a moment ago has no request any more, and its window is about to go.
	time.Sleep(testSeconds("UNTOLD_LOOK", 0.3))
	if again, _ := h.claudeStands(); again != what {
		return
	}
	kind := "claude_seen"
	if what == "card" {
		kind = "claude_card"
	}
	h.addFacts(h.claudeCall(what == "card"))
	h.MsgF = h.Last
	h.ask(byForm, kind)
	h.keepAlert(h.Rid, "n")
	h.goesWith(what, pid)
	h.alert("question")
}

// goesWith ends the request of this event once what stands for it is gone.
func (h *Hook) goesWith(what string, pid int) {
	h.later(Job{Kind: "stands", A: []string{h.Rid, what}, N: int64(pid)})
}

func (h *Hook) standsYet(j *Job) {
	f, pid, start, misses := h.waitFile(j.A[0]), int(j.N), time.Now(), 0
	kept := func() bool { return sys.IsFile(f) }
	for sys.Sleep(pace(start), 15*time.Second, kept) {
		out := "terminal"
		// One that was killed leaves its session file as it was [measured 2.1.358].
		if !alive(pid) {
			out = "gone"
		} else if s, ok := h.claudeStatus(pid); ok && s.standing() == j.A[1] {
			misses = 0
			continue
		} else if misses++; misses < 2 {
			continue
		}
		h.refreshLinks()
		h.over(byForm, []string{f}, out)
		return
	}
}

// claudeCalls are the tool calls that a record of Claude Code has.
type claudeCalls struct {
	all   map[string][]jsonx.Line // by their id, as the facts of a request
	open  []string                // those with no result yet
	kept  [][]jsonx.Line          // those that the sandbox kept from something or auto mode stopped, each once; nil for one that is not known
	hosts []string                // the addresses among that
	since string                  // the time from which what was stopped counts
}

var reHost = regexp.MustCompile(`^[A-Za-z0-9.:*\[\]_-]{1,250}$`)

// line reads one line. What the sandbox did, and that auto mode stopped the call, are fields of their own beside the call's
// result, whether the command failed for it or not; the text of the result, which a command writes, is not read [measured 2.1.358].
func (c *claudeCalls) line(l string) {
	if !strings.Contains(l, "\"tool_use\"") && !strings.Contains(l, "\"tool_result\"") {
		return
	}
	ls := jsonx.Facts(l)
	m := jsonx.Map(ls)
	var done []string
	for k := 0; ; k++ {
		p := "message.content." + strconv.Itoa(k) + "."
		t := m[p+"type"]
		if t.P == "" {
			break
		}
		switch t.V {
		case "tool_use":
			id := m[p+"id"].V
			c.open = append(c.open, id)
			c.all[id] = []jsonx.Line{{P: "tool_name", T: 's', V: m[p+"name"].V}}
			for _, x := range ls {
				if r, ok := strings.CutPrefix(x.P, p+"input"); ok {
					c.all[id] = append(c.all[id], jsonx.Line{P: "tool_input" + r, T: x.T, V: x.V})
				}
			}
		case "tool_result":
			id := m[p+"tool_use_id"].V
			done = append(done, id)
			c.open = slices.DeleteFunc(c.open, func(o string) bool { return o == id })
		}
	}
	if m["sandboxViolations.0.kind"].P == "" && m["toolDenialKind"].V != "automode-blocked" || m["timestamp"].V < c.since {
		return
	}
	var call []jsonx.Line
	if len(done) == 1 {
		call = c.all[done[0]]
	}
	if !slices.ContainsFunc(c.kept, func(o []jsonx.Line) bool { return slices.Equal(o, call) }) {
		c.kept = append(c.kept, call)
	}
	for k := 0; ; k++ {
		p := "sandboxViolations." + strconv.Itoa(k) + "."
		kind, host, port := m[p+"kind"], m[p+"host"].V, m[p+"port"].V
		if kind.P == "" {
			return
		}
		if _, ok := sys.Uint(port); ok {
			port = ":" + port
		} else {
			port = ""
		}
		if kind.V == "network" && reHost.MatchString(host) && !slices.Contains(c.hosts, host+port) {
			c.hosts = append(c.hosts, host+port)
		}
	}
}

// claudeCall is the call that the window or the card is about, as the records have it, nil unless it can be no other: for a
// window the only one of the turn, which the notice names, that has no result; for a card the only one since the user's last
// word that was stopped; and none like it in a sub-agent, whose window the notice does not tell from the session's own
// [measured 2.1.358]. For a card, with the addresses.
func (h *Hook) claudeCall(card bool) (call []jsonx.Line) {
	f := inputFile(h.TPath)
	s, cut, _ := sys.Tail(f, recordMax)
	turn, c, begun := "", claudeCalls{all: map[string][]jsonx.Line{}}, !cut
	sys.Lines(s, func(l string) {
		if strings.Contains(l, "\"isSidechain\":true") {
			return
		}
		if strings.Contains(l, "\"promptId\"") {
			g := jsonx.GetMap(l, "promptId", "timestamp", "turnOrigin")
			if g["promptId"] != "" && g["promptId"] != turn {
				turn, c.open = g["promptId"], nil
			}
			// The card of a turn may stand still in one that a report woke: what was stopped counts from the user's own word on.
			if g["turnOrigin"] == "human" {
				c, begun = claudeCalls{all: map[string][]jsonx.Line{}, since: g["timestamp"]}, true
			}
		}
		c.line(l)
	})
	if turn == "" || turn != h.Tid {
		return nil
	}
	subs, sure := claudeSubs(f, c.since, card)
	sure = sure && begun && len(subs.open) == 0 && len(subs.kept) == 0
	if !card {
		if sure && len(c.open) == 1 {
			call = c.all[c.open[0]]
		}
		return call
	}
	if sure && len(c.kept) == 1 {
		call = c.kept[0]
	}
	hosts := c.hosts
	for _, a := range subs.hosts {
		if !slices.Contains(hosts, a) {
			hosts = append(hosts, a)
		}
	}
	for k, a := range hosts[:min(len(hosts), 8)] {
		call = append(call[:len(call):len(call)], jsonx.Line{P: "blocked." + strconv.Itoa(k), T: 's', V: a})
	}
	return call
}

// claudeSubs are the calls of the sub-agents of the session with that record; what was stopped, since then. false: there are
// more than are read, or one could not be.
func claudeSubs(record, since string, card bool) (c claudeCalls, all bool) {
	c, all = claudeCalls{all: map[string][]jsonx.Line{}, since: since}, true
	n, from := 0, time.Now().Add(-24*time.Hour)
	if t, err := time.Parse(time.RFC3339Nano, since); err == nil && card {
		from = t // (a window may be of a call that waits from before)
	}
	err := filepath.WalkDir(filepath.Join(strings.TrimSuffix(record, ".jsonl"), "subagents"), func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() || !strings.HasPrefix(d.Name(), "agent-") || !strings.HasSuffix(d.Name(), ".jsonl") {
			return nil
		}
		if st, err := d.Info(); err != nil || st.ModTime().Before(from) {
			return err
		}
		if n++; n > 64 {
			all = false
			return filepath.SkipAll
		}
		s, cut, err := sys.Tail(p, 1<<20)
		sys.Lines(s, c.line)
		all = all && !(cut && card) // (a call with no result yet is near the end)
		return err
	})
	return c, all && (err == nil || errors.Is(err, fs.ErrNotExist))
}
