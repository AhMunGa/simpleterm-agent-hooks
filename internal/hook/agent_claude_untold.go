package hook

import (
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

// waitsNow tells whether a request of the session, or of a sub-agent of it, is open.
func (h *Hook) waitsNow() bool {
	key, _ := h.session()
	return h.keptWaits("aw."+h.Agent+"."+h.AwSid+".") || len(h.subWaits(key)) > 0
}

// untold asks for the window or the card that stands.
func (h *Hook) untold() {
	what, pid := h.claudeStands()
	kind := "claude_seen"
	switch {
	case what == "card":
		kind = "claude_card"
	// (With a sub-agent about, it may be of its call: helperAsks tells.)
	case !strings.HasPrefix(what, "permission prompt ") || len(h.subIDs()) > 0:
		return
	}
	h.addFacts(h.claudeCall(kind == "claude_card"))
	h.printState("waiting", "")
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
	f, misses := h.waitFile(j.A[0]), 0
	kept := func() bool { return sys.IsFile(f) }
	for sys.Sleep(time.Second, time.Second, kept) {
		if s, ok := h.claudeStatus(int(j.N)); ok && s.standing() == j.A[1] {
			misses = 0
			continue
		}
		if misses++; misses < 2 {
			continue
		}
		out := "terminal"
		if !alive(int(j.N)) {
			out = "gone"
		}
		h.refreshLinks()
		h.over(byForm, []string{f}, out)
		return
	}
}

var reBlockedHost = regexp.MustCompile(`(?m)^deny network-outbound ([A-Za-z0-9.:*\[\]_-]{1,255})`)

// claudeCall is the call that the window is about, as the transcript has it: the one that has no result yet, when it is the
// only one; for the card the last that failed, with the addresses that the sandbox kept this turn's calls from.
func (h *Hook) claudeCall(card bool) (call []jsonx.Line) {
	s, _, _ := sys.Tail(inputFile(h.TPath), recordMax)
	calls, open, hosts := map[string][]jsonx.Line{}, []string{}, []string{}
	sys.Lines(s, func(l string) {
		if strings.Contains(l, "\"isSidechain\":true") {
			return
		}
		if strings.Contains(l, "\"promptSource\"") {
			calls, open, hosts, call = map[string][]jsonx.Line{}, nil, nil, nil // another turn
		}
		if !strings.Contains(l, "\"tool_use\"") && !strings.Contains(l, "\"tool_result\"") {
			return
		}
		ls := jsonx.Facts(l)
		m := jsonx.Map(ls)
		for k := 0; ; k++ {
			p := "message.content." + strconv.Itoa(k) + "."
			switch t := m[p+"type"]; {
			case t.P == "":
				return
			case t.V == "tool_use":
				id := m[p+"id"].V
				open = append(open, id)
				calls[id] = []jsonx.Line{{P: "tool_name", T: 's', V: m[p+"name"].V}}
				for _, x := range ls {
					if r, ok := strings.CutPrefix(x.P, p+"input"); ok {
						calls[id] = append(calls[id], jsonx.Line{P: "tool_input" + r, T: x.T, V: x.V})
					}
				}
			case t.V == "tool_result":
				id := m[p+"tool_use_id"].V
				open = slices.DeleteFunc(open, func(o string) bool { return o == id })
				if m[p+"is_error"].V != "true" {
					continue
				}
				if card && calls[id] != nil {
					call = calls[id]
				}
				for _, g := range reBlockedHost.FindAllStringSubmatch(jsonx.Decode(m[p+"content"].V+"\\n"+m[p+"content.0.text"].V), -1) {
					if len(hosts) < 8 && !slices.Contains(hosts, g[1]) {
						hosts = append(hosts, g[1])
					}
				}
			}
		}
	})
	if !card {
		if len(open) != 1 {
			return nil
		}
		return calls[open[0]]
	}
	for k, a := range hosts {
		call = append(call[:len(call):len(call)], jsonx.Line{P: "blocked." + strconv.Itoa(k), T: 's', V: a})
	}
	return call
}
