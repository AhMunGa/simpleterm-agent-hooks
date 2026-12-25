package hook

import (
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"time"

	"github.com/AhMunGa/simpleterm-agent-hooks/internal/fault"
	"github.com/AhMunGa/simpleterm-agent-hooks/internal/jsonx"
	"github.com/AhMunGa/simpleterm-agent-hooks/internal/sys"
	"github.com/AhMunGa/simpleterm-agent-hooks/internal/tabid"
	"github.com/AhMunGa/simpleterm-agent-hooks/internal/usage"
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

func (agy) app() string { return "antigravity" }

// Every call comes under its own conversation.
func (agy) asks(*Hook) []subAsker { return nil }

func (agy) ends(h *Hook) ending {
	switch h.Ev {
	case evToolStart, evModelStart:
		return ending{what: endTurn, out: "terminal"}
	case evToolEnd:
		return ending{}
	}
	return endsUsual(h)
}

func (agy) handed(*Hook) string { return "n" }

// doing: Esc cancels its step and with it the turn, and runs no hook [measured 1.6.4].
func (agy) doing(h *Hook, id string, _ int) (string, int64) {
	return recordSays(h.recorded(agy{}.app(), id), []string{`"status":"CANCELED"`}, []string{`"type":"USER_INPUT"`, `"type":"PLANNER_RESPONSE"`})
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

// sees: agy tells no hook of its window. Zellij keeps what agy says of itself; tmux and herdr show its screen.
func (agy) sees(h *Hook) basis {
	if look, _ := h.tab().ScreenCmd(); look != nil {
		return byScreen
	}
	return byForm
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

// --- its events ---------------------------------------------------------------------------------

func (agy) reads() []string {
	w := strings.Fields("conversationId toolCall.name toolCall.args.CommandLine toolCall.args.questions.0.question toolCall.args.Path " +
		"toolCall.args.ServerName toolCall.args.ToolName toolCall.args.ArtifactMetadata.RequestFeedback terminationReason error fullyIdle " +
		"executionNum transcriptPath lastUserInput invocationNum initialNumSteps modelName rootConversationId")
	for k := range 8 {
		w = append(w, "workspacePaths."+strconv.Itoa(k))
	}
	return w
}

// event: its hooks name their event on the command line.
func (agy) event(h *Hook) event {
	h.Event = h.Mode
	return usualEvents[h.Event]
}

func (agy) begins(*Hook) bool                        { return true }
func (agy) input(_ []string, stdin io.Reader) string { return readInput(stdin) }

func (agy) foreign() bool { return false }

// prompts: every call may ask, for the hook comes before its permission policy.
func (agy) prompts(h *Hook) prompting {
	switch {
	case h.Ev != evToolStart && h.Ev != evToolEnd:
		return noPrompt
	case h.Tool == "ask_question":
		return isPrompt
	}
	return mayPrompt
}

// early: PreInvocation runs before every model call; only the first of a turn is its start. A later one
// still ends the session's kept waits (the answer to ask_question) and heals the usage entry (usageAsk).
func (agy) early(h *Hook) reach {
	if h.Ev != evModelStart || h.In.Invocation == "" || h.In.Invocation == "0" {
		return reachAll
	}
	h.callsOver(h.AwSid+"."+h.AwWho+".", false)
	h.usageAsk()
	if !hasWaits(h.runDir(), "agy."+h.AwSid) {
		return reachNone
	}
	return reachWaits
}

// enter: a sub-agent's hooks come under its own id (measured on 1.5.16).
func (agy) enter(h *Hook) bool {
	switch h.Ev {
	case evModelStart, evStop:
		if p := h.agyUp(); p != "" {
			if h.Ev == evStop && h.agyLift(p) {
				h.sendState("sub_stop", nil)
			}
			return false
		}
		// A sub-agent's first model call may come before its record has a line: no steps and
		// no input (a person's first call has 1 and the prompt).
		return h.Ev != evModelStart || h.In.Steps != "0" || h.In.LastInput != ""
	case evToolStart, evToolEnd:
		// A sub-agent's conversation (invoke_subagent) asks on its session's screen: a call of it
		// that agy may ask about is its session's (agyCall). Nothing else of it is kept.
		if p := h.agyUp(); p != "" {
			return h.Ev == evToolStart && h.Tool != "write_file" && h.agyLift(p)
		}
	}
	return true
}

// agyUp is the session that a sub-agent's conversation of Antigravity CLI belongs to, "" for a
// session's own: 1.6.3 names it in every hook, an older one in the sub-agent's record.
func (h *Hook) agyUp() string {
	p := h.In.Root
	if !wire.IsID(p) {
		p = agyParent(inputFile(h.TPath))
	}
	if p == h.RawSid {
		return ""
	}
	return p
}

// agyLift makes the hook its session's, the sub-agent named as the session's own record has it.
func (h *Hook) agyLift(parent string) bool {
	id := h.RawSid
	if !h.liftTo(parent) {
		return false
	}
	h.SubType = "subagent"
	if t, ok := readAgyTurn(inputFile(strings.ReplaceAll(h.TPath, id, parent))); ok && t.agents[id] != nil {
		h.SubName = t.agents[id].role
		first(&t.agents[id].kind, h.SubType)
		h.SubType = t.agents[id].kind
	}
	return true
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

func (agy) on(h *Hook) {
	in := &h.In
	switch h.Ev {
	case evToolStart, evToolEnd:
		if h.Tool == "write_file" && in.Feedback == "true" {
			// A plan for review (RequestFeedback): the Stop that ends this turn is its review.
			h.keepFacts("plan.", "agyplan", "toolCall.", "stepIdx")
			return
		}
		if h.Ev != evToolStart {
			return
		}
		switch h.Tool {
		case "ask_question":
			if h.SubID != "" {
				return
			}
			h.MsgF = in.Question
			h.ask(byForm, "agy_ask")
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
			if h.SubID != "" || h.waitCap() <= 0 {
				h.agyCall()
				return
			}
			if h.tunnelProbe() {
				h.log("permission tunnel-answered: no request")
				h.agyCall()
				return
			}
			h.ask(byForm, "agy_tool")
			h.wait("permission", "relay")
		}
	case evModelStart:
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
			h.watchStop(inputFile(h.TPath))
		} else {
			h.sendState("running", nil)
		}
		h.sessTurn("running", in.LastInput)
		h.usageAsk()
	case evStop:
		h.agyStop()
	}
}

// stops: Esc cancels the step that runs and with it the turn [measured 1.6.4]. ("No, cancel" at an approval ends the turn too,
// and leaves a step as one that failed does: not told apart.)
func (agy) stops(*Hook, int64) func(l string) turnLine {
	return func(l string) turnLine {
		if !strings.Contains(l, "\"USER_INPUT\"") && !strings.Contains(l, "\"CANCELED\"") {
			return turnNothing
		}
		switch g := jsonx.GetMap(l, "type", "status"); {
		case g["type"] == "USER_INPUT":
			return turnBegan
		case g["status"] == "CANCELED":
			return turnStopped
		}
		return turnNothing
	}
}

func (h *Hook) agyStop() {
	in := &h.In
	_ = sys.Remove(h.run(h.Sid + ".pend"))
	_ = sys.Remove(h.run(h.Sid + ".stops"))
	h.noteTurn()
	if in.Err == "null" {
		in.Err = ""
	}
	if f := h.run(h.Sid + ".agyplan"); sys.IsFile(f) && in.FullyIdle != "false" && in.Err == "" {
		// The turn ended on a plan for review: a question, decidable only on a v2 relay while
		// no tunnel answers (if/hook-events#request-source).
		h.addFacts(h.keptFacts("agyplan", time.Hour))
		_ = sys.Remove(f)
		h.MsgF = "approve plan"
		h.ask(byForm, "agy_plan")
		h.wait("question", "agyplan")
		h.turnEnded()
		h.turnCleanup()
		h.sessTurn("idle", "")
		return
	}
	h.Last = ""
	if in.Err != "" {
		// The text is Google's API error: its codes stand at their places there, in no field.
		t, _ := readAgyTurn(inputFile(h.TPath))
		h.TurnBy = t.by
		h.failed(fault.Told{Text: jsonx.Decode(in.Err), Forms: agyCodes}, in.Err)
	} else if in.FullyIdle == "true" || in.FullyIdle == "false" {
		// A turn a schedule woke rests while a schedule is left, and its last one is the quiet
		// done of if/hook-events-scheduled#scheduled-end; any other turn with only schedules left is done.
		t, _ := readAgyTurn(inputFile(h.TPath))
		h.TurnBy = t.by
		h.addFacts(append(t.crons, t.subs...))
		h.takeTasks(append(t.crons, t.subs...))
		h.Crons.Next = t.next
		h.runHere() // (Measured, 1.6.4: each on a terminal of its own; it writes the file of the output itself.)
		only := t.cmds == 0 && t.nsubs == 0 && t.sched > 0
		switch {
		case in.FullyIdle == "true", only && h.TurnBy != "schedule",
			// As stopFlow has it: a person's prompt is answered beside work that ran before it, and a server
			// is not waited for.
			len(h.BG) > 0 && t.old && h.TurnBy == "user",
			len(h.BG) > 0 && h.onlyServers() && (h.Crons.N == 0 || h.TurnBy != "schedule"):
			h.MsgF = ""
			if in.FullyIdle != "true" && len(h.BG) > 0 {
				h.MsgF = h.doneMsg(h.bgSummary())
			}
			h.prep(byForm, h.turnParams("done", "", false))
			scope := "all"
			if h.TurnBy == "schedule" {
				scope = "tunnel"
			}
			h.send("done", h.Rid, scope, "", "")
			h.turnEnded()
		case only:
			h.bgPause(false)
		default:
			// Commands and sub-agents that still run (each reports back when it ends), or work the record
			// does not name.
			if t.cmds+t.nsubs == 0 {
				h.BG = append(h.BG, bgTask{K: -1})
			}
			h.bgPause(false)
		}
	}
	h.usageReport()
	h.turnCleanup()
	h.sessTurn("idle", in.LastInput)
}

// --- its answers --------------------------------------------------------------------------------

func (agy) waitKey() string                             { return "agy_wait" }
func (agy) sequences() bool                             { return false }
func (agy) questions() askFields                        { return usualQuestions }
func (agy) others(*Hook, string) (ids, settle []string) { return nil, nil }
func (agy) cut() string                                 { return "gone" }
func (agy) shown(*Hook, int, string) standing           { return untold{} }

// undecided: it gets an explicit answer from every run. PreToolUse: allow, which leaves the call to its
// permission policy; others {} (go on).
func (agy) undecided(h *Hook) string {
	if h.Mode == "PreToolUse" {
		return "{\"decision\":\"allow\"}"
	}
	return "{}"
}

// What an Antigravity Stop hook says to go on with an approved plan.
const agyPlanOK = "The user approved the plan in SimpleTerm. Implement it now."

// give: auto_approve approves a call that would ask.
func (agy) give(_ *Hook, c choice) string {
	switch c.act {
	case "allow":
		return "{\"decision\":\"auto_approve\"}"
	case "deny":
		return "{\"decision\":\"deny\"," + field("reason", denied) + "}"
	case "deny_reason":
		return "{\"decision\":\"deny\"," + field("reason", c.reason) + "}"
	case "plan_approve":
		return "{\"decision\":\"continue\"," + field("reason", agyPlanOK) + "}"
	}
	return ""
}

// --- what is known of its sessions ---------------------------------------------------------------

func (agy) version(h *Hook) (v, src string)                                   { return h.cachedVersion(h.Agent), "cache" }
func (agy) config() (name, usual string)                                      { return "", "" }
func (agy) mode(h *Hook) string                                               { return h.PMode }
func (agy) title(*Hook) string                                                { return "" }
func (agy) used(*Hook) (u *usageLine, cost string)                            { return nil, "" }
func (agy) usedIn() func(h *Hook, dir, sid, file string) (*usageLine, string) { return nil }
func (agy) startedBy(h *Hook) (report string)                                 { return h.startedUsual() }
func (agy) joins(_, _ string) bool                                            { return false }
func (agy) endedBy(*Hook)                                                     {}
func (agy) speaks() bool                                                      { return true }

// agyCodes: "...: Error 401, Message: ..., Status: UNAUTHENTICATED, Details: [map[... reason:API_KEY_INVALID]]"
// [measured 1.6.2].
var agyCodes = []*regexp.Regexp{
	regexp.MustCompile(`(?s)\bError (?P<status>[45][0-9]{2}), Message: .*, Status: (?P<code>[A-Z_]+)(?:, Details: |$)`),
	regexp.MustCompile(`\breason:(?P<code>[A-Z_]+)`),
}

func (agy) lists() (tasks, schedules string)                 { return "background_tasks", "session_crons" }
func (agy) doneWait() int64                                  { return 0 }
func (agy) opens(string) (turn string, is bool)              { return "", false }
func (agy) verdict(string, string, int64, int64) turnVerdict { return turnVerdict{} }
func (agy) records(*Hook, string) bool                       { return true }
func (agy) served() bool                                     { return false }

func (agy) model(h *Hook) (m, e string) {
	// Every hook's input names it (1.6.1); before that only the record.
	if m, e = agyID(jsonx.Decode(h.In.Model)); m == "" {
		m, e = agyModel(h.recTail())
	}
	return m, e
}

// probe: its login cannot be used from outside it, so nobody else asks.
func (agy) probe() *probe {
	return &probe{
		only: true, able: agyAsks,
		at: func(e event) (ask, heal bool) { return e == evStop || e == evModelStart, e == evModelStart },
		// On macOS it has no file that could tell, so its mark ends after an hour.
		again: func(mark string) bool {
			a, _ := sys.Age(mark)
			again := a > time.Hour
			for _, f := range agyTokens() {
				again = again || sys.Newer(f, mark)
			}
			return again
		},
		start: func(h *Hook, exe string, _ *talk) (*exec.Cmd, error) {
			c, err := probeCmd(h, exe, "usage", "--json")
			if err == nil {
				err = h.agyEnv(c)
			}
			return c, err
		},
		read: func(h *Hook, t *talk, ended bool) (r usage.Report, fail string) {
			if !ended {
				return r, usage.Timeout
			}
			out, errOut := string(t.out.b), string(t.err.b)
			return usage.AgyAnswer(out, errOut, !strings.Contains(out, "\"SUCCESS\"") && keychainLocked(), h.TS)
		},
	}
}

// An agy model id ends with its effort (gemini-4-neon-xhigh).
var reAgyID = regexp.MustCompile(`^(.+)-(none|low|medium|high|xhigh|max)$`)

// agyID takes an agy model id apart: the model and the effort it ends with ("" without one).
func agyID(id string) (model, eff string) {
	if m := reAgyID.FindStringSubmatch(id); m != nil {
		pick(&model, &eff, m[1], m[2])
	} else {
		pick(&model, &eff, id, "")
	}
	return model, eff
}

// agyModel is the model and effort last named in transcript_full.jsonl tail s: a reply's model
// id (SimpleTerm if/transcript-antigravity#model). What a prompt says of a switch is a sentence for the model.
func agyModel(s string) (model, eff string) {
	sys.Lines(s, func(l string) {
		if !strings.Contains(l, "\"PLANNER_RESPONSE\"") {
			return
		}
		if g := jsonx.GetMap(l, "type", "model"); g["type"] == "PLANNER_RESPONSE" {
			if m, e := agyID(jsonx.Decode(g["model"])); m != "" {
				model = m
				first(&e, eff)
				eff = e
			}
		}
	})
	return model, eff
}

var reAgyVersion = regexp.MustCompile("^([0-9]+)[.]([0-9]+)[.]([0-9]+)")

// agyAsks: 1.5.22 is the first agy with usage --json. A version that is not known is never
// started with it.
func agyAsks(v string) bool {
	m := reAgyVersion.FindStringSubmatch(v)
	if m == nil {
		return false
	}
	n := 0
	for _, p := range m[1:] {
		k, err := strconv.Atoi(p)
		if err != nil || k > 999 {
			return false
		}
		n = n*1000 + k
	}
	return n >= 1005022
}

// agyTokens are the files where agy keeps its login, when it keeps it in a file. Only their
// presence and time are looked at.
func agyTokens() (out []string) {
	for _, d := range [...]string{".gemini/antigravity-cli", ".gemini"} {
		es, _ := os.ReadDir(filepath.Join(sys.Home(), filepath.FromSlash(d)))
		for _, e := range es {
			if strings.HasSuffix(e.Name(), "-oauth-token") {
				out = append(out, filepath.Join(sys.Home(), filepath.FromSlash(d), e.Name()))
			}
		}
	}
	return out
}

// agyEnv keeps agy's sign-in from opening a browser on the server: the commands that open one
// fail. In an SSH session agy reads its login from a file alone; where there is none (not
// macOS) it is not told of SSH, so that it opens the keyring the user signed in to.
func (h *Hook) agyEnv(c *exec.Cmd) error {
	drop, add := []string{"BROWSER", "DISPLAY", "WAYLAND_DISPLAY"}, []string{"BROWSER=false"}
	if runtime.GOOS != "darwin" && len(agyTokens()) == 0 {
		drop = append(drop, "SSH_CONNECTION", "SSH_CLIENT", "SSH_TTY")
	}
	if !sys.Windows {
		bin := filepath.Join(h.StDir, "probe", "bin")
		if err := sys.MkPrivate(bin); err != nil {
			return err
		}
		for _, n := range [...]string{"open", "xdg-open", "sensible-browser", "x-www-browser", "www-browser", "gnome-open", "wslview"} {
			const fails = "#!/bin/sh\nexit 1\n"
			if f := filepath.Join(bin, n); sys.Size(f) != int64(len(fails)) {
				if err := sys.Replace(f, fails, 0o700); err != nil {
					return err
				}
			}
		}
		drop, add = append(drop, "PATH"), append(add, "PATH="+bin+":"+os.Getenv("PATH"))
	}
	c.Env = sys.EnvWithout(c.Env, drop, add...)
	return nil
}

func (agy) signals(*Hook) bool { return false }
func (agy) work(*Hook, *Job)   {}
