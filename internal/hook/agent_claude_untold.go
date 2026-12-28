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

// asksAfter: the sandbox or auto mode stopped a call since the user's last word, the session's or a sub-agent's: its card
// comes up as the last Stop hook has ended.
func (claude) asksAfter(h *Hook) bool {
	t := h.claudeTurn()
	if len(t.kept) > 0 {
		return true
	}
	subs, _ := t.subs(true)
	return len(subs.kept) > 0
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
	call, id := h.claudeCall(what == "card")
	h.addFacts(call)
	h.MsgF = h.Last
	h.ask(byForm, kind)
	match := "n"
	if id != "" {
		match = "c " + id
	}
	h.keepAlert(h.Rid, match)
	h.goesWith(what, pid, id)
	h.alert("question")
}

// goesWith ends the request of this event once what stands for it is gone, or the call it carries has its result: another
// window may come up in the place of its own, and the session file says the same of both.
func (h *Hook) goesWith(what string, pid int, call string) {
	h.later(Job{Kind: "stands", A: []string{h.Rid, what, call, h.TPath}, N: int64(pid)})
}

func (h *Hook) standsYet(j *Job) {
	f, pid, start, misses := h.waitFile(j.A[0]), int(j.N), time.Now(), 0
	kept := func() bool { return sys.IsFile(f) }
	record, call, size, c := inputFile(j.A[3]), j.A[2], int64(0), newCalls()
	through := func() bool {
		n := sys.Size(record)
		if call == "" || n <= size {
			return false
		}
		size = n
		s, _, _ := sys.Tail(record, recordMax)
		sys.Lines(s, c.line)
		return c.ended[call]
	}
	for sys.Sleep(pace(start), 15*time.Second, kept) {
		out := "terminal"
		// One that was killed leaves its session file as it was [measured 2.1.358].
		if !alive(pid) {
			out = "gone"
		} else if through() {
			// (allowed and over, or turned down)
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
	ended map[string]bool         // those with one
	kept  [][]jsonx.Line          // those that the sandbox kept from something or auto mode stopped, each once; nil for one that is not known
	hosts []string                // the addresses among that
}

func newCalls() claudeCalls {
	return claudeCalls{all: map[string][]jsonx.Line{}, ended: map[string]bool{}}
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
			if in := jsonx.RawSpan(l, p+"input"); in != "" {
				c.all[id] = append(c.all[id], jsonx.Line{P: "tool_input", T: 'j', V: jsonx.Esc(in)}) // (an MCP tool's arguments)
			}
			for _, x := range ls {
				if r, ok := strings.CutPrefix(x.P, p+"input."); ok {
					c.all[id] = append(c.all[id], jsonx.Line{P: "tool_input." + r, T: x.T, V: x.V})
				}
			}
		case "tool_result":
			id := m[p+"tool_use_id"].V
			done, c.ended[id] = append(done, id), true
			c.open = slices.DeleteFunc(c.open, func(o string) bool { return o == id })
		}
	}
	if m["sandboxViolations.0.kind"].P == "" && m["toolDenialKind"].V != "automode-blocked" {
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

// claudeTurn is what the session's record has since the user's last word.
type claudeTurn struct {
	claudeCalls
	file        string
	id          string // the newest prompt's
	since, last string // when that word came, and the newest line
	prompts     map[string]bool
	begun       bool // it is read from its beginning
}

func (h *Hook) claudeTurn() claudeTurn {
	t := claudeTurn{claudeCalls: newCalls(), file: inputFile(h.TPath), prompts: map[string]bool{}}
	s, cut, _ := sys.Tail(t.file, recordMax)
	t.begun = !cut
	sys.Lines(s, func(l string) {
		if strings.Contains(l, "\"isSidechain\"") && jsonx.GetMap(l, "isSidechain")["isSidechain"] == "true" {
			return
		}
		if strings.Contains(l, "\"promptId\"") {
			g := jsonx.GetMap(l, "promptId", "timestamp", "turnOrigin")
			t.last = max(t.last, g["timestamp"])
			if g["promptId"] != "" && g["promptId"] != t.id {
				t.id, t.open = g["promptId"], nil
			}
			// The card of a turn may stand still in one that a report woke: what was stopped counts from the user's own word on.
			if g["turnOrigin"] == "human" {
				t.since, t.prompts, t.claudeCalls, t.begun = g["timestamp"], map[string]bool{}, newCalls(), true
			}
			t.prompts[t.id] = true
		}
		t.line(l)
	})
	return t
}

// subs are the calls of its sub-agents (claudeSubs).
func (t *claudeTurn) subs(card bool) (claudeCalls, bool) {
	return claudeSubs(t.file, card, func(p string) bool { return claudeSubOver(p, t.prompts, t.since, t.last) })
}

// claudeCall is the call that the window or the card is about, as the records have it, nil unless it can be no other: for a
// window the only one of the turn, which the notice names, that has no result; for a card the only one since the user's last
// word that was stopped; and none like it in a sub-agent, whose window the notice does not tell from the session's own
// [measured 2.1.358]. For a card, with the addresses.
// The call's id only for a window: a card's call is over.
func (h *Hook) claudeCall(card bool) (call []jsonx.Line, id string) {
	t := h.claudeTurn()
	if t.id == "" || t.id != h.Tid {
		return nil, ""
	}
	subs, sure := t.subs(card)
	sure = sure && t.begun && len(subs.open) == 0 && len(subs.kept) == 0
	if !card {
		if sure && len(t.open) == 1 {
			return t.all[t.open[0]], t.open[0]
		}
		return nil, ""
	}
	if sure && len(t.kept) == 1 {
		call = t.kept[0]
	}
	hosts := t.hosts
	for _, a := range subs.hosts {
		if !slices.Contains(hosts, a) {
			hosts = append(hosts, a)
		}
	}
	for k, a := range hosts[:min(len(hosts), 8)] {
		call = append(call[:len(call):len(call)], jsonx.Line{P: "blocked." + strconv.Itoa(k), T: 's', V: a})
	}
	return call, ""
}

// claudeSubOver tells whether the story of the sub-agent with record p was over before the user's last word, since: it has finished
// (Claude Code writes that beside its record), it was started under none of the prompts from there on, whose number is on its
// lines at any depth, and it has said nothing since [measured 2.1.358]. Or it said nothing for a day before last, the session's
// newest line: one that was killed never finishes. The times are one program's own, in all of the records: a file's time is
// not asked, which may be coarse, or another machine's.
func claudeSubOver(p string, prompts map[string]bool, since, last string) bool {
	s, cut, _ := sys.Tail(p, 65536)
	if _, rest, ok := strings.Cut(s, "\n"); cut && ok {
		s = rest
	}
	known, now, said := false, false, ""
	sys.Lines(s, func(l string) {
		g := jsonx.GetMap(l, "promptId", "timestamp")
		known, now = known || g["promptId"] != "", now || prompts[g["promptId"]]
		said = max(said, g["timestamp"])
	})
	if said == "" || said >= since {
		return false
	}
	a, err1 := time.Parse(time.RFC3339Nano, said)
	b, err2 := time.Parse(time.RFC3339Nano, last)
	if err1 == nil && err2 == nil && b.Sub(a) > 24*time.Hour {
		return true
	}
	meta, _ := sys.Head(strings.TrimSuffix(p, ".jsonl")+".meta.json", 65536)
	return known && !now && jsonx.GetMap(meta, "finished")["finished"] == "true"
}

// claudeSubs are the calls of the sub-agents of the session with that record, but for those that are over. false: there are
// more than are read, or one could not be.
func claudeSubs(record string, card bool, over func(p string) bool) (c claudeCalls, all bool) {
	c, all = newCalls(), true
	n := 0
	err := filepath.WalkDir(filepath.Join(strings.TrimSuffix(record, ".jsonl"), "subagents"), func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || !strings.HasPrefix(d.Name(), "agent-") || !strings.HasSuffix(d.Name(), ".jsonl") || over(p) {
			return err
		}
		if n++; n > 64 {
			all = false
			return filepath.SkipAll
		}
		s, cut, err := sys.Tail(p, recordMax)
		sys.Lines(s, c.line)
		all = all && !(cut && card) // (a call with no result yet is near the end)
		return err
	})
	return c, all && (err == nil || errors.Is(err, fs.ErrNotExist))
}
