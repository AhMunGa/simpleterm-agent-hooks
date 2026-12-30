package hook

import (
	"io"
	"strings"
	"time"

	"github.com/AhMunGa/simpleterm-agent-hooks/internal/jsonx"
	"github.com/AhMunGa/simpleterm-agent-hooks/internal/sys"
)

// agent is all that one coding agent's file answers (agent_*.go). The engine asks, and knows no agent by
// name: a new one is a file and a line in agents, and what it leaves out does not compile.
type agent interface {
	app() string // its name in what is sent
	events
	requests
	answers
	sessions
}

// events: what its hooks tell, and what the engine does then.
type events interface {
	// foreign tells whether another agent runs this one's hook: it has its own, and this does nothing.
	foreign() bool
	// begins does what cannot wait until the event is read; false: it need not be read, nothing is to be done.
	begins(h *Hook) bool
	// input is the event's text (alone too, where nothing is done with it: Skip).
	input(args []string, stdin io.Reader) string
	// reads are the fields of it that are used. Agents name the same things differently (parse).
	reads() []string
	// event is what it tells of.
	event(h *Hook) event
	// prompts tells whether it asks the person at the agent's prompt (a permission, a question, a form, a
	// plan to review, the agent waiting for input) or keeps what a later one asks.
	prompts(h *Hook) prompting
	// early does what comes before anything of the event is kept, and tells how far it goes.
	early(h *Hook) reach
	// enter comes when the waits it ends are over: a sub-agent's hook goes on as its session's. false: the
	// hook ends here.
	enter(h *Hook) bool
	// on is what follows from it. (A sub-agent's start and end the engine tells itself.)
	on(h *Hook)
	// work is what on left for later (Job) in a kind of its own.
	work(h *Hook, j *Job)
}

// event is what a hook tells of, whatever its agent calls it.
type event int

const (
	evOther      event = iota // nothing that the engine has a name for
	evStart                   // a session started, or goes on
	evPrompt                  // a turn starts
	evModelStart              // the model is called
	evModelEnd                // the model's call is over
	evAsk                     // a request that the hook may answer
	evForm                    // a question
	evAnswered                // a request, or a question, is over
	evNotice                  // the agent notifies the person
	evToolStart
	evToolEnd
	evToolFail
	evSubStart // a sub-agent's
	evSubStop
	evStop   // the turn's end
	evFail   // its end on an error
	evCancel // its end by the person
	evError  // an error, whatever it ends
	evCompact
	evSwitch // to another model
	evView   // a screen shows the session now
	evEnd    // the session's
)

// usualEvents are the names that most agents have from Claude Code, and those of ours (OpenCode's plugin).
var usualEvents = map[string]event{"SessionStart": evStart, "UserPromptSubmit": evPrompt, "PreInvocation": evModelStart,
	"PostModelRequest": evModelEnd, "PermissionRequest": evAsk, "Form": evForm, "FormEnd": evAnswered, "ReqEnd": evAnswered,
	"Notification": evNotice, "PreToolUse": evToolStart, "PostToolUse": evToolEnd, "PostToolUseFailure": evToolFail,
	"SubagentStart": evSubStart, "SubagentStop": evSubStop, "Stop": evStop, "StopFailure": evFail, "StopCancelled": evCancel, "Interrupt": evCancel,
	"PostCompact": evCompact, "PostModelSwitch": evSwitch, "View": evView, "SessionEnd": evEnd}

// prompting is whether an event asks the person.
type prompting int

const (
	noPrompt  prompting = iota
	mayPrompt           // the agent's own policy tells later
	isPrompt
)

func promptIf(is bool) prompting {
	if is {
		return isPrompt
	}
	return noPrompt
}

// reach is how far an event goes.
type reach int

const (
	reachAll   reach = iota
	reachWaits       // it ends waits, no more
	reachNone
)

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
	// sees is what that look rests on.
	sees(h *Hook) basis
	// ends tells which waits this event ends.
	ends(h *Hook) ending
	// handed is what ends a request that its hook left to the agent's window (writeWait).
	handed(h *Hook) string
}

// answers: how a request waits for the person's answer in the app, and how the agent is given it.
type answers interface {
	// waitKey is the setting that tells how long a hook of it may wait for a device.
	waitKey() string
	// shown follows the agent's own window of request id while the hook waits; pid: the agent, 0 not known.
	shown(h *Hook, pid int, id string) standing
	// questions are the names its questions have in its event.
	questions() askFields
	// others are the session's requests that are open now but id, and the decisions that settle them too; nil:
	// the agent does not tell of them.
	others(h *Hook, id string) (ids, settle []string)
	// cut is what became of a request whose hook the agent ended: "terminal" (answered there) or "gone".
	cut() string
	// way is how a decision on this event's request reaches it, nil: it is answered in the agent's window alone.
	way(h *Hook) way
	// undecided is what it is told by a run that decides nothing, "": nothing.
	undecided(h *Hook) string
	// sequences: it passes the terminal sequences of a hook's answer on. signals: it tells the terminal its state
	// itself (OSC 7501), and a pause has to be said beside that.
	sequences() bool
	signals(h *Hook) bool
}

// sessions: what is known of the agent's sessions and their turns, from its events and its own records.
type sessions interface {
	// records tells whether a session has, or gets, a record in file f (sessFile).
	records(h *Hook, f string) bool
	// served: one service runs all its sessions, whichever tab shows them.
	served() bool
	// version is the agent's, and where it came from ("cache": measured, cachedVersion).
	version(h *Hook) (v, src string)
	// config is the variable that moves its own folder, and the folder below home that is no move.
	config() (name, usual string)
	// model is the model and effort the session uses, title its name (JSON-escaped), mode how it asks.
	model(h *Hook) (model, effort string)
	title(h *Hook) string
	mode(h *Hook) string
	// used is the session's context with the limits its files name, or its cost.
	used(h *Hook) (u *usageLine, cost string)
	// usedIn reads the same of any session from its files, nil: they do not tell (openSessions).
	usedIn() func(h *Hook, dir, sid, file string) (*usageLine, string)
	// probe is how it is asked for its limits, nil: it cannot be.
	probe() *probe

	// startedBy tells who started a turn (promptOrigin), and which work its prompt reports on.
	startedBy(h *Hook) (report string)
	// joins: a report's prompt (id) belongs to the turn (was) that is open.
	joins(id, was string) bool
	// endedBy is what only the turn's end tells of who started it (TurnBy).
	endedBy(h *Hook)
	// speaks: its events have the last message.
	speaks() bool
	// lists are the names of its background tasks and its schedules in a turn's end.
	lists() (tasks, schedules string)
	// doneWait is for how many seconds another event may still take a done back.
	doneWait() int64
	// doing is what session id, of process pid, does now, waiting, running or idle, and since when (epoch
	// seconds, 0: not told); "" where nothing tells. No agent runs a hook for every turn or window that Esc
	// closed.
	doing(h *Hook, id string, pid int) (st string, since int64)
	// keepsTurns: its record has the beginning of a turn and its end, however it ended, so that one that only began goes on.
	keepsTurns() bool
	// opens tells whether a line of its record starts a turn, and verdict what one says of a turn (failWatch).
	opens(line string) (turn string, is bool)
	verdict(line, turn string, at, cut int64) turnVerdict
}

// standing is the agent's own window of a request beside the hook that waits.
type standing interface {
	// answered tells how it is known that the user answered there, "": it is not.
	answered() string
	// leave: the hook ends, and the window stands on (still) or does not.
	leave(still bool)
}

// untold is a window that nothing shows.
type untold struct{}

func (untold) answered() string { return "" }
func (untold) leave(bool)       {}

var usualQuestions = askFields{path: "questions", q: "question", label: "label", free: true}

var agents = map[string]agent{
	"claude": claude{}, "codex": codex{}, "opencode": openCode{}, "agy": agy{}, "grok": grok{}, "copilot": copilot{},
	// A script's request (simpleterm ask) has no agent.
	"ask": script{}, "notify": script{},
}

// byApp is the agent that is app in what is sent, and its name; nil: none.
func byApp(app string) (name string, a agent) {
	for name, a := range agents {
		if a.app() == app {
			return name, a
		}
	}
	return "", nil
}

// servedApp tells whether that agent runs all its sessions in one service.
func servedApp(app string) bool {
	_, a := byApp(app)
	return a != nil && a.served()
}

// turnGoes is what doing says where the agent's record has a turn whose end it does not have: it may go on, or have
// ended in a way that only a hook tells.
const turnGoes = "goes"

// recordSays: "idle" where an agent's record says last that a turn ended (ends), turnGoes where one began or went on since
// (goes), "" where it has neither; and when, 0 where the line has no timestamp.
func recordSays(file string, ends, goes []string) (state string, since int64) {
	s, _, _ := sys.Tail(file, 256<<10)
	at := -1
	for st, words := range map[string][]string{"idle": ends, turnGoes: goes} {
		for _, w := range words {
			if k := strings.LastIndex(s, w); k > at {
				at, state = k, st
			}
		}
	}
	if at < 0 {
		return "", 0
	}
	l, _, _ := strings.Cut(s[strings.LastIndexByte(s[:at], '\n')+1:], "\n")
	if t, err := time.Parse(time.RFC3339Nano, jsonx.GetMap(l, "timestamp")["timestamp"]); err == nil {
		since = t.Unix()
	}
	return state, since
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
	seeMaybe            // one stands that may be this one's: not told of yet, but the session waits on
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
	// again: the call goes on after its window was answered, and may ask once more; nil: none does.
	again func() bool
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
	switch h.Ev {
	case evToolEnd, evToolFail:
		return ending{what: endCall, out: "terminal"}
	case evPrompt, evStop, evFail:
		return ending{what: endTurn, out: "terminal"}
	case evCancel:
		// A report that came after the next prompt ends nothing of the new turn.
		if !h.turnOther() {
			return ending{what: endTurn, out: "terminal"}
		}
	case evSubStop:
		if h.AgentID != "" {
			return ending{what: endTurn, out: "terminal"}
		}
	case evEnd:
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
func (script) sees(*Hook) basis            { return byForm }
func (script) ends(*Hook) ending           { return ending{} }
func (script) handed(*Hook) string         { return "n" }

func (script) app() string { return "script" }

func (script) foreign() bool                            { return false }
func (script) begins(*Hook) bool                        { return true }
func (script) input(_ []string, stdin io.Reader) string { return readInput(stdin) }
func (script) reads() []string                          { return nil }
func (script) event(*Hook) event                        { return evOther }
func (script) prompts(*Hook) prompting                  { return noPrompt }
func (script) early(*Hook) reach                        { return reachAll }
func (script) enter(*Hook) bool                         { return true }
func (script) on(*Hook)                                 {}

func (script) waitKey() string                             { return "claude_wait" }
func (script) undecided(*Hook) string                      { return "" }
func (script) sequences() bool                             { return false }
func (script) questions() askFields                        { return usualQuestions }
func (script) others(*Hook, string) (ids, settle []string) { return nil, nil }
func (script) cut() string                                 { return "gone" }
func (script) shown(*Hook, int, string) standing           { return untold{} }
func (script) way(h *Hook) way                             { return hookReply{h, func(choice) string { return "" }} }

func (script) version(*Hook) (v, src string)                                     { return "", "" }
func (script) config() (name, usual string)                                      { return "", "" }
func (script) mode(h *Hook) string                                               { return h.PMode }
func (script) model(*Hook) (model, effort string)                                { return "", "" }
func (script) title(*Hook) string                                                { return "" }
func (script) used(*Hook) (u *usageLine, cost string)                            { return nil, "" }
func (script) usedIn() func(h *Hook, dir, sid, file string) (*usageLine, string) { return nil }
func (script) startedBy(h *Hook) (report string)                                 { return h.startedUsual() }
func (script) joins(_, _ string) bool                                            { return false }
func (script) endedBy(*Hook)                                                     {}
func (script) speaks() bool                                                      { return true }
func (script) lists() (tasks, schedules string)                                  { return "background_tasks", "session_crons" }
func (script) doneWait() int64                                                   { return 3 }
func (script) opens(string) (turn string, is bool)                               { return "", false }
func (script) verdict(string, string, int64, int64) turnVerdict                  { return turnVerdict{} }
func (script) probe() *probe                                                     { return nil }
func (script) records(*Hook, string) bool                                        { return false }
func (script) served() bool                                                      { return false }

func (script) signals(*Hook) bool { return false }
func (script) work(*Hook, *Job)   {}

func (script) doing(*Hook, string, int) (string, int64) { return "", 0 }
func (script) keepsTurns() bool                         { return false }
