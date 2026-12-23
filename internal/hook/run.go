package hook

import (
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/AhMunGa/simpleterm-agent-hooks/internal/ctl"
	"github.com/AhMunGa/simpleterm-agent-hooks/internal/fault"
	"github.com/AhMunGa/simpleterm-agent-hooks/internal/jsonx"
	"github.com/AhMunGa/simpleterm-agent-hooks/internal/sys"
	"github.com/AhMunGa/simpleterm-agent-hooks/internal/tabid"
	"github.com/AhMunGa/simpleterm-agent-hooks/internal/wire"
)

var apps = map[string]string{"claude": "claude-code", "codex": "codex", "codex-notify": "codex", "agy": "antigravity",
	"grok": "grok-build", "opencode": "opencode", "copilot": "copilot-cli", "notify": "script", "ask": "script"}

// New is a run for an agent; nil for one that is not known or without a home folder.
func New(agent, mode string) *Hook {
	home := sys.Home()
	if home == "" || apps[agent] == "" {
		return nil
	}
	h := &Hook{Agent: agent, Mode: mode, StDir: filepath.Join(home, ".simpleterm"), T0: time.Now(), Rid: wire.RandHex(8)}
	if agent == "claude" {
		// Grok Build runs Claude Code plugins' hooks: it sets GROK_HOOK_EVENT. GitHub Copilot
		// CLI loads a Claude Code plugin given to it (--plugin-dir): it sets COPILOT_CLI=1,
		// and then this is Copilot, never a Claude Code wait.
		if os.Getenv("COPILOT_CLI") == "1" {
			h.Agent, h.Mode = "copilot", ""
		} else if os.Getenv("GROK_HOOK_EVENT") != "" {
			h.Agent = "grok"
		}
	}
	h.App = apps[h.Agent]
	h.Now = h.T0.Unix()
	h.TS = h.Now
	if r := sys.TestEnv("RID"); r != "" {
		h.Rid = r
	}
	h.TS, h.Now = testInt("TS", h.TS), testInt("NOW", h.Now)
	h.Start = h.Now
	return h
}

// Skip is a hook whose plugin needs a newer program (hook <agent>@<version>): it reads the
// event to its end, so the agent's write does not fail, and prints only the answer Antigravity
// gets from every run (allow leaves a tool call to its own policy). No alert, record or decision.
func Skip(agent, mode string, stdin io.Reader) {
	h := &Hook{Agent: agent, Mode: mode}
	h.guard()
	// Codex's notify passes its event as an argument and may leave standard input open.
	if agent != "codex-notify" {
		_ = readInput(stdin)
	}
	h.agyDefault()
}

// Run is a hook: simpleterm-hook hook <agent> [event]. It prints only what the agent
// defines and never fails.
func Run(agent, mode string, args []string, stdin io.Reader) {
	h := New(agent, mode)
	if h == nil {
		Skip(agent, mode, stdin)
		return
	}
	h.guard()
	defer h.finish()
	// Copilot runs postToolUse after every tool call, for nothing but ending a kept wait.
	if h.Agent == "copilot" && h.Mode == "postToolUse" && !hasWaits(h.runDir(), "copilot") {
		_, _ = io.Copy(io.Discard, stdin)
		return
	}
	// Before anything else, but not for a Copilot CLI that another agent's session ran (ours).
	if h.Agent == "copilot" && h.Mode == "sessionEnd" && h.look().Origin().Under == "" {
		copilotClear()
	}
	if h.Agent == "codex-notify" {
		if len(args) > 0 && len(args[len(args)-1]) <= maxInput {
			h.input = args[len(args)-1]
		}
	} else {
		h.input = readInput(stdin)
	}
	// A usage ask runs the agent with SIMPLETERM_PROBE=1: hooks it runs do nothing, or the
	// ask would make sessions and alerts of its own.
	if os.Getenv("SIMPLETERM_PROBE") == "1" {
		return
	}
	h.parse()
	if !h.ours() {
		return
	}
	h.refreshLinks()
	// Nothing to do without a link or a SimpleTerm session. An OpenCode session that a
	// SimpleTerm TUI names is recorded with no link either (if/session-record#opencode2).
	if len(h.Links) == 0 && os.Getenv("SIMPLETERM") != "1" && (h.Agent != "opencode" || !h.OC.St) {
		// But the app takes its tunnel's file with it, and for a day after it looked at this
		// host's usage the cache is kept up at turn ends (if/usage-cache#active).
		switch {
		case h.AgentID != "" || !h.usageActive():
		case h.Event == "Stop" || h.Event == "StopFailure":
			if !h.titleReply() {
				h.usageReport()
			}
		default:
			// A heal (usageAsk).
			h.usageAsk()
		}
		return
	}
	// Where it cannot be made the states still go to the screen.
	_ = sys.MkPrivate(h.StDir, h.runDir())
	if h.Agent == "opencode" {
		// The plugin runs this program from the server process of the session (ctl/owner.go).
		ctl.NoteServer(h.RawSid, os.Getppid())
	}
	h.handle()
}

// ours tells whether this run is reported (AhMunGa/simple-term#1590). An agent that another
// agent's session started (a command it ran, its MCP server) has that session's environment and
// terminal, and nobody at a prompt of its own: nothing of it is sent, recorded or waited for. So
// for a session started as another's worker in a pane or tab of its own (subordinate), where the
// process table shows no agent above it, but for one whose bell the user switched on (belled). A run of one prompt (claude -p, codex exec, ...) is
// reported, but asks nobody: no one answers at its prompt, and a wait would only hold it up. A
// sub-agent of a session (agent_id) runs in the session's own process and is the session's; so is
// what it asks, for its window stands on the session's screen (if/event-v2-turn#sub). What the
// process table cannot tell is reported.
func (h *Hook) ours() bool {
	why := ""
	if subordinate() && !h.belled() {
		why = "subordinate"
	} else if o := h.look().Origin(); o.Under != "" {
		why = "nested under=" + o.Under
	} else if o.Headless && h.asks() {
		why = "headless"
	} else {
		return true
	}
	// A request it would have sent (not every tool call of Antigravity CLI's).
	if h.asks() && (h.Agent != "agy" || h.Tool == "ask_question") {
		h.log("skip "+why, h.Event)
	}
	return false
}

// subordinate tells whether whoever started this session marked it as another session's worker:
// SIMPLETERM_SUBAGENT=1, or a team's name in SIMPLETERM_TEAM. It runs in a pane or tab of its
// own and reports to the one that started it, not to a person.
func subordinate() bool {
	return os.Getenv("SIMPLETERM_SUBAGENT") == "1" || os.Getenv("SIMPLETERM_TEAM") != ""
}

// belled tells whether the user chose this session in the app, by its bell or by writing to it: it
// has a line that lets something through (if/session-alerts-file).
func (h *Hook) belled() bool {
	h.alertSession()
	h.Al.Mk = h.alertMarker()
	h.alertLevel(false, false, false)
	return h.Al.Found != "-" && h.Al.Found != "none"
}

// asks tells whether the event asks the person at the agent's prompt (a permission, a question,
// a form, a plan to review, the agent waiting for input) or keeps what a later one asks
// (Antigravity's plan, Copilot CLI's question).
func (h *Hook) asks() bool {
	switch h.Agent + ":" + h.Event {
	case "claude:PermissionRequest", "codex:PermissionRequest", "opencode:PermissionRequest", "claude:Notification",
		"grok:Notification", "copilot:notification", "opencode:Notification", "opencode:Form", "agy:PreToolUse", "agy:PostToolUse":
		return true
	case "claude:PreToolUse":
		return h.Tool == "AskUserQuestion"
	case "copilot:preToolUse":
		return h.Tool == "exit_plan_mode" || h.Tool == "ask_user"
	}
	return false
}

// finish ends the run: Antigravity's answer, the background work, the log.
func (h *Hook) finish() {
	h.agyDefault()
	h.flush()
	h.trimLog()
}

// inline does the sends of this run before it ends: the agent is exiting and may take its
// hooks' children with it (measured with Copilot -p).
func (h *Hook) inline() {
	jobs := h.jobs
	h.jobs = nil
	// A relay may hold a request for some seconds.
	h.allow(9 * time.Second)
	var wg sync.WaitGroup
	for k := range jobs {
		switch jobs[k].Kind {
		case "send", "state", "results":
			jobs[k].H.leaving = true
			wg.Go(jobs[k].do)
		default:
			h.jobs = append(h.jobs, jobs[k])
		}
	}
	wg.Wait()
}

// once is true for the first delivery of an event within 30 seconds: a copy of the plugin
// configured another way runs the same hook again, with the same timestamp.
func (h *Hook) once(key string) bool {
	if sys.Take(h.run("dd."+key), itoa(h.Now)+"\n", func(f string) bool {
		t, ok := sys.Uint(sys.Line(f, 1))
		return ok && h.Now-t > 30
	}) {
		return true
	}
	h.log("duplicate", h.Event)
	return false
}

// askOnce: Claude Code reports one AskUserQuestion twice (PreToolUse, PermissionRequest).
func (h *Hook) askOnce() bool {
	q := h.In.Question
	first(&q, h.In.Desc)
	return h.once("q." + wire.Key(h.Sid+"|"+q))
}

func (h *Hook) askLater(j *Job) {
	time.Sleep(time.Duration(j.N) * time.Second)
	if !h.askOnce() {
		return
	}
	h.keepAlert(h.Rid, "c "+h.ToolUseID)
	h.deliver(&Job{Ev: h.newEvent("question", h.Rid), Scope: "all", Hold: h.holdRelays("question", h.Rid)})
}

// copilotClear: Copilot CLI writes no OSC 7501 clear when it ends (1.0.109), and the app
// would keep its agent session until a shell prompt. Only in a SimpleTerm session outside
// tmux, screen and herdr, where a clear could end another pane's agent. (Zellij 0.46.1 keeps
// each pane's own state, measured: the clear ends this pane's.)
func copilotClear() {
	if os.Getenv("SIMPLETERM") != "1" || os.Getenv("TMUX")+os.Getenv("STY")+os.Getenv("HERDR_ENV") != "" {
		return
	}
	if t, err := sys.Terminal(); err == nil {
		_, _ = t.WriteString("\x1b]7501;state=clear\x07")
		_ = t.Close()
	}
}

// keepFacts saves this event's values that a later event of the session needs.
func (h *Hook) keepFacts(prefix, name string, want ...string) {
	var b strings.Builder
	for _, l := range h.facts() {
		if hasAny(l.P, want...) && b.Len()+len(l.P)+len(l.V)+len(prefix)+4 <= 65536 {
			b.WriteString(prefix + l.P + "\t" + string(l.T) + "\t" + l.V + "\n")
		}
	}
	_ = sys.Replace(h.run(h.Sid+"."+name), b.String(), 0o600)
}

func (h *Hook) keptFacts(name string, age time.Duration) (out []jsonx.Line) {
	f := h.run(h.Sid + "." + name)
	if a, ok := sys.Age(f); !ok || a > age {
		return nil
	}
	s, _ := sys.Head(f, 65536)
	sys.Lines(s, func(l string) {
		if p := strings.SplitN(l, "\t", 3); len(p) == 3 && len(p[1]) == 1 {
			out = append(out, jsonx.Line{P: p[0], T: p[1][0], V: p[2]})
		}
	})
	return out
}

func (h *Hook) keptCall(name string) string {
	f := h.run(h.Sid + "." + name)
	if a, ok := sys.Age(f); ok && a < 10*time.Minute {
		if s, _ := sys.Head(f, 200); s != "" {
			return "c " + s
		}
	}
	return "n"
}

// sessTurn is the session's record at a turn's start (running, its prompt) or end.
func (h *Hook) sessTurn(state, prompt string) {
	if h.sessFile() == "" {
		return
	}
	h.common()
	if state == "running" {
		h.sessStart()
	} else {
		h.sessBeat(true)
	}
	h.sessWrite(state, prompt)
}

func (h *Hook) ask(kind string, extra ...wire.Param) {
	h.prep(append([]wire.Param{{K: "rkind", V: kind}, {K: "rid", V: h.Rid}}, extra...))
}

func (h *Hook) alert(ev string) { h.send(ev, h.Rid, "all", "", "") }

// turnOpen tells whether the session has a turn that began and whose end no hook told: Esc while
// the model writes runs none, and a hook can be killed.
func (h *Hook) turnOpen() bool { return sys.Line(h.run(h.Sid+".turn"), 4) == "open" }

// idleAlert is an idle_prompt that reminds of the turn which told no end (turnOpen), once: it
// closes that turn. Every other end was told as it came: a done (with turn.asks when it asks the
// user something), a pause, an error, an interrupt. A session where only the agent's own commands
// ran has no turn to remind of: Claude Code sends idle_prompt 60 s after a /model or /effort too
// [measured 2.1.354]. It needs no answer: a question to the tunnels only, never a relay push
// (needs-reply would let a question through, and the relay merges none).
func (h *Hook) idleAlert() {
	h.MsgF = h.Last
	h.prep(nil)
	h.send("question", h.Rid, "tunnel", "", "")
	h.turnEnded()
	h.turnClose()
}

// sessBegins: a session started or was resumed and rests: its state, with the model it starts on,
// before any prompt, so the app knows the session (and the one after a /clear) from then on. A
// compaction starts none, and one can run inside a turn.
func (h *Hook) sessBegins() {
	h.sessStart()
	if h.Src == "compact" {
		return
	}
	// The first prompt's hook was quicker than this one: the session does not rest.
	if st, err := sys.Stat(h.run(h.Sid + ".turn")); err == nil && st.ModTime().After(h.T0) {
		return
	}
	// A turn its last run left open (Esc, then the end) is over.
	h.turnClose()
	if f := h.sessFile(); f != "" && !sys.IsFile(f+".json") {
		h.sessTurn("idle", "")
	}
	// Whatever state its last run ended on.
	h.StForce = true
	h.sendState("idle", nil)
	h.StForce = false
}

// interrupted: Esc or Ctrl+C ended the turn; no Stop follows.
func (h *Hook) interrupted() {
	h.noteTurn()
	h.printState("idle", "")
	h.sendState("idle", h.turnParams("interrupt", "", false))
	h.turnClose()
	h.sessTurn("idle", "")
}

// inWorkspace tells whether a path is inside one of Antigravity's workspace folders. One
// with a .. part, or none given, counts as outside.
func (h *Hook) inWorkspace(esc string) bool {
	p := jsonx.Path(esc)
	if p == "" || has(strings.FieldsFunc(p, func(r rune) bool { return r == '/' || r == filepath.Separator }), "..") {
		return false
	}
	// (Windows: \x and C:x are not absolute, and not below the folder agy runs in either.)
	if !filepath.IsAbs(p) && !os.IsPathSeparator(p[0]) && filepath.VolumeName(p) == "" {
		return true
	}
	for _, w := range h.In.Workspaces {
		d := jsonx.Path(w)
		if r, err := filepath.Rel(d, p); d != "" && err == nil && r != ".." && !strings.HasPrefix(r, ".."+string(filepath.Separator)) {
			return true
		}
	}
	return false
}

func (h *Hook) handle() {
	key := h.Agent + ":" + h.Event
	late := false
	switch key {
	case "agy:PreInvocation":
		// It runs before every model call; only the first of a turn is its start. A later one
		// still ends the session's kept waits (the answer to ask_question) and heals the usage
		// entry (usageAsk).
		late = h.In.Invocation != "" && h.In.Invocation != "0"
		if late {
			h.callsOver(h.AwSid+"."+h.AwWho+".", false)
			h.usageAsk()
			if !hasWaits(h.runDir(), "agy."+h.AwSid) {
				return
			}
		}
	case "codex:PostModelRequest":
		if h.In.Status != "failed" {
			return
		}
	case "copilot:sessionEnd":
		if h.Mode == "" {
			copilotClear()
		}
	}
	switch h.Event {
	case "SessionEnd", "sessionEnd":
	case "SessionStart", "sessionStart", "UserPromptSubmit", "userPromptSubmitted", "PreInvocation":
		h.placeSeen(true)
	default:
		h.placeSeen(false)
	}
	// Before the sub-agent branches: a sub-agent's waits are kept under its own id.
	h.FP = wire.Key(h.Tool + "\t" + jsonx.Trim(h.In.Detail, 200, 800))
	h.waitEnds()
	if late || key == "opencode:FormEnd" || key == "opencode:ReqEnd" || (key == "copilot:postToolUse" && h.Mode == "postToolUse") {
		return
	}
	if h.Agent == "claude" || h.Agent == "grok" || h.Agent == "opencode" {
		h.takeTasks(h.facts())
	}
	if !h.subAgent() {
		return
	}
	// A done waits done_delay seconds in case another Stop hook keeps the agent going; any
	// later event of the main thread ends that wait. Not the events that send a done
	// themselves, a subagent's, or a screen change.
	switch h.Event {
	case "Stop", "agentStop":
		if h.Agent == "agy" {
			_ = os.Remove(h.run(h.Sid + ".pend"))
		}
	case "SessionEnd", "sessionEnd", "View":
	default:
		if h.AgentID == "" && h.SubID == "" {
			_ = os.Remove(h.run(h.Sid + ".pend"))
		}
	}
	// A later hook of a Codex session ends its open plan question: the session went on. Not
	// the Stop of Codex's title generation, and not a subagent's hook.
	if h.Agent == "codex" && h.AgentID == "" && !h.titleReply() && h.Event != "SessionEnd" {
		h.planMoved("terminal")
		if h.Event == "UserPromptSubmit" {
			h.planApproved()
		}
	}
	h.alertEarly()
	switch h.Event {
	case "View", "UserPromptSubmit", "userPromptSubmitted", "SessionStart", "sessionStart", "SessionEnd", "sessionEnd":
	default:
		h.sessBeat(false)
	}
	switch key {
	case "claude:PermissionRequest", "codex:PermissionRequest", "opencode:PermissionRequest":
		h.permission()
	case "claude:SubagentStart", "grok:SubagentStart", "copilot:subagentStart", "codex:SubagentStart", "opencode:SubagentStart":
		h.sendState("sub_start", nil)
	case "claude:SubagentStop", "grok:SubagentStop", "copilot:subagentStop", "codex:SubagentStop", "opencode:SubagentStop":
		h.sendState("sub_stop", nil)
	case "claude:SessionEnd", "grok:SessionEnd", "copilot:sessionEnd", "codex:SessionEnd":
		h.sessionEnd()
	case "codex-notify:notify":
		if h.In.Kind == "agent-turn-complete" && !hasAny(h.In.FirstInput, "Generate a concise, single-line task title") {
			h.MsgF = h.Last
			h.prep(nil)
			h.alert("done")
		}
	default:
		switch h.Agent {
		case "claude":
			h.claude()
		case "codex":
			h.codex()
		case "opencode":
			h.opencode()
		case "agy":
			h.agy()
		case "grok":
			h.grok()
		case "copilot":
			h.copilot()
		}
	}
}

func (h *Hook) permission() {
	in := &h.In
	if h.Mode == "signal" {
		// A subagent's may yet be settled with no window, and it raises no alert.
		if h.AgentID == "" {
			h.printState("waiting", "approve "+h.Tool+": "+in.Detail)
		}
		return
	}
	kind := map[string]string{"claude": "claude_perm", "codex": "codex_perm", "opencode": "oc_perm"}[h.Agent]
	if h.Agent == "claude" && h.AgentID != "" {
		h.MsgF = "approve " + h.Tool + ": " + in.Detail
		if h.Tool == "AskUserQuestion" {
			h.MsgF = in.Question
		}
		h.helperAsks()
		return
	}
	if h.Tool == "AskUserQuestion" {
		// The question's decidable report (if/hook-events#can): this one, not the PreToolUse
		// before it, which waits ask_delay seconds for it.
		h.MsgF = in.Question
		first(&h.MsgF, in.Desc)
		if !h.askOnce() {
			return
		}
		h.ask(kind)
		if len(h.Links) > 0 {
			h.wait("question", "shared")
		}
		return
	}
	d := in.Detail
	if h.Tool == "apply_patch" {
		d = in.Desc
		first(&d, "patch")
	}
	first(&d, in.Desc)
	h.MsgF = "approve " + h.Tool + ": " + d
	h.ask(kind)
	// Codex hides its prompt while the hook waits, a subagent's too.
	mode := "shared"
	if h.Agent == "codex" {
		mode = "hidden"
	}
	if len(h.Links) > 0 {
		h.wait("permission", mode)
	}
}

func (h *Hook) sessionEnd() {
	if h.Agent == "copilot" && h.Reason == "error" {
		if t, say, ok := h.copilotEnd(); ok {
			h.Last, h.TLast = "", ""
			h.failed(t, say)
		}
	}
	for _, e := range [...]string{".ownwin", ".cerr", ".fault", ".schedtasks", ".cronids", ".aw.sent"} {
		_ = os.Remove(h.run(h.Sid + e))
	}
	// A watch for a failed turn ends with a Copilot session. Codex keeps the children of
	// a hook that ended in time (measured), so the watch of its last turn reads on.
	if h.Agent != "codex" {
		_ = os.Remove(h.run(h.Sid + ".aw"))
	}
	h.bgHandOut()
	h.modelHandOut()
	// The record first: Codex gives this hook 3 seconds at most.
	h.sessEnd()
	h.placeLeft()
	if h.Agent == "codex" {
		h.planMoved("gone")
	}
	h.sendState("ended", nil)
	if h.Agent != "codex" {
		h.inline()
	}
}

func (h *Hook) newTurn(prompt string) {
	h.noteTurn()
	h.promptOrigin()
	h.turnMark()
	if h.Agent == "claude" {
		h.usageReport()
		h.printState("running", "")
	}
	h.spokenTo(tabid.Person)
	h.turnRuns()
	h.sessTurn("running", prompt)
}

// turnRuns sends the state of a turn that starts, though it is the one sent last: Claude Code,
// Codex, Copilot CLI and Antigravity CLI run no hook for a turn that Esc ended, and an app that
// saw it end by itself would show this one at rest.
func (h *Hook) turnRuns() {
	h.StForce = true
	h.sendState("running", nil)
	h.StForce = false
}

func (h *Hook) claude() {
	in := &h.In
	h.ownWindowOver()
	switch h.Event {
	case "PreToolUse":
		if h.Tool != "AskUserQuestion" || h.AgentID != "" {
			return
		}
		h.MsgF = in.Question
		h.printState("waiting", "")
		// PermissionRequest reports the same question, decidable: it goes first. This one is
		// the safety net for a question without one.
		h.ask("claude_askpre")
		if len(h.Links) > 0 {
			h.later(Job{Kind: "askpre", N: h.confSecs("ask_delay")})
		}
	case "Notification":
		// permission_prompt is ignored: PermissionRequest already reported that wait.
		switch h.NType {
		case "idle_prompt":
			if h.turnOpen() {
				h.idleAlert()
			}
		case "elicitation_dialog", "elicitation_url_dialog", "agent_needs_input":
			// agent_needs_input: another session of the user's needs input, not this one.
			other := h.NType == "agent_needs_input"
			if !other {
				h.printState("waiting", "")
			}
			h.MsgF = h.Last
			h.ask("claude_notif", wire.Param{K: "ntype", V: h.NType})
			if !other {
				h.keepAlert(h.Rid, "n")
			}
			h.alert("question")
		}
	case "UserPromptSubmit":
		h.newTurn(h.Prompt)
	case "PostToolUse", "PostToolUseFailure":
		// Esc during a tool call: the turn is over. Not when a subagent's tool was
		// interrupted: the main session's wait goes on.
		if h.Event == "PostToolUseFailure" && in.Interrupt && h.AgentID == "" {
			h.interrupted()
			return
		}
		h.noteTool()
		// Context grows with each tool call; look again every 20 seconds at most.
		ut := h.run(h.Sid + ".ut")
		if t, ok := sys.Uint(sys.Line(ut, 1)); !ok || h.Now-t >= 20 || t > h.Now {
			_ = sys.Write(ut, itoa(h.Now)+"\n")
			h.usageReport()
		}
		h.printRunning()
	case "SessionStart", "PostCompact", "PostModelSwitch":
		told := h.usageReport()
		h.printUsage()
		switch h.Event {
		case "SessionStart":
			h.bgHandIn()
			h.ensureCLI()
			h.sessBegins()
			h.sessModel()
		case "PostModelSwitch":
			// The new model is told with the context, or alone.
			if !told {
				h.usageSend("", "", "", "")
			}
			h.sessModel()
		}
	case "Stop":
		// A subagent's own Stop (agent_id) ends no turn of the session: its SubagentStop tells
		// of it. No done, state or record.
		if h.AgentID != "" {
			return
		}
		// A title's Stop writes nothing: a pause still on the screen keeps its mark.
		h.noteTurn()
		if h.titleReply() {
			return
		}
		h.stopFlow()
		h.sessTurn("idle", "")
	case "StopFailure":
		// As its Stop.
		if h.AgentID != "" {
			return
		}
		h.noteTurn()
		h.failed(h.told(), h.Last)
		h.usageReport()
		h.printState("error", "")
		h.turnClose()
		h.sessTurn("idle", "")
	}
}

func (h *Hook) codex() {
	rollout := inputFile(h.TPath)
	switch h.Event {
	case "SessionStart", "PostCompact":
		h.usageReport()
		if h.Event == "SessionStart" {
			h.sessStart()
			h.sessModel()
		}
	case "UserPromptSubmit":
		// The turn before ended on a failure still watched, with no hook: the state
		// comparison starts over, so this turn's running goes.
		if f := strings.Fields(sys.Line(h.run(h.Sid+".aw"), 1)); len(f) > 1 && f[1] != h.Tid {
			h.turnEnded()
		}
		h.newTurn(h.Prompt)
	case "PostModelRequest":
		if rollout != "" && wire.IsID(h.Tid) {
			h.failWatch("cx", rollout, h.Tid)
		}
	case "Stop":
		h.noteTurn()
		if h.titleReply() {
			return
		}
		if plan := h.codexPlan(rollout); plan != "" {
			// The turn ended on "Implement this plan?": a question, not a done; answered in
			// Codex's window.
			h.MsgF = plan
			h.ask("codex_plan", wire.Param{K: "plan", V: plan})
			h.alert("question")
			h.planOpen(plan)
			h.turnEnded()
			h.usageReport()
			h.turnCleanup()
		} else if rollout != "" && goalActive(rollout) {
			h.usageReport()
			h.TGoal = "active"
			h.sendState("background", h.turnParams("background", "", false))
			h.TGoal = ""
			h.goalLater(rollout)
			h.turnCleanup()
		} else {
			h.stopFlow()
		}
		h.sessTurn("idle", "")
	}
}

func (h *Hook) opencode() {
	switch h.Event {
	case "Form":
		// form.created (a question): an alert, answered in the terminal.
		h.MsgF = h.In.Question
		first(&h.MsgF, h.Last)
		h.ask("oc_form")
		h.keepAlert(h.Rid, "r "+h.ReqIn)
		h.alert("question")
	case "Notification":
		h.MsgF = h.Last
		h.prep(nil)
		h.alert("question")
	case "Stop":
		// Who started the turn is known only at its end: turn_by, from what the session's
		// inbox handed the execution. Without it, shells that were open at the last Stop do
		// not hold this one back.
		h.noteTurn()
		if b := h.In.TurnBy; b == "schedule" || b == "user" {
			h.PromptBy = b
			h.turnMark()
		}
		h.stopFlow()
		h.sessTurn("idle", "")
	case "UserPromptSubmit":
		h.noteTurn()
		h.PromptBy = "user"
		h.turnMark()
		h.spokenTo(tabid.Person)
		h.sendState("running", nil)
		h.sessTurn("running", "")
	case "View":
		// A TUI's screen shows the session now: its state once, though the same one went
		// last. An idle session at a pause gives none: idle would end the pause in the app.
		if v := h.In.View; v == "running" || (v == "idle" && !h.paused()) {
			h.StForce = true
			h.sendState(v, nil)
			h.StForce = false
		}
	case "StopFailure":
		h.noteTurn()
		if b := h.In.TurnBy; b == "schedule" || b == "user" {
			h.PromptBy = b
			h.turnMark()
		}
		h.failed(h.told(), h.Last)
		h.sessTurn("idle", "")
	case "StopCancelled":
		// The plugin's report of session.execution.interrupted for the session's own turn
		// (Esc): no succeeded follows. The turn ends as an interrupt, idle with turn.end
		// interrupt and no alert, as at Claude Code's Esc and Grok's StopCancelled.
		h.interrupted()
	}
}

func (h *Hook) agy() {
	in := &h.In
	switch h.Event {
	case "PreToolUse", "PostToolUse":
		if h.Tool == "write_file" && in.Feedback == "true" {
			// A plan for review (RequestFeedback): the Stop that ends this turn is its review.
			h.keepFacts("plan.", "agyplan", "toolCall.", "stepIdx")
			return
		}
		if h.Event != "PreToolUse" {
			return
		}
		switch h.Tool {
		case "ask_question":
			if h.SubID != "" {
				return
			}
			h.MsgF = in.Question
			h.ask("agy_ask")
			h.keepAlert(h.Rid, "n")
			h.alert("question")
		case "run_command", "write_file", "edit_file", "read_file", "call_mcp_tool":
			// This hook runs before every call, before agy's permission policy: only with
			// agy_wait > 0 (opt-in), and then only when no tunnel answers (an app that is
			// connected sees agy's own prompt), does a request go out and wait. Else the pane is
			// looked at for the window (agyCall). agy asks before a read only outside the
			// workspace.
			if len(h.Links) == 0 || (h.Tool == "read_file" && h.inWorkspace(in.Path)) {
				return
			}
			d := in.Detail
			first(&d, in.Path)
			if h.Tool == "call_mcp_tool" {
				d = in.Server + "/" + in.MTool
			}
			h.MsgF = "approve " + h.Tool + ": " + d
			if h.SubID != "" || h.waitCap("agy") <= 0 {
				h.agyCall()
				return
			}
			if h.tunnelProbe() {
				h.log("permission tunnel-answered: no request")
				h.agyCall()
				return
			}
			h.ask("agy_tool")
			h.wait("permission", "relay")
		}
	case "PreInvocation":
		// Antigravity has no prompt hook, and this one comes for a person's prompt, a
		// background task's report and a scheduled run alike.
		h.noteTurn()
		if in.Invocation == "0" { // the turn's first model call
			// A person's prompt stands in its record by now, the message that wakes a scheduled run
			// not yet [measured 1.6.3]: of a turn that is not there nothing is told.
			says := tabid.Person
			if t, ok := readAgyTurn(inputFile(h.TPath)); ok && t.ended {
				says = tabid.Untold
			} else if ok {
				h.PromptBy = t.by
			}
			h.spokenTo(says)
			h.turnRuns()
		} else {
			h.sendState("running", nil)
		}
		h.sessTurn("running", in.LastInput)
		h.usageAsk()
	case "Stop":
		h.agyStop()
	}
}

func (h *Hook) agyStop() {
	in := &h.In
	h.noteTurn()
	if in.Err == "null" {
		in.Err = ""
	}
	if f := h.run(h.Sid + ".agyplan"); sys.IsFile(f) && in.FullyIdle != "false" && in.Err == "" {
		// The turn ended on a plan for review: a question, decidable only on a v2 relay while
		// no tunnel answers (if/hook-events#request-source).
		h.addFacts(h.keptFacts("agyplan", time.Hour))
		_ = os.Remove(f)
		h.MsgF = "approve plan"
		h.ask("agy_plan")
		if len(h.Links) > 0 {
			h.wait("question", "agyplan")
		}
		h.turnEnded()
		h.turnCleanup()
		h.sessTurn("idle", "")
		return
	}
	h.Last = ""
	if in.Err != "" {
		// The text is Google's API error, and no field tells the kind.
		t, _ := readAgyTurn(inputFile(h.TPath))
		h.TurnBy = t.by
		h.failed(fault.Told{Text: jsonx.Decode(in.Err)}, in.Err)
	} else if in.FullyIdle == "true" || in.FullyIdle == "false" {
		// A turn a schedule woke rests while a schedule is left, and its last one is the quiet
		// done of if/hook-events-scheduled#scheduled-end; any other turn with only schedules left is done.
		t, _ := readAgyTurn(inputFile(h.TPath))
		h.TurnBy = t.by
		h.addFacts(append(t.crons, t.subs...))
		h.takeTasks(append(t.crons, t.subs...))
		h.Crons.Next = t.next
		only := t.cmds == 0 && t.nsubs == 0 && t.sched > 0
		switch {
		case in.FullyIdle == "true" || (only && h.TurnBy != "schedule"):
			h.MsgF = ""
			h.prep(h.turnParams("done", "", false))
			scope := "all"
			if h.TurnBy == "schedule" {
				scope = "tunnel"
			}
			h.send("done", h.Rid, scope, "", "")
			h.turnEnded()
		case only:
			h.bgPause(false)
		default:
			// Commands that still run, or work the record does not name. A sub-agent reports
			// back when it ends, so with one no done comes after bg_done_after; without, the
			// wait is bounded as for a dev server.
			for range max(t.cmds, 1-t.nsubs) {
				h.BG = append(h.BG, bgTask{K: -1})
			}
			h.bgPause(false)
		}
	}
	h.usageReport()
	h.turnCleanup()
	h.sessTurn("idle", in.LastInput)
}

func (h *Hook) grok() {
	in := &h.In
	switch h.Event {
	case "SessionStart":
		h.sessBegins()
	case "UserPromptSubmit":
		h.newTurn(h.Prompt)
	case "PreToolUse":
		// Which tool asks next: the Notification of a permission prompt names none.
		// And whose it is: a sub-agent's prompt comes as its session's.
		h.keepFacts("pre.", grokPre(h.SubID), "toolName", "toolUseId", "toolInput")
		// The asking tool's call id, per tool: a parallel call's start must not replace it.
		if h.Tool == "exit_plan_mode" || h.Tool == "ask_user_question" {
			_ = sys.Write(h.run(h.Sid+".grokcall."+h.Tool), h.ToolUseID)
		}
	case "PostToolUse":
		// The call that was kept ran, so it asks no more.
		if jsonx.Map(h.keptFacts(grokPre(h.SubID), 24*time.Hour))["pre.toolUseId"].V == h.ToolUseID {
			_ = os.Remove(h.run(h.Sid + "." + grokPre(h.SubID)))
		}
	case "Notification":
		// Grok asks in its own prompt and takes no answer from a hook: alerts only.
		nt, call := h.NType, ""
		switch nt {
		case "permission_prompt":
			if hasAny(h.Last, "Plan approval requested") {
				nt, call = "plan", "exit_plan_mode"
			}
		case "elicitation_dialog":
			call = "ask_user_question"
		case "idle_prompt":
			if !h.turnOpen() {
				return
			}
		default:
			return
		}
		if !h.once(wire.Key(strings.Join([]string{h.Event, h.Sid, h.NType, in.Key, h.Last}, "|"))) {
			return
		}
		if nt == "idle_prompt" {
			h.idleAlert()
			return
		}
		h.MsgF = h.Last
		// The plan's review and the question end with their tool's call; a permission prompt
		// names no call.
		match := "n"
		if nt == "permission_prompt" {
			h.whoAsks()
			h.addFacts(h.keptFacts(grokPre(h.SubID), 10*time.Minute))
			match = h.agent().handed(h)
		} else {
			h.addFacts(h.keptFacts("grokpre", 10*time.Minute))
		}
		h.ask("grok_notif", wire.Param{K: "ntype", V: nt})
		if call != "" {
			match = h.keptCall("grokcall." + call)
		}
		h.keepAlert(h.Rid, match)
		h.alert("question")
	case "Stop", "StopFailure":
		// A Stop also comes when the session closes; only end_turn ends a turn.
		if h.Event == "Stop" && h.Reason != "" && h.Reason != "end_turn" {
			return
		}
		if !h.once(wire.Key(strings.Join([]string{h.Event, h.Sid, in.Key, in.Err, h.Last}, "|"))) {
			return
		}
		h.noteTurn()
		if h.Event == "Stop" {
			h.stopFlow()
		} else {
			h.failed(h.told(), h.Last)
			h.turnCleanup()
			h.turnClose()
		}
		h.sessTurn("idle", "")
	case "StopCancelled":
		// Grok 1.0.77 runs it instead of Stop when a turn ends without completing. It can come
		// after the next turn's prompt: a late one leaves the running turn alone.
		if h.once(wire.Key(strings.Join([]string{h.Event, h.Sid, in.Key, h.Reason}, "|"))) && !h.turnOther() {
			h.interrupted()
		}
	}
}

func (h *Hook) copilot() {
	in := &h.In
	switch h.Event {
	// permissionRequest comes for calls whose prompt never shows too: until that can be told
	// from the hook it sends and prints nothing (Copilot's "no
	// decision").
	case "preToolUse":
		switch h.Tool {
		case "exit_plan_mode":
			h.MsgF = jsonx.Map(h.facts())["toolArgs.summary"].V
			first(&h.MsgF, "plan ready")
			h.ask("cop_plan")
			h.keepAlert(h.Rid, "c "+h.ToolUseID)
			h.alert("question")
		case "ask_user":
			// Its notification (elicitation_dialog) carries no question.
			h.keepFacts("pre.", "coppre", "toolArgs")
			_ = sys.Write(h.run(h.Sid+".coppre.id"), h.ToolUseID)
		}
	case "notification":
		match := "n"
		switch h.NType {
		case "permission_prompt":
		case "elicitation_dialog":
			h.addFacts(h.keptFacts("coppre", 10*time.Minute))
			match = h.keptCall("coppre.id")
		default:
			return
		}
		h.whoAsks()
		h.MsgF = h.Last
		h.ask("cop_notif")
		h.keepAlert(h.Rid, match)
		h.alert("question")
	case "userPromptSubmitted":
		// A watch still running means the turn before ended on a failure, with no hook.
		if sys.IsFile(h.run(h.Sid + ".aw")) {
			h.turnEnded()
		}
		_ = os.Remove(h.run(h.Sid + ".aw"))
		_ = os.Remove(h.run(h.Sid + ".aw.sent"))
		h.newTurn(h.Prompt)
	case "sessionStart":
		h.sessStart()
		if f := h.sessFile(); f != "" && !sys.IsFile(f+".json") {
			h.sessTurn("idle", "")
		}
		h.sessModel()
	case "agentStop":
		// A subagent's own stop is not the session's.
		if h.AgentID != "" {
			h.sendState("sub_stop", nil)
			return
		}
		h.noteTurn()
		h.copilotSettled()
		h.readCopilot()
		h.stopFlow()
		h.sessTurn("idle", "")
	case "errorOccurred":
		// A failed tool is the model's to handle. Copilot retries a failed model call and
		// reports each try as recoverable (measured on 1.0.105): kept for the session's end.
		if in.ErrContext == "tool_execution" {
			return
		}
		first(&in.Err, "error")
		msg := in.Err + ": " + h.Last
		if in.Recoverable == "true" {
			_ = sys.Write(h.run(h.Sid+".cerr"), jsonx.Trim(msg, 200, 800)+"\n")
			if rec := h.copilotRecord(); in.ErrContext == "model_call" && rec != "" {
				h.failWatch("cop", rec, "")
			}
			return
		}
		h.noteTurn()
		h.failed(h.told(), h.Last)
		h.sessTurn("idle", "")
	}
}

// --- simpleterm notify ------------------------------------------------------------------------------

// Notify is simpleterm notify "title" ["body" | -]: an OSC 777 notification on this terminal
// (in a SimpleTerm session) and a notify event to every link, in the background; with
// --strict sent here, a relay tried again after a failure (post), and the exit code says
// whether a link took it.
func Notify(o NotifyOpts) int {
	fail := func(s string) int {
		_, _ = os.Stderr.WriteString("simpleterm notify: " + s + "\n")
		return NotifyFailed
	}
	// Read before anything else: a program that writes into the pipe is never cut off.
	body, err := notifyBody(o, os.Stdin, func() string { return stdinKind(os.Stdin, sys.IsTerminal) })
	if err != nil {
		_, _ = os.Stderr.WriteString("simpleterm notify: " + err.Error() + "\n" + NotifyUsage)
		return NotifyMisuse
	}
	h := New("notify", "")
	if h == nil {
		if o.Strict {
			return fail("no home folder; nothing sent")
		}
		return NotifyOK
	}
	defer h.finish()
	h.refreshLinks()
	st := os.Getenv("SIMPLETERM") == "1"
	if len(h.Links) == 0 && !st {
		if o.Strict {
			return fail("not a SimpleTerm session and no linked device (~/.simpleterm/links); nothing sent")
		}
		if i, err := os.Stderr.Stat(); err == nil && i.Mode()&os.ModeCharDevice != 0 {
			_, _ = os.Stderr.WriteString("simpleterm: not a SimpleTerm session and no linked device (~/.simpleterm/links); nothing sent\n")
		}
		return NotifyOK
	}
	t, b := jsonx.Notify(o.Title, 64, 256), jsonx.Notify(body, 200, 800)
	if t+b == "" {
		if o.Strict {
			return fail("the title and the body are empty; nothing sent")
		}
		return NotifyOK
	}
	if sys.MkPrivate(h.StDir, h.runDir()) != nil {
		if o.Strict {
			return fail("cannot write " + h.runDir() + "; nothing sent")
		}
		return NotifyOK
	}
	if st {
		if f, err := sys.Terminal(); err == nil {
			s := "\x1b]777;notify;" + t + ";" + b + "\x07"
			if os.Getenv("TMUX") != "" {
				// tmux forwards it only with set -g allow-passthrough on.
				s = "\x1bPtmux;\x1b" + s + "\x1b\\"
			}
			_, _ = f.WriteString(s)
			_ = f.Close()
		}
	}
	// Already within the limits; escaping can double the bytes, not the count.
	h.TitleF, h.MsgF = jsonx.Text(t, 64, 512), jsonx.Text(b, 200, 1600)
	// Where it ran, as every event says it (if/event-v2#script): the app opens that tab or pane.
	// Looked up only for an event a link gets.
	h.setWorkDir()
	if len(h.Links) > 0 {
		h.prep(nil)
	}
	if !o.Strict {
		h.alert("notify")
		return NotifyOK
	}
	if len(h.Links) == 0 {
		return fail("no linked device (~/.simpleterm/links); only this terminal was told")
	}
	h.retry = true
	if n := h.sendNow("notify"); n == 0 {
		return fail("no linked device took it (" + itoa(int64(len(h.Links))) + " tried; ~/.simpleterm/agent-hook.log says how each answered)")
	}
	return NotifyOK
}

// ensureCLI keeps ~/.simpleterm/bin/simpleterm (simpleterm notify) pointing at the binary.
// A plain file there (the user's own) is left alone.
func (h *Hook) ensureCLI() {
	ext := ""
	if sys.Windows {
		ext = ".exe"
	}
	bin := filepath.Join(h.StDir, "bin")
	target, cli := "simpleterm-hook"+ext, filepath.Join(bin, "simpleterm"+ext)
	if !sys.IsFile(filepath.Join(bin, target)) {
		return
	}
	if st, err := os.Lstat(cli); err == nil {
		if l, _ := os.Readlink(cli); l == target {
			return
		}
		if sys.Windows {
			// A hard link: an update puts another file in the program's place.
			if p, err := os.Stat(filepath.Join(bin, target)); err != nil || os.SameFile(p, st) {
				return
			}
		} else if st.Mode().IsRegular() {
			return
		}
	}
	tmp := cli + "." + strconv.Itoa(os.Getpid())
	var err error
	if sys.Windows {
		err = os.Link(filepath.Join(bin, target), tmp)
	} else {
		err = os.Symlink(target, tmp)
	}
	if err == nil && sys.Rename(tmp, cli) == nil {
		h.log("cli installed")
	}
	_ = os.Remove(tmp)
}
