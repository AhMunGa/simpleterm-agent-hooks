// Package hook turns agent events into end-to-end encrypted events for the
// user's SimpleTerm devices and, for requests, waits for a decision made there.
// Contract: the SimpleTerm spec IDs index/if-agent-relay, index/if-agent-host and
// index/if-agent-events. It never evaluates its input, prints only what the agent
// defines, and anything that goes wrong leaves the agent's own prompt in charge.
package hook

import (
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/AhMunGa/simpleterm-agent-hooks/internal/fault"
	"github.com/AhMunGa/simpleterm-agent-hooks/internal/jsonx"
	"github.com/AhMunGa/simpleterm-agent-hooks/internal/links"
	"github.com/AhMunGa/simpleterm-agent-hooks/internal/sys"
	"github.com/AhMunGa/simpleterm-agent-hooks/internal/tabid"
	"github.com/AhMunGa/simpleterm-agent-hooks/internal/usage"
	"github.com/AhMunGa/simpleterm-agent-hooks/internal/ways"
	"github.com/AhMunGa/simpleterm-agent-hooks/internal/wire"
)

// Hook is one run. Its exported fields go to a background child with the job
// (job.go); strings named ...F are JSON-escaped and whole.
type Hook struct {
	Agent, App, Mode, Event string // Event: as the agent calls it
	Ev                      event
	StDir                   string
	T0                      time.Time // when the run began
	Start, Now, TS          int64     // seconds: the run's, this step's, the event's
	Rid                     string
	RidUsed                 bool
	Links                   []string // the devices that hear of its events and answer them; of a worker's only the tunnels
	Linked                  bool     // a device is linked here, whether or not it hears of this session
	Worker                  bool     // it answers to the session that started it, not to a person (hears, workerTells)

	// The session: its file-name key, the agent's own id, and what it told.
	Sid, RawSid, Tid, TPath string
	DirV, PMode             string
	CwdF                    string
	SubID, SubType, SubName string
	SubPar, SubBg           string
	SubParSession           string // OpenCode: the session a child session belongs to
	OC                      ocTab
	OCTitle                 string

	// The event being sent.
	Facts            []jsonx.Line
	AT               []wire.Param // the common fields
	X                []wire.Param // this event's own
	Common           bool
	Spec             *wire.Spec
	MsgF, TitleF     string
	NoMsg            bool
	XFlags           string
	Fault            fault.Fault // how the turn failed, for its event (failed)
	UsageV1, UsageV2 string
	WaitOv           string
	StForce          bool // a session's start, a turn's and an OpenCode View send their state though it went last

	// What the waits look at: the request's fingerprint, its tool, the notification's
	// type, and the subagent it came from.
	FP, Tool, NType, AgentID string
	ReqIn, ToolUseID         string // the request's and the call's id in the event

	// Whose kept waits these are (waits.go): the event's own session, and m or
	// a<subagent>.
	AwSid, AwWho string
	Follows      int    // the process that goes with the sub-agent's request it keeps (stands), 0: a new one
	Watch        Watch  // where that one can see the request's window
	holds, held  bool   // this hook waits with the request itself: it writes its record, has written it (hold)
	Last         string // the last assistant message
	InputCut     bool

	// The turn (turn.go).
	Prompt, Src, PromptID string
	PromptBy, PromptSched string
	PromptReport          bool
	BG                    []bgTask
	Resting               []string // the places in the event's list of what works on nothing (idleMates)
	Crons                 cronList
	StopAct               bool
	Asks                  string // true or false: the last message asks the user something
	TLast, TGoal          string
	TurnBy                string
	PrevIDs               []string
	Cop                   copilotTurn
	Cwd, Reason           string

	// Fields of the event that only its handler reads.
	In              eventFields
	BgVal, UsageSeq string

	AV, AVS string
	// The model and effort the session uses, as far as known (model.go).
	Mdl, Eff string
	Tab      *tabid.Tab
	// Where the session began, once looked up (began).
	Began     bool
	BeganAt   string
	BeganSign tabid.Sign
	Al        alertState

	host      *ways.Grok // the daemon that has the request this process goes with
	procs     *tabid.Look
	input     string
	logged    int32 // atomic: links are sent to side by side
	conf      *string
	jobs      []Job
	askReport usage.Report
	answered  int32       // atomic: the agent has its answer (Antigravity always gets one)
	limit     *time.Timer // ends the run (guard)
	leaveBy   time.Time   // the agent is exiting and waits for this run until then (inline)
	behind    bool        // what is owed was not all taken by then (carry)
	tail      string
	tailRead  bool // tail holds the end of the agent's record (recTail)
	mdlRead   bool // Mdl and Eff are filled (modelInfo)
	retry     bool // a relay link's ingest is tried again (toRelay): the background child, notify --strict
}

// ocTab is what OpenCode's TUIs told its service about the session
// (if/hook-tab-opencode#hook-input).
type ocTab struct {
	Claims, N, Cl string
	Bg            bool
	Pid           int // of the one TUI
}

func (h *Hook) run(name string) string { return filepath.Join(h.StDir, "run", name) }
func (h *Hook) runDir() string         { return filepath.Join(h.StDir, "run") }
func (h *Hook) linkDir() string        { return filepath.Join(h.StDir, "links") }

// at adds a parameter that is not empty.
func at(ps []wire.Param, k, v string) []wire.Param {
	if v == "" {
		return ps
	}
	return append(ps, wire.Param{K: k, V: v})
}

func itoa(n int64) string { return strconv.FormatInt(n, 10) }

// log adds a line to ~/.simpleterm/agent-hook.log: event kinds and codes, never
// content.
func (h *Hook) log(words ...string) {
	if !sys.IsDir(h.StDir) {
		return
	}
	a := h.Agent
	if a == "" {
		a = "?"
	}
	_ = sys.Append(h.logFile(), time.Now().UTC().Format("2006-01-02T15:04:05Z")+" "+a+" "+strings.Join(words, " ")+"\n")
	atomic.StoreInt32(&h.logged, 1)
}

func (h *Hook) logFile() string { return filepath.Join(h.StDir, "agent-hook.log") }

// trimLog keeps the last 200 lines.
func (h *Hook) trimLog() {
	if atomic.LoadInt32(&h.logged) == 0 {
		return
	}
	s, err := sys.Read(h.logFile())
	if err != nil {
		return
	}
	if t, cut := lastLines(s, 200); cut {
		_ = sys.Replace(h.logFile(), t, 0o600)
	}
}

// lastLines is the last n lines of s, and whether there were more.
func lastLines(s string, n int) (string, bool) {
	k := len(strings.TrimSuffix(s, "\n"))
	for ; n > 0; n-- {
		if k = strings.LastIndexByte(s[:k], '\n'); k < 0 {
			return s, false
		}
	}
	return s[k+1:], true
}

// inputFile is a file the event names, "" when it is not there.
func inputFile(esc string) string {
	if p := jsonx.Path(esc); sys.IsFile(p) {
		return p
	}
	return ""
}

// refreshLinks takes the links as they are now. A worker has the tunnels alone: no relay hears of it, so it rings no device.
func (h *Hook) refreshLinks() {
	h.Links = links.List(h.linkDir(), h.runDir())
	h.Linked = len(h.Links) > 0
	if h.Worker {
		h.Links = slices.DeleteFunc(h.Links, func(f string) bool { return !tunnelKind(f) })
	}
}

// tunnelKind tells whether a link file says kind=tunnel, without judging the rest.
func tunnelKind(file string) bool {
	s, _ := sys.Head(file, 4096)
	return strings.Contains(s, "kind=tunnel")
}

func (h *Hook) hasTunnel() bool {
	for _, f := range h.Links {
		if tunnelKind(f) {
			return true
		}
	}
	return false
}
