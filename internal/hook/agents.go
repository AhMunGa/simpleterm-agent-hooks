package hook

import (
	"strings"
	"time"

	"github.com/AhMunGa/simpleterm-agent-hooks/internal/sys"
)

// agent is all that one coding agent's file answers (agent_*.go). The engine asks, and knows no agent by
// name: a new one is a file and a line in agents, and what it leaves out does not compile.
// (Requests are the first part of it: AhMunGa/simple-term#2122.)
type agent interface {
	requests
	states
}

// requests: whose a request is, where its window is seen, and what ends it.
type requests interface {
	// asks tells who may have brought up the prompt that this event reports, where it names the session
	// alone: sub-agents, and the session itself without an id. None: the session (whoAsks).
	asks(h *Hook) (may []subAsker)
	// watch is what a look at the window of this event's request needs. The request's record keeps it,
	// so that any later hook can look.
	watch(h *Hook) Watch
	// window is how that window is seen, from these values alone; it may add to them.
	window(h *Hook, w *Watch) window
	// ends tells which waits this event ends.
	ends(h *Hook) ending
	// handed is what ends a request that its hook left to the agent's window (writeWait).
	handed(h *Hook) string
}

// states: what the agent's own records tell of a session.
type states interface {
	// doing is what session id, of process pid, does now, waiting, running or idle, and since when (epoch
	// seconds, 0: not told); "" where nothing tells. No agent runs a hook for every turn or window that Esc
	// closed.
	doing(h *Hook, id string, pid int) (st string, since int64)
}

// cutShort: "idle" where an agent's record says last that its turn was broken off (end), and nothing went on
// since (goes); "" for any other.
func cutShort(file, end string, goes ...string) string {
	s, _, _ := sys.Tail(file, 256<<10)
	at := strings.LastIndex(s, end)
	for _, g := range goes {
		if strings.LastIndex(s, g) >= at {
			return ""
		}
	}
	return "idle"
}

var agents = map[string]agent{
	"claude": claude{}, "codex": codex{}, "opencode": openCode{}, "agy": agy{}, "grok": grok{}, "copilot": copilot{},
	// A script's request (simpleterm ask) has no agent.
	"ask": script{}, "notify": script{},
}

func (h *Hook) agent() agent {
	if a := agents[h.Agent]; a != nil {
		return a
	}
	return script{}
}

// subAsker is a sub-agent that asks, and where its window is seen.
type subAsker struct {
	id, kind, name string
	w              Watch
}

// Watch is what a look at a request's window needs: values, kept in its record.
type Watch struct {
	Pid   int    // the agent's process, 0: not known
	At    int64  // when it asked, seconds
	File  string // a record of the agent, "": none
	Off   int64  // from there on
	Asked string // the agent's id of the request or its call, or what the window must show
	Blind bool   // a call that was allowed looks like one that waits
}

// see is what a look finds of a request's window.
type see int

const (
	seeNone  see = iota // not there: not yet, or no more
	seeMine             // it stands
	seeOther            // another's stands, and this one may come after it
	seeLost             // nothing can be told
)

// window is how a request's window is seen.
type window struct {
	every        func(age time.Duration) time.Duration // from one look to the next
	misses, lost int                                   // looks in a row without it, or that tell nothing, that end it
	look         func(told bool) see
	// For a call that may ask, before it was told: how long its window may take to come up, whether the
	// call is over without one, and how it is told (tellWindow).
	first       time.Duration
	over        func() bool
	kind, match string
}

// ending is what an event ends, and how: "terminal" or "gone".
type ending struct {
	what endOf
	out  string
	req  string // of endRequest
}

type endOf int

const (
	endNone    endOf = iota
	endCall          // the call this event is about
	endTurn          // all that this session, or this sub-agent, waits for
	endRequest       // the agent's request req, of any session
	endSession       // all of the session, its sub-agents' too
)

// endsUsual is what the events end that mean the same for most agents (if/relay-wait-ends#agents): the
// waiting call's end, a turn's end, the next prompt, a sub-agent's end, the session's. Never a
// notification, a tool's start, a view event, or a hook of another session.
func endsUsual(h *Hook) ending {
	switch h.Event {
	case "PostToolUse", "PostToolUseFailure", "postToolUse":
		return ending{what: endCall, out: "terminal"}
	case "UserPromptSubmit", "userPromptSubmitted", "Stop", "StopFailure", "agentStop":
		return ending{what: endTurn, out: "terminal"}
	case "StopCancelled":
		// A report that came after the next prompt ends nothing of the new turn.
		if !h.turnOther() {
			return ending{what: endTurn, out: "terminal"}
		}
	case "SubagentStop", "subagentStop":
		if h.AgentID != "" {
			return ending{what: endTurn, out: "terminal"}
		}
	case "SessionEnd", "sessionEnd":
		return ending{what: endSession, out: "gone"}
	}
	return ending{}
}

// noWindow is for an agent whose window nothing shows: a hook tells the end, or the agent's own.
func noWindow() window {
	return window{every: lookEvery, misses: 1, lost: 5, look: func(bool) see { return seeMine }}
}

func lookEvery(time.Duration) time.Duration { return testSeconds("PW_EVERY", 1) }

// recordWindow sees a window by the agent's record: over tells whether what was written since says that
// it closed, which is so once and for all.
func recordWindow(w *Watch, over func(string) bool) window {
	if w.File == "" {
		return noWindow()
	}
	shut := false
	return window{every: lookEvery, misses: 1, lost: 5, look: func(bool) see {
		s, ok := w.grown()
		switch shut = shut || over(s); {
		case !ok:
			return seeLost
		case shut:
			return seeNone
		}
		return seeMine
	}}
}

// script is the adapter of what is no agent.
type script struct{}

func (script) asks(*Hook) []subAsker       { return nil }
func (script) watch(*Hook) Watch           { return Watch{} }
func (script) window(*Hook, *Watch) window { return noWindow() }
func (script) ends(*Hook) ending           { return ending{} }
func (script) handed(*Hook) string         { return "n" }

func (script) doing(*Hook, string, int) (string, int64) { return "", 0 }
