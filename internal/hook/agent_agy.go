package hook

import (
	"regexp"
	"strings"
	"time"

	"github.com/AhMunGa/simpleterm-agent-hooks/internal/jsonx"
	"github.com/AhMunGa/simpleterm-agent-hooks/internal/sys"
	"github.com/AhMunGa/simpleterm-agent-hooks/internal/tabid"
	"github.com/AhMunGa/simpleterm-agent-hooks/internal/wire"
)

// agy: Antigravity CLI's own approval window (if/hook-events#agy-window). Its PreToolUse runs for
// every call, before it is known whether agy asks, and no hook tells that it does. In a
// multiplexer that tells of its pane the hook looks: a window that opens within seconds of a call
// is that call's, told as a question a phone can only show, and ended when the window closed.
// A call agy allows by itself sends nothing. agy runs its calls one after the other, and writes
// the result of one before the next one's hook: the next call, the next model call and the turn's end
// say that the one before is over. A sub-agent's conversation has its own: its session goes on and ends
// its turn beside it. The screen is only tested; it is never stored, logged or sent.
type agy struct{}

// Every call comes under its own conversation.
func (agy) asks(*Hook) []subAsker { return nil }

func (agy) ends(h *Hook) ending {
	switch h.Event {
	case "PreToolUse", "PreInvocation":
		return ending{what: endTurn, out: "terminal"}
	case "PostToolUse":
		return ending{}
	}
	return endsUsual(h)
}

func (agy) handed(*Hook) string { return "n" }

// doing: Esc cancels its step, and runs no hook [measured 1.6.3].
func (agy) doing(h *Hook, id string, _ int) (string, int64) {
	return cutShort(h.recorded("antigravity", id), `"status":"CANCELED"`, `"type":"USER_INPUT"`, `"type":"PLANNER_RESPONSE"`), 0
}

func (agy) watch(h *Hook) Watch {
	pid, _ := agentPid()
	w := Watch{Pid: pid, At: h.Start}
	if cmd := jsonx.Decode(jsonx.Map(h.facts())["toolCall.args.CommandLine"].V); noBlanks(cmd) != "" {
		w.Asked = agyKey(cmd)
	}
	return w
}

// agyKey is a command as a window shows it, whatever its width. A long one need not be shown whole.
func agyKey(cmd string) string {
	s := noBlanks(cmd)
	return wire.Key(s[:min(len(s), 400)])
}

// agyCall follows a call that agy may ask about.
func (h *Hook) agyCall() {
	// With no pane to read there is no look at other processes either.
	if len(h.Links) == 0 || !tabid.InPane() {
		return
	}
	if look, _, _ := h.agyLook(); look != nil {
		h.mayAsk("n", h.agent().watch(h))
	}
}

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
// not count), and the strip above the input.
func agyScreen(s string) (a agySeen) {
	var last [2]string
	var bar []string
	for _, l := range strings.Split(s, "\n") {
		l = strings.TrimSpace(l)
		if r, ok := strings.CutPrefix(l, "┃"); ok {
			if bar = append(bar, strings.TrimSpace(r)); strings.HasPrefix(bar[len(bar)-1], "ctrl+k approve") {
				a.sub, a.what = agyStrip(bar[:len(bar)-1])
			}
		} else if l != "" {
			bar = nil
		}
		if l = strings.Trim(l, " \t\r│┃╭╮╰╯─━"); l != "" {
			last[0], last[1] = last[1], l
		}
	}
	a.open, a.ok = reAgyNeeds.MatchString(last[0]+" "+last[1]), last[1] != ""
	return a
}

// agyStrip reads the rows of a strip, which a narrow pane breaks anywhere: who asks for what, a rule, the
// command.
func agyStrip(rows []string) (sub bool, what string) {
	head := rows
	for k, r := range rows {
		if r != "" && strings.Trim(r, "─") == "" {
			head, what = rows[:k], noBlanks(strings.Join(rows[k+1:], ""))
			break
		}
	}
	return strings.Contains(noBlanks(strings.Join(head, "")), "needsapprovalfor"), what
}

func noBlanks(s string) string { return strings.Join(strings.Fields(s), "") }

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

// window looks at the hook's own pane every second (tmux) or 2. It counts for the call when no window
// opened within 10 s that there is none. A pane that cannot be read 3 times in a row is gone, and so is
// its agent.
func (agy) window(h *Hook, w *Watch) window {
	look, every, read := h.agyLook()
	if look != nil && h.tab().Mux == "tmux" && tabid.TmuxCaptureRisk() != "" {
		look = nil
	}
	wait, limit := testSeconds("PW_EVERY", every.Seconds()), testSeconds("PW_READ", 5)
	return window{first: testSeconds("PW_FIRST", 10), misses: 2, lost: 3, kind: "agy_seen", match: "n",
		every: func(time.Duration) time.Duration { return max(wait, time.Millisecond) },
		look: func(bool) see {
			if look == nil {
				return seeLost
			}
			s, err := sys.Output(limit, look[0], look[1:]...)
			a := read(s)
			switch {
			case err != nil || !a.ok:
				return seeLost
			case !a.open:
				return seeNone
			// The session's own window shows no strip, and a sub-agent's shows its command there.
			case a.sub != (h.SubID != "") || (a.what != "" && w.Asked != "" && agyKey(a.what) != w.Asked):
				return seeOther
			}
			return seeMine
		}}
}
