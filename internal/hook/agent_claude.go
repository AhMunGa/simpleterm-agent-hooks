package hook

import (
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/AhMunGa/simpleterm-agent-hooks/internal/jsonx"
	"github.com/AhMunGa/simpleterm-agent-hooks/internal/sys"
	"github.com/AhMunGa/simpleterm-agent-hooks/internal/wire"
)

// claude: a request of a Claude Code subagent (if/event-v2-turn#sub). Its window opens on the screen of
// its session and waits for the person, as any other does ("from the general-purpose agent"),
// but only once this hook ended: a hook that waited would hide it [measured 2.1.357]. The hook
// also runs for a request that the user's rules or the classifier settle with no window. So it
// answers nothing and ends at once, and a job goes with the call (mayAsk): it is told when the
// session waits for a permission, to be answered in that window.
type claude struct{}

// Every request names who asks.
func (claude) asks(*Hook) []subAsker { return nil }

func (claude) ends(h *Hook) ending {
	if h.titleReply() {
		return ending{}
	}
	return endsUsual(h)
}

func (claude) handed(h *Hook) string {
	if h.Event == "PermissionRequest" {
		return "t"
	}
	return "n"
}

// doing: its session file, one for each process: busy, idle, or waiting for a person, by whom an open menu
// of its own (/model) counts too and nobody is asked [measured 2.1.357].
func (claude) doing(h *Hook, id string, pid int) (string, int64) {
	c := *h
	c.RawSid = id
	s, ok := c.claudeStatus(pid)
	switch {
	case !ok || !s.mine:
		return "", 0
	case s.waitingFor == "permission prompt" || s.waitingFor == "input needed":
		return "waiting", s.at / 1000
	}
	return map[string]string{"busy": "running", "idle": "idle"}[s.status], s.at / 1000
}

func (claude) watch(h *Hook) Watch {
	pid, _ := agentPid()
	return Watch{Pid: pid, At: h.Start}
}

// helperAsks: a subagent's call may ask.
func (h *Hook) helperAsks() {
	w := h.agent().watch(h)
	if len(h.Links) == 0 || w.Pid == 0 {
		return
	}
	h.claudeAgent()
	h.mayAsk("t", w)
}

// window looks at the session file, which says that a window stands and since when, not whose
// it is, and changes nothing as one window comes up in the place of another [measured 2.1.357]. So a
// window that came up after the call asked is its own; one that stood before is another's as long as
// one is known that waits there, the session's own (ownWindow) or another subagent's. The
// subagent's transcript says when the call has its result.
func (claude) window(h *Hook, w *Watch) window {
	done := h.claudeResult(w)
	// Closely at first: the app hears of the wait from the terminal too, and must know within a second
	// that a subagent asks.
	soon, every := testSeconds("HW_EVERY", 0.1), testSeconds("HW_EVERY", 0.3)
	behind := testSeconds("HW_BEHIND", 5)
	key, _ := h.session()
	start := time.Now()
	var free time.Time // since when no other request is known for the window that stands
	return window{first: testSeconds("HW_FIRST", 30), misses: 2, lost: 5, over: done, kind: "claude_seen", match: "t",
		every: func(age time.Duration) time.Duration {
			if age < 5*time.Second {
				return soon
			}
			return every
		},
		look: func(told bool) see {
			s, ok := h.claudeStatus(w.Pid)
			stood := s.at < (w.At-1)*1000
			asks := s.waitingFor == "permission prompt" || (s.waitingFor == "input needed" && h.Tool == "AskUserQuestion")
			switch {
			case !ok || !s.mine:
				// Claude Code ended, or shows another session now.
				return seeLost
			case s.waiting && !asks && !told:
				// A question of the session stands, for as long as it takes; this one may wait behind it.
				free = time.Time{}
				return seeOther
			case !s.waiting || !asks || (told && done()):
				free = time.Time{}
				return seeNone
			case told:
				return seeMine
			case h.ownWindow(s) || (stood && len(h.subWaits(key)) > 0):
				free = time.Time{}
				return seeOther
			case !stood:
				return seeMine
			}
			if free.IsZero() {
				free = time.Now()
			}
			if time.Since(start) >= behind && time.Since(free) >= min(behind, time.Second) {
				return seeMine
			}
			return seeOther
		}}
}

// claudeResult tells when the call that asks has its result, one that was refused too, which no hook
// tells. The request does not name its call: the subagent's transcript has it, with the same input.
// What it finds is kept in w.
func (h *Hook) claudeResult(w *Watch) func() bool {
	done := false
	result := func() bool {
		s, _ := w.grown()
		sys.Lines(s, func(l string) {
			done = done || (w.Asked != "" && strings.Contains(l, "\"tool_result\"") && strings.Contains(l, "\""+w.Asked+"\""))
		})
		return done
	}
	dir, ok := strings.CutSuffix(inputFile(h.TPath), ".jsonl")
	if w.File != "" || !ok || h.SubID == "" {
		return result
	}
	w.File = filepath.Join(dir, "subagents", "agent-"+h.SubID+".jsonl")
	input := func(ls []jsonx.Line, pre string) string {
		var b strings.Builder
		for _, l := range ls {
			if p, ok := strings.CutPrefix(l.P, pre); ok && l.T != 'j' {
				b.WriteString(p + "\t" + string(l.T) + "\t" + l.V + "\n")
			}
		}
		return b.String()
	}
	asks := input(h.facts(), "tool_input.")
	id := ""
	var s string
	s, w.Off = lastOf(w.File)
	sys.Lines(s, func(l string) {
		switch {
		case strings.Contains(l, "\"tool_result\"") && id != "" && strings.Contains(l, id):
			id = ""
		case strings.Contains(l, "\"tool_use\""):
			ls := jsonx.Facts(l)
			m := jsonx.Map(ls)
			for k := 0; ; k++ {
				p := "message.content." + strconv.Itoa(k) + "."
				if m[p+"type"].P == "" {
					break
				}
				if m[p+"type"].V == "tool_use" && m[p+"name"].V == h.Tool && input(ls, p+"input.") == asks {
					id = m[p+"id"].V
				}
			}
		}
	})
	if asks != "" && wire.IsID(id) {
		w.Asked = id
	}
	return result
}

// ownWindow tells whether the window that Claude Code recorded is one of the session itself: a hook of
// it waits, and saw it, or ended while it stood (claudeWindow), until its call or its turn is over
// (ownWindowOver). One that began just now has not looked yet.
func (h *Hook) ownWindow(s claudeStatus) bool {
	if own := strings.Fields(sys.Line(h.run(h.Sid+".ownwin"), 1)); len(own) == 2 {
		// Not seen yet as the hook ended: the one that came up with it.
		at, _ := sys.Uint(own[1])
		if own[0] == s.wat || (own[0] == "0" && s.at >= (at-1)*1000 && s.at <= (at+3)*1000) {
			return true
		}
	}
	fs, _ := filepath.Glob(h.run("perm." + h.Sid + ".*"))
	for _, f := range fs {
		pid, ok := sys.Uint(f[strings.LastIndexByte(f, '.')+1:])
		if !ok || !sys.Alive(int(pid)) {
			continue
		}
		m, _ := sys.Head(f, 1024)
		saw := sys.LineOf(m, 1)
		if a, _ := sys.Age(f); (saw == s.wat && sys.LineOf(m, 2) == "") || (saw == "" && a < 3*time.Second) {
			return true
		}
	}
	return false
}

// ownWindowOver: a window of the session that outlived its hook is over with its call or its turn.
func (h *Hook) ownWindowOver() {
	switch h.Event {
	case "PostToolUse", "PostToolUseFailure", "Stop", "StopFailure", "UserPromptSubmit":
		if h.AgentID == "" {
			_ = sys.Remove(h.run(h.Sid + ".ownwin"))
		}
	}
}
