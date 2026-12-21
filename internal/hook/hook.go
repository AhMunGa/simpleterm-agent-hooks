// Package hook turns agent events into end-to-end encrypted events for the
// user's SimpleTerm devices and, for requests, waits for a decision made there.
// Contract: the SimpleTerm spec IDs index/if-agent-relay, index/if-agent-host and
// index/if-agent-events. It never evaluates its input, prints only what the agent
// defines, and anything that goes wrong leaves the agent's own prompt in charge.
package hook

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/AhMunGa/simpleterm-agent-hooks/internal/jsonx"
	"github.com/AhMunGa/simpleterm-agent-hooks/internal/links"
	"github.com/AhMunGa/simpleterm-agent-hooks/internal/sys"
	"github.com/AhMunGa/simpleterm-agent-hooks/internal/tabid"
	"github.com/AhMunGa/simpleterm-agent-hooks/internal/usage"
	"github.com/AhMunGa/simpleterm-agent-hooks/internal/wire"
)

// Hook is one run. Its exported fields go to a background child with the job
// (job.go); strings named ...F are JSON-escaped and whole.
type Hook struct {
	Agent, App, Mode, Event string
	StDir                   string
	T0                      time.Time // when the run began
	Start, Now, TS          int64     // seconds: the run's, this step's, the event's
	Rid                     string
	RidUsed                 bool
	Links                   []string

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
	UsageV1, UsageV2 string
	WaitOv           string
	StForce          bool // an OpenCode View sends its state though it went last

	// What the waits look at: the request's fingerprint, its tool, the notification's
	// type, and the subagent it came from.
	FP, Tool, NType, AgentID string
	ReqIn, ToolUseID         string // the request's and the call's id in the event
	Hb                       heldInfo

	// Whose kept waits these are (waits.go): the event's own session, and m or
	// a<subagent>.
	AwSid, AwWho string
	Last         string // the last assistant message
	InputCut     bool

	// The turn (turn.go).
	Prompt, Src, PromptID string
	PromptBy, PromptSched string
	PromptReport          bool
	BG                    []bgTask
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
	Al       alertState

	procs     *tabid.Look
	input     string
	logged    int32 // atomic: links are sent to side by side
	conf      *string
	jobs      []Job
	askReport usage.Report
	answered  bool // the agent has its answer (Antigravity always gets one)
	tail      string
	tailRead  bool // tail holds the end of the agent's record (recTail)
	mdlRead   bool // Mdl and Eff are filled (modelInfo)
	retry     bool // a relay link's ingest is tried again (post): the background child, notify --strict
}

// ocTab is what OpenCode's TUIs told its service about the session
// (if/hook-tab-opencode#hook-input).
type ocTab struct {
	Claims, N, Cl string
	Bg, St        bool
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
	b, err := os.ReadFile(h.logFile())
	if err != nil {
		return
	}
	if t, cut := lastLines(string(b), 200); cut {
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

func (h *Hook) refreshLinks() { h.Links = links.List(h.linkDir(), h.runDir()) }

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

// hasRelay tells whether a usable relay link is among the links.
func (h *Hook) hasRelay() bool {
	for _, f := range h.Links {
		if l, _ := links.Load(f, h.runDir()); l != nil && !l.Tunnel {
			return true
		}
	}
	return false
}

// --- agent-hook.conf (if/hook-conf-file) ----------------------------------------

// confVal is the value of a key: the first line key=value of that key decides,
// blanks allowed around the line and the =. From the value a CR, a comment (from
// the first #), the blanks around it and one pair of quotes around all of it are
// taken away. "": the default.
func confVal(text, key string) string {
	text = strings.TrimPrefix(text, "\xef\xbb\xbf")
	for _, l := range strings.Split(text, "\n") {
		k, v, ok := strings.Cut(l, "=")
		if !ok || strings.Trim(k, " \t") != key {
			continue
		}
		v, _, _ = strings.Cut(strings.ReplaceAll(v, "\r", ""), "#")
		v = strings.Trim(v, " \t")
		if n := len(v); n >= 2 && (v[0] == '"' || v[0] == '\'') && v[n-1] == v[0] {
			v = v[1 : n-1]
		}
		return v
	}
	return ""
}

func (h *Hook) confVal(key string) string {
	if h.conf == nil {
		s, _ := sys.Head(filepath.Join(h.StDir, "agent-hook.conf"), 4096)
		h.conf = &s
	}
	return confVal(*h.conf, key)
}

func (h *Hook) confInt(key string, def int64) int64 {
	if n, ok := sys.Uint(h.confVal(key)); ok {
		return n
	}
	return def
}

// waitCap is how long a request of the agent waits for a device (<agent>_wait, 540
// seconds at most; agy 110: its hook's timeout is 120).
func (h *Hook) waitCap(agent string) int64 {
	switch agent {
	case "codex":
		return min(h.confInt("codex_wait", 60), 540)
	case "agy":
		return min(h.confInt("agy_wait", 0), 110)
	case "opencode":
		return min(h.confInt("opencode_wait", 540), 540)
	}
	return min(h.confInt("claude_wait", 540), 540)
}

// pollWait is one long-poll's seconds: 1 to 25.
func (h *Hook) pollWait() int64 {
	if c := h.confInt("poll_wait", 25); c >= 1 && c <= 25 {
		return c
	}
	return 25
}

// doneDelay is the seconds a done waits: 3 where a newer event of the session may
// come within moments.
func (h *Hook) doneDelay() int64 {
	switch h.Agent {
	case "codex", "opencode", "copilot", "agy":
		return h.confInt("done_delay", 0)
	}
	return h.confInt("done_delay", 3)
}

// usageOn: usage=0 reports no context and limits.
func (h *Hook) usageOn() bool { return h.confInt("usage", 1) != 0 }

// confOn is a word key (usage_ask, usage_ask_codex): on unless off, 0, no or false.
func (h *Hook) confOn(key string) bool {
	switch strings.ToLower(h.confVal(key)) {
	case "off", "0", "no", "false":
		return false
	}
	return true
}
