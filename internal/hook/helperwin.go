package hook

import (
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/AhMunGa/simpleterm-agent-hooks/internal/links"
	"github.com/AhMunGa/simpleterm-agent-hooks/internal/sys"
	"github.com/AhMunGa/simpleterm-agent-hooks/internal/wire"
)

// A request of a Claude Code subagent (if/event-v2-turn#sub). Its window opens on the screen of
// its session and waits for the person, as any other does ("from the general-purpose agent"),
// but only once this hook ended: a hook that waited would hide it [measured 2.1.357]. The hook
// also runs for a request that the user's rules or the classifier settle with no window. So it
// answers nothing and ends at once, and a job follows the session file: the request is told when
// the session waits for a permission, to be answered in that window, and ended when it waits no
// more.

// helperAsks follows a subagent's request.
func (h *Hook) helperAsks() {
	pid, _ := agentPid()
	if len(h.Links) == 0 || pid == 0 || sys.Write(h.helperCall(), h.Rid+"\n") != nil {
		return
	}
	// What the processes above this one tell, which the job does not have.
	h.tab()
	h.claudeAgent()
	h.facts()
	h.later(Job{Kind: "helperwin", N: int64(pid)})
}

// helperCall is the file of the call this event is about, one for each call of each subagent.
func (h *Hook) helperCall() string { return h.run("hw." + h.Sid + "." + h.AwWho + "." + h.FP) }

// helperCallOver: the call ran, or its subagent ended: a request of it waits no more.
func (h *Hook) helperCallOver() {
	switch h.Event {
	case "PostToolUse", "PostToolUseFailure":
		_ = os.Remove(h.helperCall())
	case "SubagentStop":
		fs, _ := filepath.Glob(h.run("hw." + h.Sid + "." + h.AwWho + ".*"))
		for _, f := range fs {
			_ = os.Remove(f)
		}
	}
}

// helperWatch tells of the request when its window stands and of its end when it closed. A window
// that stood before is another request's: this one waits behind it ("1 of 2"), or is settled
// without a window in a moment. One that a hook of the session itself saw as its own is none of a
// sub-agent's. Which of two sub-agents a window is of the file does not tell.
func (h *Hook) helperWatch(pid int) {
	h.Follows = os.Getpid()
	f, call := h.helperCall(), h.Rid
	mine := func() bool { return sys.Line(f, 1) == call }
	defer func() {
		if mine() {
			_ = os.Remove(f)
		}
	}()
	want := "permission prompt"
	if h.Tool == "AskUserQuestion" {
		want = "input needed"
	}
	// Closely at first: the app hears of the wait from the terminal too, and must know within a second
	// that a subagent asks.
	soon, every := testSeconds("HW_EVERY", 0.2), testSeconds("HW_EVERY", 0.5)
	first, behind, life := testSeconds("HW_FIRST", 30), testSeconds("HW_BEHIND", 5), testSeconds("PW_LIFE", 3600)
	start := time.Now()
	told := false
	// Since when its session file is lost, and since when it waits no more.
	var lost, over time.Time
	since := func(t *time.Time) time.Duration {
		if t.IsZero() {
			*t = time.Now()
		}
		return time.Since(*t)
	}
	for {
		if time.Since(start) < 5*time.Second {
			time.Sleep(soon)
		} else {
			time.Sleep(every)
		}
		if !mine() {
			return
		}
		s, ok := h.claudeStatus(pid)
		switch {
		case time.Since(start) >= life:
			if told {
				h.endWaits("terminal", false, "")
			}
			return
		case !sys.Alive(pid):
			// Killed: its session file stays as it was.
			if told {
				h.endWaits("gone", false, "")
			}
			return
		case !ok || !s.mine:
			// Claude Code ended, or shows another session now.
			if since(&lost) >= 5*every {
				if told {
					h.endWaits("gone", false, "")
				}
				return
			}
		case s.waiting && (s.waitingFor == want || s.waitingFor == "permission prompt"):
			lost, over = time.Time{}, time.Time{}
			if !told && h.ownWindow(s.wat) {
				start = time.Now()
				continue
			}
			if !told && (s.at >= (h.Start-1)*1000 || time.Since(start) >= behind) {
				told = true
				h.tellWindow("claude_seen", "t")
			}
		case told:
			lost = time.Time{}
			if since(&over) >= every {
				h.endWaits("terminal", false, "")
				return
			}
		case time.Since(start) >= first:
			return
		}
	}
}

// ownWindow tells whether the window that Claude Code recorded at wat is the session's own: a hook
// of it waits, and saw it (claudeWindow). One that began just now has not looked yet.
func (h *Hook) ownWindow(wat string) bool {
	fs, _ := filepath.Glob(h.run("perm." + h.Sid + ".*"))
	for _, f := range fs {
		pid, ok := sys.Uint(f[strings.LastIndexByte(f, '.')+1:])
		if !ok || !sys.Alive(int(pid)) {
			continue
		}
		saw := sys.Line(f, 1)
		if a, _ := sys.Age(f); saw == wat || (saw == "" && a < 3*time.Second) {
			return true
		}
	}
	return false
}

// tellWindow sends the request of a window that is open now, and keeps it as a wait that match
// ends (keepAlert). A question, as every request whose hook waits for no answer: a permission is
// one that takes it (if/event-v2-request).
func (h *Hook) tellWindow(kind, match string) {
	h.Now = time.Now().Unix()
	h.TS, h.Rid = h.Now, wire.RandHex(8)
	// The links as they are now: the app may have connected since the call.
	h.Links = links.List(h.linkDir(), h.runDir())
	h.ask(kind)
	h.flush()
	h.log(kind+" rid="+h.Rid, "open")
	h.keepAlert(h.Rid, match)
	h.deliver(&Job{Ev: h.newEvent("question", h.Rid), Scope: "all", Hold: h.holdRelays("question", h.Rid)})
}
