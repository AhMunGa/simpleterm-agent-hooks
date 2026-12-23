package hook

import (
	"os"
	"regexp"
	"strings"
	"time"

	"github.com/AhMunGa/simpleterm-agent-hooks/internal/jsonx"
	"github.com/AhMunGa/simpleterm-agent-hooks/internal/sys"
	"github.com/AhMunGa/simpleterm-agent-hooks/internal/tabid"
)

// Antigravity CLI's own approval window (if/hook-events#agy-window). Its PreToolUse runs for
// every call, before it is known whether agy asks, and no hook tells that it does. In a
// multiplexer that tells of its pane the hook looks: a window that opens within seconds of a call
// is that call's, told as a question a phone can only show, and ended when the window closed.
// A call agy allows by itself sends nothing. agy runs its calls one after the other, and writes
// the result of one before the next one's hook: run/<conversation>.aq names the call that may ask
// now, and the next call, the next model call and the turn's end take it away. A sub-agent's
// conversation has its own: its session goes on and ends its turn beside it. The screen is
// only tested; it is never stored, logged or sent.

// agyCall follows a call that agy may ask about.
func (h *Hook) agyCall() {
	// With no pane to read there is no look at other processes either.
	if len(h.Links) == 0 || !tabid.InPane() {
		return
	}
	// The tab is found by the processes above this one, which the child does not have.
	if look, _, _ := h.agyLook(); look == nil {
		return
	}
	if sys.Write(h.run(h.AwSid+".aq"), h.Rid+"\n") != nil {
		return
	}
	h.facts()
	h.later(Job{Kind: "agywin"})
}

// agyCallOver: another call, another model call or the turn's end: the call before waits no more.
func (h *Hook) agyCallOver() { _ = os.Remove(h.run(h.AwSid + ".aq")) }

// agy counts what waits for the user in its last line, whatever the width: "⚑ 1 needs you"
// (measured on 1.6.1 and 1.6.2).
var reAgyNeeds = regexp.MustCompile("⚑ [0-9]+ needs? you")

// agySeen is what a look at agy told: whether it waits for the user (ok is false where nothing can
// be told), and whether a sub-agent of it asks, with what then. A sub-agent's window is a strip
// above the input, "self: <role> needs approval for Bash", the command, "ctrl+k approve · alt+j
// manage" (1.6.3, measured); the last line is the same for both.
type agySeen struct {
	open, sub, ok bool
	what          string // without its blanks, "": not shown
}

// agyScreen reads a screen by its last two lines (a window quoted in the conversation above does
// not count).
func agyScreen(s string) (a agySeen) {
	var last [2]string
	strip, in := "", false
	for _, l := range strings.Split(s, "\n") {
		if l = strings.Trim(l, " \t\r│┃╭╮╰╯─━"); l == "" {
			continue
		}
		last[0], last[1] = last[1], l
		switch {
		case strings.Contains(l, " needs approval for "):
			strip, in, a.sub = "", true, false
		case in && strings.HasPrefix(l, "ctrl+k approve"):
			in, a.sub, a.what = false, true, strip
		case in:
			strip += noBlanks(l)
		}
	}
	a.open, a.ok = reAgyNeeds.MatchString(last[0]+" "+last[1]), last[1] != ""
	return a
}

func noBlanks(s string) string { return strings.Join(strings.Fields(s), "") }

// agyMine tells whether the window a look found is this call's: the session's own shows no strip,
// and a sub-agent's shows its command there.
func (h *Hook) agyMine(a agySeen) bool {
	if a.sub != (h.SubID != "") {
		return false
	}
	cmd := []rune(noBlanks(jsonx.Map(h.facts())["toolCall.args.CommandLine"].V))
	return a.what == "" || strings.Contains(a.what, string(cmd[:min(len(cmd), 24)]))
}

// agyLook is the command that looks at the hook's own pane, how often it may run, and how its
// output is read: the pane's screen, or where that cannot be trusted (Zellij) what agy told of
// itself there ("Approve subagent action" for a sub-agent's window).
func (h *Hook) agyLook() (look []string, every time.Duration, read func(string) agySeen) {
	t := h.tab()
	if look, every = t.ScreenCmd(); look != nil {
		return look, every, agyScreen
	}
	look, every = t.ToldCmd()
	return look, every, func(out string) agySeen {
		open, msg, ok := t.Blocked(out, "antigravity")
		return agySeen{open: open, ok: ok, sub: strings.Contains(strings.ToLower(msg), "subagent")}
	}
}

// agyWatch looks at the hook's own pane every second (tmux) or 2 from a call on. It ends
// without a send when no window opened within 10 s or the call is over (the hook that said so
// ended what was told). A pane that cannot be read 3 times in a row is gone, and so is its agent.
func (h *Hook) agyWatch() {
	f, call := h.run(h.AwSid+".aq"), h.Rid
	mine := func() bool { return sys.Line(f, 1) == call }
	defer func() {
		if mine() {
			_ = os.Remove(f)
		}
	}()
	look, every, read := h.agyLook()
	if look == nil || (h.tab().Mux == "tmux" && tabid.TmuxCaptureRisk() != "") {
		return
	}
	wait, limit := testSeconds("PW_EVERY", every.Seconds()), testSeconds("PW_READ", 5)
	first, life := testSeconds("PW_FIRST", 10), testSeconds("PW_LIFE", 3600)
	h.Follows = os.Getpid()
	start := time.Now()
	from := start // when its own window may have come up
	told, miss, fail := false, 0, 0
	for {
		time.Sleep(wait)
		if !mine() || (!told && time.Since(from) >= first) {
			return
		}
		if time.Since(start) >= life {
			if told {
				h.endWaits("terminal", false, "")
			}
			return
		}
		s, err := sys.Output(limit, look[0], look[1:]...)
		// Answered while the pane was read: the window seen may be another call's.
		if !mine() {
			return
		}
		a := read(s)
		open := a.open && h.agyMine(a)
		if a.open && !open {
			// Another's stands: this call's comes up after it.
			from = time.Now()
		}
		switch {
		case err != nil || !a.ok:
			if fail++; fail >= 3 {
				if told {
					h.endWaits("gone", false, "")
				}
				return
			}
		case open:
			miss, fail = 0, 0
			if !told {
				told = true
				h.tellWindow("agy_seen", "n")
			}
		default:
			fail = 0
			if miss++; told && miss >= 2 {
				h.endWaits("terminal", false, "")
				return
			}
		}
	}
}
