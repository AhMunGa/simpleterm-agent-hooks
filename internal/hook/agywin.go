package hook

import (
	"os"
	"regexp"
	"strings"
	"time"

	"github.com/AhMunGa/simpleterm-agent-hooks/internal/links"
	"github.com/AhMunGa/simpleterm-agent-hooks/internal/sys"
	"github.com/AhMunGa/simpleterm-agent-hooks/internal/tabid"
	"github.com/AhMunGa/simpleterm-agent-hooks/internal/wire"
)

// Antigravity CLI's own approval window (if/hook-events#agy-window). Its PreToolUse runs for
// every call, before it is known whether agy asks, and no hook tells that it does. In a
// multiplexer that reads its pane the hook looks: a window that opens within seconds of a call
// is that call's, told as a question a phone can only show, and ended when the window closed.
// A call agy allows by itself sends nothing. agy runs its calls one after the other, and writes
// the result of one before the next one's hook: run/<session>.aq names the call that may ask
// now, and the next call, the next model call and the turn's end take it away. The screen is
// only tested; it is never stored, logged or sent.

// agyCall follows a call that agy may ask about.
func (h *Hook) agyCall() {
	// With no pane to read there is no look at other processes either.
	if len(h.Links) == 0 || !tabid.InPane() {
		return
	}
	// The tab is found by the processes above this one, which the child does not have.
	if read, _ := h.tab().ScreenCmd(); read == nil {
		return
	}
	if sys.Write(h.run(h.Sid+".aq"), h.Rid+"\n") != nil {
		return
	}
	h.facts()
	h.later(Job{Kind: "agywin"})
}

// agyCallOver: another call, another model call or the turn's end: the call before waits no more.
func (h *Hook) agyCallOver() { _ = os.Remove(h.run(h.Sid + ".aq")) }

// agy counts what waits for the user in its last line, whatever the width: "⚑ 1 needs you"
// (measured on 1.6.1 and 1.6.2).
var reAgyNeeds = regexp.MustCompile("⚑ [0-9]+ needs? you")

// agyScreen tells whether a screen shows that agy waits for the user, by its last two lines (a
// window quoted in the conversation above does not count). ok is false for one with nothing on
// it.
func agyScreen(s string) (open, ok bool) {
	var last [2]string
	for _, l := range strings.Split(s, "\n") {
		if l = strings.Trim(l, " \t\r│┃╭╮╰╯─━"); l != "" {
			last[0], last[1] = last[1], l
		}
	}
	return reAgyNeeds.MatchString(last[0] + " " + last[1]), last[1] != ""
}

// agyWatch reads the hook's own pane every second (tmux) or 2 (herdr) from a call on. It ends
// without a send when no window opened within 10 s or the call is over (the hook that said so
// ended what was told). A pane that cannot be read 3 times in a row is gone, and so is its agent.
func (h *Hook) agyWatch() {
	f, call := h.run(h.Sid+".aq"), h.Rid
	mine := func() bool { return sys.Line(f, 1) == call }
	defer func() {
		if mine() {
			_ = os.Remove(f)
		}
	}()
	t := h.tab()
	read, every := t.ScreenCmd()
	if read == nil || (t.Mux == "tmux" && tabid.TmuxCaptureRisk() != "") {
		return
	}
	wait, limit := testSeconds("PW_EVERY", every.Seconds()), testSeconds("PW_READ", 5)
	first, life := testSeconds("PW_FIRST", 10), testSeconds("PW_LIFE", 3600)
	start := time.Now()
	told, miss, fail := false, 0, 0
	for {
		time.Sleep(wait)
		if !mine() || time.Since(start) >= life || (!told && time.Since(start) >= first) {
			return
		}
		s, err := sys.Output(limit, read[0], read[1:]...)
		// Answered while the pane was read: the window seen may be another call's.
		if !mine() {
			return
		}
		open, ok := agyScreen(s)
		switch {
		case err != nil || !ok:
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
				h.agyTell()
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

// agyTell sends the question of a window that is open now.
func (h *Hook) agyTell() {
	h.Now = time.Now().Unix()
	h.TS, h.Rid = h.Now, wire.RandHex(8)
	// The links as they are now: the app may have connected since the call.
	h.Links = links.List(h.linkDir(), h.runDir())
	h.ask("agy_seen")
	h.flush()
	h.log("agy-window rid="+h.Rid, "open")
	h.keepAlert(h.Rid, "n")
	h.deliver(&Job{Ev: h.newEvent("question", h.Rid), Scope: "all", Hold: h.holdRelays("question", h.Rid)})
}
