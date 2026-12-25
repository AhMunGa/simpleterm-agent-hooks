package hook

import (
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/AhMunGa/simpleterm-agent-hooks/internal/jsonx"
	"github.com/AhMunGa/simpleterm-agent-hooks/internal/sys"
	"github.com/AhMunGa/simpleterm-agent-hooks/internal/usage"
	"github.com/AhMunGa/simpleterm-agent-hooks/internal/wire"
)

// claude: a request of a Claude Code subagent (if/event-v2-turn#sub). Its window opens on the screen of
// its session and waits for the person, as any other does ("from the general-purpose agent"),
// but only once this hook ended: a hook that waited would hide it [measured 2.1.357]. The hook
// also runs for a request that the user's rules or the classifier settle with no window. So it
// answers nothing and ends at once, and a job goes with the call (mayAsk): it is told when the
// session waits for a permission, to be answered in that window.
type claude struct{}

func (claude) app() string { return "claude-code" }

// Every request names who asks.
func (claude) asks(*Hook) []subAsker { return nil }

func (claude) ends(h *Hook) ending {
	return endsUsual(h)
}

func (claude) handed(h *Hook) string {
	if h.Ev == evAsk {
		return "t"
	}
	return "n"
}

// doing: its session file, one for each process: busy, idle, or waiting for a person, by whom an open menu
// of its own (/model) counts too and nobody is asked [measured 2.1.357].
func (claude) doing(h *Hook, id string, pid int) (string, int64) {
	c := *h
	c.RawSid = id
	s, ok := c.claudeStatus(pid)
	switch {
	case !ok || !s.mine:
		return "", 0
	case s.waitingFor == "permission prompt" || s.waitingFor == "input needed":
		return "waiting", s.at / 1000
	case s.clicks:
		return "waiting", s.at / 1000
	}
	return map[string]string{"busy": "running", "idle": "idle"}[s.status], s.at / 1000
}

func (claude) watch(h *Hook) Watch {
	pid, _ := agentPid()
	return Watch{Pid: pid, At: h.Start}
}

// helperAsks: a subagent's call may ask.
func (h *Hook) helperAsks() {
	w := h.agent().watch(h)
	if len(h.Links) == 0 || w.Pid == 0 {
		return
	}
	h.claudeAgent()
	h.mayAsk("t", w)
}

// sees: its session file.
func (claude) sees(*Hook) basis { return byForm }

// window looks at the session file, which says that a window stands and since when, not whose
// it is, and changes nothing as one window comes up in the place of another [measured 2.1.357]. So a
// window that came up after the call asked is its own; one that stood before is another's as long as
// one is known that waits there, the session's own (ownWindow) or another subagent's. The
// subagent's transcript says when the call has its result.
func (claude) window(h *Hook, w *Watch) window {
	done := h.claudeResult(w)
	// Closely at first: the app hears of the wait from the terminal too, and must know within a second
	// that a subagent asks.
	soon, every := testSeconds("HW_EVERY", 0.1), testSeconds("HW_EVERY", 0.3)
	behind := testSeconds("HW_BEHIND", 5)
	key, _ := h.session()
	start := time.Now()
	var free time.Time // since when no other request is known for the window that stands
	return window{first: testSeconds("HW_FIRST", 30), misses: 2, lost: 5, over: done, kind: "claude_seen", match: "t",
		every: func(age time.Duration) time.Duration {
			if age < 5*time.Second {
				return soon
			}
			return every
		},
		look: func(told bool) see {
			s, ok := h.claudeStatus(w.Pid)
			stood := s.at < (w.At-1)*1000
			asks := s.waitingFor == "permission prompt" || (s.waitingFor == "input needed" && h.Tool == "AskUserQuestion")
			switch {
			case !ok || !s.mine:
				// Claude Code ended, or shows another session now.
				return seeLost
			case s.waiting && !asks && !told:
				// A question of the session stands, for as long as it takes; this one may wait behind it.
				free = time.Time{}
				return seeOther
			case !s.waiting || !asks || (told && done()):
				free = time.Time{}
				return seeNone
			case told:
				return seeMine
			case !w.long() && (h.ownWindow(s) || (stood && len(h.subWaits(key)) > 0)):
				free = time.Time{}
				return seeOther
			case !stood:
				return seeMine
			}
			if free.IsZero() {
				free = time.Now()
			}
			if time.Since(start) >= behind && time.Since(free) >= min(behind, time.Second) {
				return seeMine
			}
			return seeMaybe
		}}
}

// long tells whether the request waits longer than a call may be hidden behind another's window. Nothing
// shows that the other was allowed, and one that runs on (a server) would hide for good who asks behind it:
// a request too many is better then than one nobody hears of.
func (w *Watch) long() bool { return time.Since(time.Unix(w.At, 0)) >= testSeconds("HW_STUCK", 60) }

// claudeResult tells when the call that asks has its result, one that was refused too, which no hook
// tells. The request does not name its call: the subagent's transcript has it, with the same input.
// What it finds is kept in w.
func (h *Hook) claudeResult(w *Watch) func() bool {
	done := false
	result := func() bool {
		s, _ := w.grown()
		sys.Lines(s, func(l string) {
			done = done || (w.Asked != "" && strings.Contains(l, "\"tool_result\"") && strings.Contains(l, "\""+w.Asked+"\""))
		})
		return done
	}
	dir, ok := strings.CutSuffix(inputFile(h.TPath), ".jsonl")
	if w.File != "" || !ok || h.SubID == "" {
		return result
	}
	w.File = filepath.Join(dir, "subagents", "agent-"+h.SubID+".jsonl")
	input := func(ls []jsonx.Line, pre string) string {
		var b strings.Builder
		for _, l := range ls {
			if p, ok := strings.CutPrefix(l.P, pre); ok && l.T != 'j' {
				b.WriteString(p + "\t" + string(l.T) + "\t" + l.V + "\n")
			}
		}
		return b.String()
	}
	asks := input(h.facts(), "tool_input.")
	id := ""
	var s string
	s, w.Off = lastOf(w.File)
	sys.Lines(s, func(l string) {
		switch {
		case strings.Contains(l, "\"tool_result\"") && id != "" && strings.Contains(l, id):
			id = ""
		case strings.Contains(l, "\"tool_use\""):
			ls := jsonx.Facts(l)
			m := jsonx.Map(ls)
			for k := 0; ; k++ {
				p := "message.content." + strconv.Itoa(k) + "."
				if m[p+"type"].P == "" {
					break
				}
				if m[p+"type"].V == "tool_use" && m[p+"name"].V == h.Tool && input(ls, p+"input.") == asks {
					id = m[p+"id"].V
				}
			}
		}
	})
	if asks != "" && wire.IsID(id) {
		w.Asked = id
	}
	return result
}

// ownWindow tells whether the window that Claude Code recorded is one of the session itself: a hook of
// it waits, and saw it, or ended while it stood (claudeWindow), until its call or its turn is over
// (ownWindowOver). One that began just now has not looked yet.
func (h *Hook) ownWindow(s claudeStatus) bool {
	if own := strings.Fields(sys.Line(h.run(h.Sid+".ownwin"), 1)); len(own) == 2 {
		// Not seen yet as the hook ended: the one that came up with it.
		at, _ := sys.Uint(own[1])
		if own[0] == s.wat || (own[0] == "0" && s.at >= (at-1)*1000 && s.at <= (at+3)*1000) {
			return true
		}
	}
	fs, _ := filepath.Glob(h.run("perm." + h.Sid + ".*"))
	for _, f := range fs {
		pid, ok := sys.Uint(f[strings.LastIndexByte(f, '.')+1:])
		if !ok || !sys.Alive(int(pid)) {
			continue
		}
		m, _ := sys.Head(f, 1024)
		saw := sys.LineOf(m, 1)
		if a, _ := sys.Age(f); (saw == s.wat && sys.LineOf(m, 2) == "") || (saw == "" && a < 3*time.Second) {
			return true
		}
	}
	return false
}

// ownWindowOver: a window of the session that outlived its hook is over with its call or its turn.
func (h *Hook) ownWindowOver() {
	switch h.Ev {
	case evToolEnd, evToolFail, evStop, evFail, evPrompt:
		if h.AgentID == "" {
			_ = sys.Remove(h.run(h.Sid + ".ownwin"))
		}
	}
}

// --- its events ---------------------------------------------------------------------------------

// claudeFields are what an event in Claude Code's format has; OpenCode's plugin writes it too.
const claudeFields = "hook_event_name notification_type tool_name tool_input.command tool_input.file_path tool_input.url " +
	"tool_input.description tool_input.questions.0.question session_id cwd message last_assistant_message " +
	"error error_details error_code error_status error_reset transcript_path context_tokens model " +
	"to_model effort prompt source stop_hook_active is_interrupt agent_id tool_use_id prompt_id " +
	"permission_mode agent_type agent_name agent_background parent_agent_id reason request_id " +
	"parent_session_id message_id title tool_response.backgroundTaskId tool_response.backgroundOutputPath"

func (claude) reads() []string { return strings.Fields(claudeFields) }

func (claude) event(h *Hook) event { return usualEvents[h.Event] }

func (claude) begins(*Hook) bool                        { return true }
func (claude) input(_ []string, stdin io.Reader) string { return readInput(stdin) }

// foreign: another agent that was given Claude Code's hooks, as Grok Build takes them from Claude Code's
// settings, has its own from us: these do nothing there, or it would tell all twice.
func (claude) foreign() bool {
	return os.Getenv("COPILOT_CLI") == "1" || os.Getenv("GROK_HOOK_EVENT") != ""
}

func (claude) prompts(h *Hook) prompting {
	if h.Ev == evAsk || h.Ev == evNotice || (h.Ev == evToolStart && h.Tool == "AskUserQuestion") {
		return isPrompt
	}
	return noPrompt
}

func (claude) early(*Hook) reach { return reachAll }

func (claude) enter(h *Hook) bool {
	h.takeTasks(h.facts())
	h.idleMates()
	if h.Ev == evSubStart || h.Ev == evSubStop {
		h.claudeAgent()
	}
	return true
}

// idleMates takes the teammates out of the work that is left when all have gone idle.
func (h *Hook) idleMates() {
	mate := func(t bgTask) bool { return t.Type == "teammate" }
	if !slices.ContainsFunc(h.BG, mate) || !h.teamRests() {
		return
	}
	for _, t := range h.BG {
		if mate(t) {
			h.Resting = append(h.Resting, strconv.Itoa(t.K))
		}
	}
	h.BG = slices.DeleteFunc(h.BG, mate)
}

// teamRests: every teammate has gone idle, so none will wake the agent. The team's file says so (isActive;
// Claude Code "updates them as teammates join, go idle, or leave", its documentation of agent teams).
func (h *Hook) teamRests() bool {
	if len(h.RawSid) < 8 {
		return false
	}
	s, _ := sys.Head(filepath.Join(usage.AccountOf("claude").Dir, "teams", "session-"+h.RawSid[:8], "config.json"), 1<<20)
	mates, idle := map[int]bool{}, map[int]bool{}
	for _, l := range jsonx.Facts(s) {
		if k, f, ok := indexed(l.P, "members"); ok {
			switch f {
			case "agentType":
				if l.V == "team-lead" {
					mates[k] = false
				}
			case "agentId":
				if _, told := mates[k]; !told {
					mates[k] = true
				}
			case "isActive":
				idle[k] = l.V == "false"
			}
		}
	}
	n := 0
	for k, mate := range mates {
		if mate {
			n++
			if !idle[k] {
				return false
			}
		}
	}
	return n > 0
}

// claudeAgent names a Claude Code subagent: the description its call gave, which Claude
// Code keeps beside the transcript, and whether that call put it in the background.
func (h *Hook) claudeAgent() {
	f := inputFile(h.TPath)
	dir, ok := strings.CutSuffix(f, ".jsonl")
	if !ok || h.SubID == "" {
		return
	}
	s, _ := sys.Head(filepath.Join(dir, "subagents", "agent-"+h.SubID+".meta.json"), 65536)
	g := jsonx.GetMap(s, "description", "toolUseId")
	first(&h.SubName, g["description"])
	call := g["toolUseId"]
	if !wire.IsID(call) {
		return
	}
	s, cut, _ := sys.Tail(f, tailMax)
	if cut {
		_, s, _ = strings.Cut(s, "\n")
	}
	sys.Lines(s, func(l string) {
		if k := strings.Index(l, "\"id\":\""+call+"\""); k >= 0 && strings.Contains(l, "\"type\":\"tool_use\"") {
			h.SubBg = strconv.FormatBool(strings.Contains(l[k:], "\"run_in_background\":true"))
		}
	})
}

func (claude) on(h *Hook) {
	in := &h.In
	h.ownWindowOver()
	switch h.Ev {
	case evAsk, evToolStart, evToolEnd, evToolFail:
		h.goesOn()
	}
	switch h.Ev {
	case evAsk:
		if h.AgentID == "" || h.Mode == "signal" {
			h.permission("claude_perm", "shared")
			return
		}
		h.MsgF = "approve " + h.Tool + ": " + in.Detail
		if h.Tool == "AskUserQuestion" {
			h.MsgF = in.Question
		}
		h.helperAsks()
	case evEnd:
		h.bgHandOut()
		h.modelHandOut()
		h.sessionEnd()
	case evToolStart:
		if h.Tool != "AskUserQuestion" || h.AgentID != "" {
			return
		}
		h.MsgF = in.Question
		h.printState("waiting", "")
		// PermissionRequest reports the same question, decidable: it goes first. This one is
		// the safety net for a question without one.
		h.ask(byForm, "claude_askpre")
		if len(h.Links) > 0 {
			h.later(Job{Kind: "askpre", N: h.confSecs("ask_delay")})
		}
	case evNotice:
		defer h.sendState(stNotified, nil)
		switch h.NType {
		case "permission_prompt":
			// PermissionRequest reported most of them.
			h.untold()
		case "idle_prompt":
			if h.turnOpen() {
				h.idleAlert()
			}
		case "elicitation_dialog", "elicitation_url_dialog", "agent_needs_input":
			// agent_needs_input: another session of the user's needs input, or auto mode opened a menu here.
			what, pid := h.claudeStands()
			other := h.NType == "agent_needs_input" && !strings.HasPrefix(what, "dialog open ")
			if !other {
				h.printState("waiting", "")
			}
			h.MsgF = h.Last
			h.ask(byForm, "claude_notif", wire.Param{K: "ntype", V: h.NType})
			if !other {
				h.keepAlert(h.Rid, "n")
				if what != "" {
					h.goesWith(what, pid)
				}
			}
			h.alert("question")
		}
	case evPrompt:
		h.turnBegins()
		h.usageReport()
		h.printState("running", "")
		h.turnGoes(h.Prompt)
	case evToolEnd, evToolFail:
		// Esc during a tool call: the turn is over. Not when a subagent's tool was
		// interrupted: the main session's wait goes on.
		if h.Ev == evToolFail && in.Interrupt && h.AgentID == "" {
			h.interrupted()
			return
		}
		h.noteTool()
		h.keepOutput(in.BgTask, in.BgFile)
		// Context grows with each tool call; look again every 20 seconds at most.
		ut := h.run(h.Sid + ".ut")
		if t, ok := sys.Uint(sys.Line(ut, 1)); !ok || h.Now-t >= 20 || t > h.Now {
			_ = sys.Write(ut, itoa(h.Now)+"\n")
			h.usageReport()
		}
		h.printRunning()
	case evStart, evCompact, evSwitch:
		told := h.usageReport()
		h.printUsage()
		switch h.Ev {
		case evStart:
			h.bgHandIn()
			h.ensureCLI()
			h.sessBegins()
			h.sessModel()
		case evSwitch:
			// The new model is told with the context, or alone.
			if !told {
				h.usageSend("", "", "", "")
			}
			h.sessModel()
		}
	case evStop:
		// A subagent's own Stop (agent_id) ends no turn of the session: its SubagentStop tells
		// of it. No done, state or record.
		if h.AgentID != "" {
			return
		}
		h.noteTurn()
		h.stopFlow()
		h.sessTurn("idle", "")
	case evCancel:
		// Interrupt (2.1.335): a person, another session or a hook stopped the turn, also before its first word. One
		// that comes after the next prompt is of the turn before.
		if h.AgentID == "" && !h.turnOther() {
			h.interrupted()
			h.turnCleanup()
		}
	case evFail:
		// As its Stop.
		if h.AgentID != "" {
			return
		}
		h.noteTurn()
		h.failed(h.told(claudeCodes...), h.Last)
		h.usageReport()
		h.printState("error", "")
		h.turnClose()
		h.sessTurn("idle", "")
	}
}

// --- its answers --------------------------------------------------------------------------------

func (claude) waitKey() string                             { return "claude_wait" }
func (claude) undecided(*Hook) string                      { return "" }
func (claude) sequences() bool                             { return true }
func (claude) others(*Hook, string) (ids, settle []string) { return nil, nil }
func (claude) cut() string                                 { return "gone" }

func (claude) questions() askFields {
	return askFields{path: "tool_input.questions", q: "question", label: "label", free: true, object: true}
}

// shown: its session file tells of the window (claudeWindow).
func (claude) shown(h *Hook, pid int, _ string) standing {
	w := &claudeWindow{h: h, pid: pid}
	w.setMark()
	return w
}

// A reason the user typed, wrapped as Claude Code reads a user's rejection: a bare
// reason is read as script output and ignored [measured].
const claudeDeny = "The user doesn't want to proceed with this tool use. The tool use was rejected (eg. if it was a file edit, the new_string was NOT written to the file). To tell you how to proceed, the user said:\\n"

func (claude) give(h *Hook, c choice) string {
	switch c.act {
	case "allow":
		return h.permissionOutput(field("behavior", "allow"))
	case "deny":
		return h.permissionOutput(field("behavior", "deny") + "," + field("message", denied))
	case "allow_scope":
		if s := jsonx.RawSpan(h.input, "permission_suggestions."+strconv.Itoa(c.orig)); s != "" {
			return h.permissionOutput(field("behavior", "allow") + ",\"updatedPermissions\":[" + s + "]")
		}
	case "deny_reason", "plan_refine":
		return h.permissionOutput(field("behavior", "deny") + "," + field("message", claudeDeny+c.reason))
	case "answer":
		if s := jsonx.RawSpan(h.input, "tool_input.questions"); s != "" && c.answers != "" {
			return h.permissionOutput(field("behavior", "allow") + ",\"updatedInput\":{\"questions\":" + s + ",\"answers\":" + c.answers + "}")
		}
	case "plan_approve":
		if s := jsonx.RawSpan(h.input, "tool_input"); s != "" {
			if c.mode == "accept_edits" {
				s += ",\"updatedPermissions\":[{\"type\":\"setMode\",\"mode\":\"acceptEdits\",\"destination\":\"session\"}]"
			}
			return h.permissionOutput(field("behavior", "allow") + ",\"updatedInput\":" + s)
		}
	}
	return ""
}

// --- what is known of its sessions ---------------------------------------------------------------

func (claude) version(h *Hook) (v, src string)          { return lastVersion(h.recTail(), false), "transcript" }
func (claude) config() (name, usual string)             { return "CLAUDE_CONFIG_DIR", "" }
func (claude) mode(h *Hook) string                      { return h.PMode }
func (claude) used(h *Hook) (u *usageLine, cost string) { return h.claudeUsage(), "" }
func (claude) startedBy(h *Hook) (report string)        { return h.startedUsual() }
func (claude) speaks() bool                             { return true }

// endedBy: the record names who gave the prompt that the turn began with (origin.kind: human, task-notification)
// [measured 2.1.358], which the prompt's text at its start can only suggest.
func (claude) endedBy(h *Hook) {
	if !wire.IsID(h.Tid) {
		return
	}
	kind := ""
	sys.Lines(h.recTail(), func(l string) {
		if kind != "" || !strings.Contains(l, "\"promptId\":\""+h.Tid+"\"") {
			return
		}
		if g := jsonx.GetMap(l, "type", "promptId", "origin.kind"); g["type"] == "user" && g["promptId"] == h.Tid {
			kind = g["origin.kind"]
		}
	})
	switch {
	case kind == "human":
		h.TurnBy = "user"
	case kind == "task-notification" && (h.TurnBy == "" || h.TurnBy == "user"):
		h.TurnBy = "task"
	}
}

// claudeCodes: "API Error: 402 ...", "API Error: Request rejected (429) ...", "API Error: ... (ECONNREFUSED)", and
// a service's answer after its status [measured 2.1.355].
var claudeCodes = []*regexp.Regexp{
	regexp.MustCompile(`(?m)^API Error: (?:Request rejected \()?(?P<status>[45][0-9]{2})\b`),
	regexp.MustCompile(`(?m)^API Error: .*\((?P<code>E[A-Z_]{3,})\)`),
	regexp.MustCompile(`(?m)^(?P<status>[45][0-9]{2}) \{"type":"error","error":\{"type":"(?P<code>[a-z_]+)"`),
}

func (claude) lists() (tasks, schedules string)                 { return "background_tasks", "session_crons" }
func (claude) doneWait() int64                                  { return 3 }
func (claude) opens(string) (turn string, is bool)              { return "", false }
func (claude) verdict(string, string, int64, int64) turnVerdict { return turnVerdict{} }
func (claude) records(*Hook, string) bool                       { return true }
func (claude) served() bool                                     { return false }

func (claude) model(h *Hook) (m, e string) {
	pick(&m, &e, h.In.Model, h.In.Effort)
	before, since := h.claudeRecord()
	om, oe, _ := claudeModel(before)
	tm, te, set := claudeModel(since)
	if m == "" && tm == "" && om == "" {
		// No request and no /model in the record yet: what the session was last told to run.
		m, set = h.toldModel()
	}
	if m == "" {
		// No model in the input: the transcript's last word on it, and its effort.
		m = tm
		first(&e, te)
		first(&m, om)
	}
	// SessionStart and PostModelSwitch name the model just set: an effort set since this
	// process began goes on with it, else it has the one Claude Code starts it with, then
	// the transcript's, of the same model only (a session without a transcript is new).
	first(&e, set)
	if e == "" && m != "" {
		e = claudeEffort(m, h.DirV)
	}
	if sameModel(m, tm) {
		first(&e, te)
	}
	if sameModel(m, om) {
		first(&e, oe)
	}
	h.keepModel(m, e)
	return m, e
}

func (claude) title(h *Hook) string {
	return lastNamed(inputFile(h.TPath), "\"type\":\"ai-title\"", "aiTitle")
}

func (claude) usedIn() func(h *Hook, dir, sid, file string) (*usageLine, string) {
	return func(h *Hook, _, sid, file string) (*usageLine, string) {
		n, model, ok := usage.Claude(file)
		if !ok {
			return nil, ""
		}
		u := &usageLine{ctx: n, src: "transcript"}
		u.claudeWin(model, sys.Line(h.run(sidKey(sid)+".win"), 1))
		return u, ""
	}
}

// joins: a report with another prompt_id starts a turn, because the open one ended without a hook (Esc runs
// none [measured]).
func (claude) joins(id, was string) bool { return id == "" || was == "" || id == was }

func (claude) probe() *probe {
	var signedIn func() bool
	return &probe{
		login: ".credentials.json",
		at: func(e event) (ask, heal bool) {
			switch e {
			case evStop, evFail:
				return true, false
			case evStart, evPrompt, evToolEnd, evToolFail, evCompact, evSwitch:
				return true, true
			}
			return false, false
		},
		start: func(h *Hook, exe string, t *talk) (*exec.Cmd, error) {
			t.say = "{\"type\":\"control_request\",\"request_id\":\"1\",\"request\":{\"subtype\":\"get_usage\",\"skip_behaviors\":true}}\n"
			t.is = func(l string) bool { return strings.Contains(l, "\"type\":\"control_response\"") }
			// "Exits with code 0 if logged in, 1 if not" (its documentation, CLI reference).
			signedIn = func() bool {
				c, err := probeCmd(h, exe, "auth", "status")
				if err != nil {
					return true
				}
				t := &talk{limit: 10 * time.Second}
				return !t.run(c) || c.ProcessState == nil || c.ProcessState.ExitCode() != 1
			}
			return probeCmd(h, exe, "-p", "--input-format", "stream-json", "--output-format", "stream-json", "--verbose", "--safe-mode",
				"--strict-mcp-config", "--no-session-persistence", "--include-hook-events")
		},
		read: func(h *Hook, t *talk, ended bool) (usage.Report, string) {
			return t.line(h, ended, func(line string, at int64) (usage.Report, string) { return usage.ClaudeAnswer(line, signedIn, at) })
		},
	}
}

// speaks7501: Claude Code 2.1.295+ reports itself through OSC 7501, and SimpleTerm then
// follows that. It drops a hook's OSC 7501, so the hook writes a pause as one more OSC 9
// value after the state (if/terminal-signals-bg). A guess from the environment and the
// transcript's version.
func (h *Hook) speaks7501() bool {
	if os.Getenv("TMUX") != "" || os.Getenv("STY") != "" {
		return false
	}
	switch strings.ToLower(os.Getenv("CLAUDE_CODE_DISABLE_TERMINAL_TITLE")) {
	case "", "0", "false":
	default:
		return false
	}
	f := inputFile(h.TPath)
	if f == "" {
		return false
	}
	s, cut, _ := sys.Tail(f, 65536)
	v := strings.Split(lastVersion(s, cut), ".")
	if len(v) < 3 {
		return false
	}
	var n [3]int
	for k := range n {
		var err error
		if n[k], err = strconv.Atoi(v[k]); err != nil {
			return false
		}
	}
	return n[0] > 2 || (n[0] == 2 && (n[1] > 1 || (n[1] == 1 && n[2] >= 295)))
}

func (h *Hook) askLater(j *Job) {
	time.Sleep(time.Duration(j.N) * time.Second)
	if !h.askOnce() {
		return
	}
	h.keepAlert(h.Rid, "c "+h.ToolUseID)
	h.deliver(&Job{Ev: h.newEvent("question", h.Rid), Scope: "all", Hold: h.holdRelays("question", h.Rid)})
}

func (claude) work(h *Hook, j *Job) {
	switch j.Kind {
	case "askpre":
		h.askLater(j)
	case "stands":
		h.standsYet(j)
	}
}

func (claude) signals(h *Hook) bool { return h.speaks7501() }
