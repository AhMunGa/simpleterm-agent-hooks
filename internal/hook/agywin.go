package hook

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/AhMunGa/simpleterm-agent-hooks/internal/jsonx"
	"github.com/AhMunGa/simpleterm-agent-hooks/internal/links"
	"github.com/AhMunGa/simpleterm-agent-hooks/internal/sys"
	"github.com/AhMunGa/simpleterm-agent-hooks/internal/tabid"
	"github.com/AhMunGa/simpleterm-agent-hooks/internal/wire"
)

// Antigravity CLI's own approval window (if/hook-events#agy-window). Its PreToolUse runs for
// every call, before it is known whether agy asks, and no hook tells that it does. In a
// multiplexer that reads its pane the hook looks: a window that opens within seconds of a call
// is that call's, told as a question a phone can only show, and ended when the window closed.
// A call agy allows by itself sends nothing. One file for each call that may ask:
// run/<session>.aq.<rid>, removed at the next model call and at the turn's end. The screen is
// only tested; it is never stored, logged or sent.

// agyCall follows a call that agy may ask about; what is what its window names.
func (h *Hook) agyCall(what string) {
	if len(h.Links) == 0 {
		return
	}
	if read, _ := h.tab().ScreenCmd(); read == nil {
		return
	}
	f := h.run(h.Sid + ".aq." + h.Rid)
	if sys.Write(f, "") != nil {
		return
	}
	h.ask("agy_seen")
	h.later(Job{Kind: "agywin", A: []string{f, squeeze(jsonx.Decode(what))}})
}

// agyCalls are the files of the session's calls that may still ask.
func (h *Hook) agyCalls() []string {
	fs, _ := filepath.Glob(h.run(h.Sid + ".aq.*"))
	return fs
}

// agyCallsOver: the model is called again or the turn ended: no call waits any more.
func (h *Hook) agyCallsOver() {
	for _, f := range h.agyCalls() {
		_ = os.Remove(f)
	}
}

// agy counts what waits for the user in its last line, whatever the width: "⚑ 1 needs you"
// (measured on 1.6.1 and 1.6.2).
var reAgyNeeds = regexp.MustCompile("⚑ [0-9]+ needs? you")

const boxChars = " \t\r│┃╭╮╰╯─━"

// agyScreen tells whether a screen shows that agy waits for the user, by its last two lines (a
// window quoted in the conversation above does not count). ok is false for one with nothing on
// it.
func agyScreen(s string) (open, ok bool) {
	var last [2]string
	for _, l := range strings.Split(s, "\n") {
		if l = strings.Trim(l, boxChars); l != "" {
			last[0], last[1] = last[1], l
		}
	}
	return reAgyNeeds.MatchString(last[0] + " " + last[1]), last[1] != ""
}

// squeeze leaves out spaces, line breaks and a window's edges: the same text at every width.
func squeeze(s string) string {
	return strings.Map(func(r rune) rune {
		if r == '\n' || strings.ContainsRune(boxChars, r) {
			return -1
		}
		return r
	}, s)
}

// agyNames tells whether a screen names a call, by its start: a window cuts a long one.
func agyNames(screen, what string) bool {
	r := []rune(what)
	return len(r) > 0 && strings.Contains(squeeze(screen), string(r[:min(len(r), 24)]))
}

// agyWatch reads the hook's own pane every second (tmux) or 2 (herdr) from a call on. It ends
// without a send when no window opened within 10 s, the model was called again, 3 reads in a
// row failed, or 1 hour passed.
func (h *Hook) agyWatch(j *Job) {
	f, what := j.A[0], j.A[1]
	defer os.Remove(f)
	t := h.tab()
	read, every := t.ScreenCmd()
	if read == nil || (t.Mux == "tmux" && tabid.TmuxCaptureRisk() != "") {
		return
	}
	wait, limit := testSeconds("PW_EVERY", every.Seconds()), testSeconds("PW_READ", 5)
	first, life := testSeconds("PW_FIRST", 10), testSeconds("PW_LIFE", 3600)
	start := time.Now()
	began, told, miss, fail, others := start, false, 0, 0, 0
	for {
		time.Sleep(wait)
		if !sys.IsFile(f) || time.Since(start) >= life || (!told && time.Since(began) >= first) {
			return
		}
		s, err := sys.Output(limit, read[0], read[1:]...)
		open, ok := agyScreen(s)
		switch {
		case err != nil || !ok:
			if fail++; fail >= 3 {
				return
			}
		case open:
			miss, fail = 0, 0
			if told {
				continue
			}
			// Calls made side by side ask one after the other: the window is the one's it names.
			// Where it names none of them, after a few looks, it is anyone's that nobody told of.
			if calls := h.agyCalls(); len(calls) > 1 && !agyNames(s, what) {
				if others++; others < 4 || f != calls[0] || hasWaits(h.runDir(), "agy."+h.AwSid) {
					// This call's own window may come after that one.
					began = time.Now()
					continue
				}
			}
			told = true
			h.agyTell()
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
	h.respec()
	// The links as they are now: the app may have connected since the call.
	h.Links = links.List(h.linkDir(), h.runDir())
	h.log("agy-window rid="+h.Rid, "open")
	h.keepAlert(h.Rid, "n")
	h.deliver(&Job{Ev: h.newEvent("question", h.Rid), Scope: "all", Hold: h.holdRelays("question", h.Rid)})
}
