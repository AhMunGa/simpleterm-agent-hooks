package hook

import (
	"context"
	"strings"
	"time"

	"github.com/AhMunGa/simpleterm-agent-hooks/internal/jsonx"
	"github.com/AhMunGa/simpleterm-agent-hooks/internal/sys"
	"github.com/AhMunGa/simpleterm-agent-hooks/internal/tabid"
	"github.com/AhMunGa/simpleterm-agent-hooks/internal/ways"
	"github.com/AhMunGa/simpleterm-agent-hooks/internal/wire"
)

// way is how a device's decision reaches the agent (if/event-decision#ways). There are three: what a waiting hook prints
// (hookReply), a server of the agent's own that takes an answer for one request by its name (package ways), and a key in the
// agent's pane (keyWay). An agent names its way for a request (answers.way), and the engine knows no other difference.
//
// Whichever it is, the decision is for the request the person saw. Where that one is over, by an answer at the terminal, Esc,
// another prompt in its place or the agent's end, nothing is done.
type way interface {
	// takes are the decisions it can hand over; none: the request is answered in the agent's window alone.
	takes() []string
	hand(c choice) handed
}

type handed int

const (
	handedNot  handed = iota // the agent did not get it, and its window stands
	handedOver               // the agent has it
	handedLate               // the request was over: nothing was done
	handedGone               // the agent ended before it could read it
)

func handedAs(o ways.Outcome) handed {
	return map[ways.Outcome]handed{ways.Took: handedOver, ways.Late: handedLate}[o]
}

// hookReply is the way of a hook that the agent waits for: it prints what say makes of the decision.
type hookReply struct {
	h   *Hook
	say func(c choice) string // "" where the agent has no answer for it
}

func (hookReply) takes() []string { return nil } // (the request's own list says: wire.Spec)

func (r hookReply) hand(c choice) handed {
	s := r.say(c)
	if s == "" {
		return handedNot
	}
	r.h.answer()
	if r.h.print(s) != nil {
		return handedGone
	}
	return handedOver
}

// asChoice is c as package ways takes it.
func (c choice) asChoice() ways.Choice {
	out := ways.Choice{Allow: c.act == "allow" || c.act == "answer", Answers: c.wrote}
	if c.act == "deny" || c.act == "deny_reason" {
		out.Reason = denied
		if c.reason != "" {
			out.Reason = jsonx.Decode(c.reason)
		}
	}
	return out
}

// written are the answers of a decision (ext) as they were picked and typed, a question each, in their order.
func written(ext []jsonx.Line, nq int) []ways.Written {
	x, out := jsonx.Map(ext), make([]ways.Written, nq)
	for k := range nq {
		a := "answers." + itoa(int64(k))
		q, ok := sys.Uint(x[a+".q"].V)
		if !ok || q >= int64(nq) {
			return nil
		}
		for m := 0; m < 64; m++ {
			n, ok := sys.Uint(x[a+".pick."+itoa(int64(m))].V)
			if !ok {
				break
			}
			out[q].Picks = append(out[q].Picks, int(n))
		}
		if t := x[a+".text"]; t.T == 's' {
			out[q].Text = jsonx.Decode(t.V)
		}
	}
	return out
}

// --- the agent's own window beside the devices ---------------------------------------------------

// beside is the agent's own window while devices may answer: it stands all along, and what closes it ends the wait.
type beside struct {
	v    window
	none int
}

func (b *beside) answered() string {
	switch b.v.look(true) {
	case seeMine, seeLost, seeMaybe: // (what cannot be seen ends nothing: the request's time does)
		b.none = 0
	default:
		if b.none++; b.none >= b.v.misses {
			return "window"
		}
	}
	return ""
}

func (b *beside) leave(bool) {}

// offer has the background tell of a request whose window stands now (h.Watch), and go with it to its end.
func (h *Hook) offer(kind, match string, extra ...wire.Param) {
	h.tab() // (what the processes above this one tell, which the job does not have)
	h.facts()
	h.later(Job{Kind: "offer", A: []string{kind, match}, P: extra})
}

func (h *Hook) offered(kind, match string, extra []wire.Param) {
	h.Follows = selfPid()
	v := h.agent().window(h, &h.Watch)
	h.tellWindow(kind, match, v, extra...)
	h.follow(follow{window: v, self: h.Follows, rid: h.Rid, pid: h.Watch.Pid})
}

// tellWindow tells of the request of a window that is open now, and keeps it as a wait that match ends (keepAlert). Where a
// decision can be handed to the agent, the devices may answer beside the window for as long as the user set (<agent>_wait);
// else it is a question, as every request that nobody can decide: a permission is one that takes a decision
// (if/event-v2-request).
func (h *Hook) tellWindow(kind, match string, v window, extra ...wire.Param) {
	h.Now = testInt("NOW", time.Now().Unix())
	h.TS = testInt("TS", h.Now)
	h.held = false // (the window before, which this process went with, was a request of its own)
	if h.RidUsed {
		h.Rid = wire.RandHex(8)
	}
	h.RidUsed = true
	// The links as they are now: the app may have connected since the call.
	h.refreshLinks()
	var by way
	if len(h.Links) > 0 && !h.Worker && h.waitCap() > 0 {
		if by = h.agent().way(h); by != nil {
			if can := by.takes(); len(can) > 0 {
				extra = append(extra, wire.Param{K: "can", V: strings.Join(can, " ")})
			} else {
				by = nil
			}
		}
	}
	h.ask(h.agent().sees(h), kind, extra...)
	h.flush()
	if h.Spec.S("req.wait") != "shared" {
		by = nil // (nothing could be shown of it: wire's shows)
	}
	if by == nil {
		h.log(kind+" rid="+h.Rid, "open")
		h.keepAlert(h.Rid, match)
		h.deliver(&Job{Ev: h.newEvent("question", h.Rid), Scope: "all", Hold: h.holdRelays("question", h.Rid)})
		return
	}
	h.log(kind+" rid="+h.Rid, "open, answerable")
	ev := "permission"
	if h.Spec.S("req.win") == "question" {
		ev = "question"
	}
	h.Start = h.Now
	h.waitBy(ev, "shared", by, &beside{v: v})
	h.flush()
}

// --- a key in the agent's pane --------------------------------------------------------------------

// keyWay types one key into the pane of an agent that has no other way in. Nothing names the request a key is for, so it goes
// only where nothing else can take it: the agent's own record has this request open and no other call at work, so no other
// window can come up in its place; the agent, and no shell, has the terminal; and the pane shows this request with its
// choices. Then one key, never Enter, and the record says what became of it.
type keyWay struct {
	h   *Hook
	pid int
	// alone tells, by the agent's record, that the request is open and that no other could take its place; over, how it
	// ended: false for ok while it is open.
	alone func() bool
	over  func() (allowed, ok bool)
	// asks tells whether a screen shows the request with its choices.
	asks func(screen string) bool
	keys map[string]tabid.Key // by decision
	pane *tabid.Typing
}

// screen is what the pane shows, "" where that cannot be read.
func (k *keyWay) screen() string {
	out, err := sys.Output(testSeconds("PW_READ", 5), k.pane.Shows[0], k.pane.Shows[1:]...)
	if err != nil {
		return ""
	}
	return k.pane.Screen(out)
}

// keyTook is how long the agent may take to write down what became of a key.
const keyTook = 4 * time.Second

func (k *keyWay) takes() (acts []string) {
	for _, a := range [...]string{"allow", "deny"} {
		if k.keys[a] != "" {
			acts = append(acts, a)
		}
	}
	return acts
}

func (k *keyWay) hand(c choice) handed {
	key := k.keys[c.act]
	if key == "" {
		return handedNot
	}
	not := func(why string) handed {
		k.h.log("no key:", why)
		return handedNot
	}
	// may is asked twice: reading the pane takes a while.
	may := func() (handed, bool) {
		if _, over := k.over(); over {
			return handedLate, false
		} else if !k.alone() {
			return not("another call is at work"), false
		} else if !front(k.pid) {
			return not("the agent has not the terminal"), false
		}
		return handedNot, true
	}
	if how, ok := may(); !ok {
		return how
	}
	if !k.asks(k.screen()) {
		return not("the pane does not show the request")
	}
	if how, ok := may(); !ok {
		return how
	}
	cmd := k.pane.Press(key)
	if _, err := sys.Output(testSeconds("PW_READ", 5), cmd[0], cmd[1:]...); err != nil {
		return not("it could not be typed")
	}
	for end := time.Now().Add(keyTook); time.Now().Before(end); pause(0, 50*time.Millisecond) {
		if allowed, over := k.over(); over {
			if allowed == (c.act == "allow") {
				return handedOver
			}
			return handedLate // somebody was quicker at the terminal
		}
	}
	return not("the agent did not take it")
}

// front is a variable: a Go test plays the processes.
var front = sys.Front

// hostCtx is for calls to an agent on this machine, each with a limit of its own.
func hostCtx() context.Context { return context.Background() }
