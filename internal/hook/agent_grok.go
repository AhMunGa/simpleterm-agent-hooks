package hook

import (
	"io"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/AhMunGa/simpleterm-agent-hooks/internal/jsonx"
	"github.com/AhMunGa/simpleterm-agent-hooks/internal/sys"
	"github.com/AhMunGa/simpleterm-agent-hooks/internal/usage"
	"github.com/AhMunGa/simpleterm-agent-hooks/internal/wire"
)

// Grok Build: the notification of a prompt comes 0.1 to 0.4 s after the asking call's own hook, under
// the session, and names neither the call nor whose it is.
//
// 1.0.104: the session and each of its sub-agents have a folder side by side, and events.jsonl there says
// when a prompt came up and when it was answered (permission_requested, permission_resolved) [measured].
// 2.0.25 keeps a database instead (~/.grok/agent-host): there the hooks alone tell (grokCalls).
type grok struct{}

func (grok) app() string { return "grok-build" }

func (grok) asks(h *Hook) (may []subAsker) {
	rec, subs := inputFile(h.TPath), h.subIDs()
	if len(subs) == 0 {
		return nil
	}
	file := func(id string) string {
		return filepath.Join(filepath.Dir(filepath.Dir(rec)), id, "events.jsonl")
	}
	told := h.askedIDs()
	pid, _ := agentPid()
	if rec == "" || !sys.IsFile(file(h.RawSid)) {
		return h.grokCalls(subs, told, pid)
	}
	tellsSoon(func(bool) bool {
		// The one that came up last.
		who, at, off := "", "", int64(0)
		for _, id := range append([]string{h.RawSid}, subs...) {
			s, size := lastOf(file(id))
			if t := grokOpen(s); t > at && !told[cleanID(id+t)] {
				who, at, off = id, t, size
			}
		}
		if who != "" && who != h.RawSid {
			may = []subAsker{h.grokSub(who, Watch{Pid: pid, At: h.Start, File: file(who), Off: off, Asked: who + at})}
		}
		return who != ""
	})
	return may
}

func (h *Hook) grokSub(id string, w Watch) subAsker {
	s, _ := sys.Head(h.run(sidKey(id)+".subof"), 1024)
	return subAsker{id: id, name: sys.LineOf(s, 3), kind: sys.LineOf(s, 4), w: w}
}

// grokCalls are those with a call that began just now and has not ended: one of them asks, and which
// of several is not to be seen. The prompt to start a sub-agent has no hook before it [measured 2.0.25].
// Nor is it to be seen that a call was allowed: its own hook tells the end, or that of a turn that a
// refusal ended (StopCancelled).
func (h *Hook) grokCalls(subs []string, told map[string]bool, pid int) (may []subAsker) {
	for _, id := range append([]string{""}, subs...) {
		call := cleanID(jsonx.Map(h.keptFacts(grokPre(id), time.Second))["pre.toolUseId"].V)
		if call != "" && !told[call] {
			may = append(may, h.grokSub(id, Watch{Pid: pid, At: h.Start, Asked: call, Blind: true}))
		}
	}
	return may
}

// grokOpen is when the prompt that is open at the end of events s came up, "" for none.
func grokOpen(s string) (at string) {
	sys.Lines(s, func(l string) {
		if strings.Contains(l, "\"permission_re") {
			g := jsonx.GetMap(l, "type", "ts")
			if at = ""; g["type"] == "permission_requested" {
				at = g["ts"]
			}
		}
	})
	return at
}

func (grok) watch(h *Hook) Watch {
	pid, _ := agentPid()
	return Watch{Pid: pid, At: h.Start}
}

// sees: its record.
func (grok) sees(*Hook) basis { return byForm }

func (grok) window(_ *Hook, w *Watch) window {
	return recordWindow(w, func(s string) bool { return strings.Contains(s, "\"permission_resolved\"") })
}

func (grok) ends(h *Hook) ending { return endsUsual(h) }

func (grok) handed(h *Hook) string {
	if h.Watch.Blind && h.Watch.Asked != "" {
		return "c " + h.Watch.Asked // (grokCalls)
	}
	return "n"
}

func (grok) doing(*Hook, string, int) (string, int64) { return "", 0 }

// grokPre is where the call that may ask next is kept: the session's (""), or one for each sub-agent.
func grokPre(sub string) string {
	if sub == "" {
		return "grokpre"
	}
	return "grokpre-" + sidKey(sub)
}

// --- its events ---------------------------------------------------------------------------------

func (grok) reads() []string {
	return strings.Fields("hook_event_name hookEventName notificationType sessionId cwd message lastAssistantMessage error errorDetails reason promptId timestamp " +
		"prompt stop_hook_active permissionMode agentId agent_id subagentId agentType subagentType description toolName toolUseId transcriptPath transcript_path")
}

var grokEvents = map[string]event{"notification": evNotice, "stop": evStop, "stop_failure": evFail,
	"stop_cancelled": evCancel, "user_prompt_submit": evPrompt}

func (grok) event(h *Hook) event {
	if e, ok := grokEvents[h.Event]; ok {
		return e
	}
	return usualEvents[h.Event]
}

func (grok) begins(*Hook) bool                        { return true }
func (grok) input(_ []string, stdin io.Reader) string { return readInput(stdin) }

func (grok) foreign() bool { return false }

func (grok) prompts(h *Hook) prompting { return promptIf(h.Ev == evNotice) }

func (grok) early(*Hook) reach { return reachAll }

// enter: a sub-agent's hooks come under its own id (measured on 1.0.93), and it is kept whose it is.
func (grok) enter(h *Hook) bool {
	h.takeTasks(h.facts())
	for k := range h.BG {
		if t := &h.BG[k]; t.Type == "shell" && !t.Svc {
			t.Pid = grokPid(inputFile(h.TPath), t.ID)
		}
	}
	switch h.Ev {
	case evSubStart, evSubStop:
		if h.Ev == evSubStop && h.RawSid == h.SubID {
			// Its own stop: under the main session kept at its start, with the sub-agent that
			// started it when that was not the main session.
			f := h.run(h.Sid + ".subof")
			s, _ := sys.Head(f, 1024)
			_ = sys.Remove(f)
			if p := sys.LineOf(s, 2); wire.IsID(p) {
				h.SubPar = p
			}
			return h.liftTo(sys.LineOf(s, 1))
		}
		if h.SubID == "" || !wire.IsID(h.RawSid) {
			return true
		}
		top := h.grokTop(h.RawSid)
		if !wire.IsID(top) {
			return false
		}
		if h.Ev == evSubStart {
			// Line 2: the sub-agent that started it, when that was not the main session; 3: its name;
			// 4: what it is.
			up := top + "\n"
			if top != h.RawSid {
				up += h.RawSid
			}
			up += "\n" + jsonx.Trim(h.SubName, 100, 400) + "\n" + jsonx.Trim(h.SubType, 64, 256) + "\n"
			_ = sys.Write(h.run(sidKey(h.SubID)+".subof"), up)
		}
		if top != h.RawSid {
			h.SubPar = h.RawSid
			return h.liftTo(top)
		}
	case evStart, evPrompt, evEnd, evStop, evFail, evCancel:
		// The sub-agent's own (subagentType, no subagentId).
		return h.AgentID != "" || h.SubType == ""
	case evToolStart, evToolEnd, evToolFail:
		// Its prompt comes as its main session's, naming no call.
		if top := h.grokTop(h.RawSid); h.SubType != "" && wire.IsID(top) && top != h.RawSid {
			h.SubName = sys.Line(h.run(h.Sid+".subof"), 3)
			return h.liftTo(top)
		}
	case evNotice:
		// Before 1.0.104 it came under the sub-agent's id. Whose it is must be known.
		if top := h.grokTop(h.RawSid); h.SubType != "" {
			return top != h.RawSid && h.liftTo(top)
		}
	}
	return true
}

// grokTop is the main session above a Grok id: each sub-agent's is kept in <id>.subof.
func (h *Hook) grokTop(id string) string {
	for range 9 {
		up := sys.Line(h.run(sidKey(id)+".subof"), 1)
		if !wire.IsID(up) {
			return id
		}
		id = up
	}
	return ""
}

func (grok) on(h *Hook) {
	in := &h.In
	switch h.Ev {
	case evEnd:
		h.sessionEnd()
	case evStart:
		h.sessBegins()
	case evPrompt:
		h.grokCallsOver("")
		h.newTurn(h.Prompt)
	case evToolStart:
		// Which tool asks next: the Notification of a permission prompt names none.
		// And whose it is: a sub-agent's prompt comes as its session's.
		h.keepFacts("pre.", grokPre(h.SubID), "toolName", "toolUseId", "toolInput")
		if h.SubID == "" && wire.IsID(h.ToolUseID) {
			_ = sys.Append(h.run(h.Sid+".grokopen"), "+"+h.ToolUseID+"\n")
		}
		// The asking tool's call id, per tool: a parallel call's start must not replace it.
		if h.Tool == "exit_plan_mode" || h.Tool == "ask_user_question" {
			_ = sys.Write(h.run(h.Sid+".grokcall."+h.Tool), h.ToolUseID)
		}
	case evToolEnd, evToolFail:
		// The call that was kept ran, so it asks no more.
		if h.ToolUseID != "" {
			h.grokCallsOver(h.ToolUseID)
		}
		if jsonx.Map(h.keptFacts(grokPre(h.SubID), 24*time.Hour))["pre.toolUseId"].V == h.ToolUseID {
			_ = sys.Remove(h.run(h.Sid + "." + grokPre(h.SubID)))
		}
	case evNotice:
		defer h.sendState(stNotified, nil)
		// Grok asks in its own prompt and takes no answer from a hook: alerts only.
		nt, call := h.NType, ""
		switch nt {
		case "permission_prompt":
			// The review of a plan comes as one too: it is the prompt of a call that is open.
			if h.keptCall("grokcall.exit_plan_mode") != "n" {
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
		if !h.once(wire.Key(strings.Join([]string{itoa(int64(h.Ev)), h.Sid, h.NType, in.Key, h.Last}, "|"))) {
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
			// The session's own prompt is that of the call that began just now, when no other is open: it ends with that
			// call, not only with the turn. Which of several asks is not told, nor that a tool without a hook before it asks
			// (an MCP server's, a sub-agent's start).
			if match = h.agent().handed(h); match == "n" && h.SubID == "" {
				began := jsonx.Map(h.keptFacts(grokPre(""), time.Second))["pre.toolUseId"].V
				if ids := h.grokOpenCalls(); len(ids) == 1 && ids[began] {
					match = "c " + began
				}
			}
		} else {
			h.addFacts(h.keptFacts("grokpre", 10*time.Minute))
		}
		h.ask(byForm, "grok_notif", wire.Param{K: "ntype", V: nt})
		if call != "" {
			match = h.keptCall("grokcall." + call)
		}
		h.keepAlert(h.Rid, match)
		h.alert("question")
	case evStop, evFail:
		// A Stop also comes when the session closes; only end_turn ends a turn.
		if h.Ev == evStop && h.Reason != "" && h.Reason != "end_turn" {
			return
		}
		if !h.once(wire.Key(strings.Join([]string{itoa(int64(h.Ev)), h.Sid, in.Key, in.Err, h.Last}, "|"))) {
			return
		}
		h.noteTurn()
		h.grokCallsOver("")
		if h.Ev == evStop {
			h.stopFlow()
		} else {
			h.failed(h.told(grokCodes), h.Last)
			h.turnCleanup()
			h.turnClose()
		}
		h.sessTurn("idle", "")
	case evCancel:
		// Grok 1.0.77 runs it instead of Stop when a turn ends without completing. It can come
		// after the next turn's prompt: a late one leaves the running turn alone.
		if h.once(wire.Key(strings.Join([]string{itoa(int64(h.Ev)), h.Sid, in.Key, h.Reason}, "|"))) && !h.turnOther() {
			h.grokCallsOver("")
			h.interrupted()
		}
	}
}

// grokCallsOver: the call id of a tool that asks ended; "": the turn did, and whatever it asked.
func (h *Hook) grokCallsOver(id string) {
	for _, tool := range [...]string{"exit_plan_mode", "ask_user_question"} {
		if f := h.run(h.Sid + ".grokcall." + tool); id == "" || sys.Line(f, 1) == id {
			_ = sys.Remove(f)
		}
	}
	if f := h.run(h.Sid + ".grokopen"); id == "" {
		_ = sys.Remove(f)
	} else if wire.IsID(id) && sys.IsFile(f) {
		_ = sys.Append(f, "-"+id+"\n")
	}
}

// grokOpenCalls are the session's own calls that began in this turn and have not ended. (Hooks of one response run
// side by side, so each adds its line and none writes the list anew.)
func (h *Hook) grokOpenCalls() map[string]bool {
	open := map[string]bool{}
	s, _ := sys.Head(h.run(h.Sid+".grokopen"), 1<<20)
	sys.Lines(s, func(l string) {
		if id, ok := strings.CutPrefix(l, "+"); ok {
			open[id] = true
		} else {
			delete(open, strings.TrimPrefix(l, "-"))
		}
	})
	return open
}

// --- its answers --------------------------------------------------------------------------------

func (grok) waitKey() string                             { return "claude_wait" }
func (grok) undecided(*Hook) string                      { return "" }
func (grok) sequences() bool                             { return false }
func (grok) questions() askFields                        { return usualQuestions }
func (grok) others(*Hook, string) (ids, settle []string) { return nil, nil }
func (grok) cut() string                                 { return "gone" }
func (grok) shown(*Hook, int, string) standing           { return untold{} }
func (grok) give(*Hook, choice) string                   { return "" }

// --- what is known of its sessions ---------------------------------------------------------------

func (grok) version(h *Hook) (v, src string) { return h.cachedVersion(h.Agent), "cache" }
func (grok) config() (name, usual string)    { return "GROK_HOME", ".grok" }
func (grok) mode(h *Hook) string             { return h.PMode }
func (grok) joins(_, _ string) bool          { return true }
func (grok) endedBy(*Hook)                   {}
func (grok) speaks() bool                    { return true }

// grokPid is the process of a command that Grok left running: the file of its output, terminals/<id>.txt beside the
// session records of the project, begins with lines of its own, "pid: 16353" among them [measured 2.0.25].
func grokPid(record, id string) int {
	if record == "" || !wire.IsID(id) {
		return 0
	}
	s, _ := sys.Head(filepath.Join(filepath.Dir(filepath.Dir(filepath.Dir(record))), "terminals", id+".txt"), 4096)
	head, _, ok := strings.Cut(strings.TrimPrefix(s, "---\n"), "\n---\n")
	if !ok || !strings.HasPrefix(s, "---\n") {
		return 0
	}
	for l := range strings.Lines(head) {
		if v, is := strings.CutPrefix(l, "pid: "); is {
			n, _ := sys.Uint(strings.TrimSpace(v))
			return int(n)
		}
	}
	return 0
}

// grokCodes: "API error (status 429 Too Many Requests): insufficient_quota: ..." [measured 1.0.104].
var grokCodes = regexp.MustCompile(`(?m)^API error \(status (?P<status>[45][0-9]{2})[^)]*\)(?:: (?P<code>[a-z_]+):)?`)

func (grok) lists() (tasks, schedules string)                 { return "backgroundTasks", "sessionCrons" }
func (grok) doneWait() int64                                  { return 3 }
func (grok) opens(string) (turn string, is bool)              { return "", false }
func (grok) verdict(string, string, int64, int64) turnVerdict { return turnVerdict{} }
func (grok) probe() *probe                                    { return nil }
func (grok) records(*Hook, string) bool                       { return true }
func (grok) served() bool                                     { return false }

func (grok) model(h *Hook) (m, e string) {
	// Its summary.json is there before the first prompt and has the effort; the record names the
	// model of each prompt only.
	if wire.IsID(h.RawSid) {
		sm, se := usage.GrokModel(usage.AccountOf(h.Agent).Dir, h.RawSid)
		pick(&m, &e, sm, se)
	}
	if m == "" {
		m = grokModel(h.recTail())
	}
	return m, e
}

func (grok) title(h *Hook) string {
	if wire.IsID(h.RawSid) {
		if t := usage.GrokTitle(usage.AccountOf(h.Agent).Dir, h.RawSid); t != "" {
			return t
		}
	}
	// 1.x has it beside the session's record.
	f := inputFile(h.TPath)
	if f != "" {
		s, _ := sys.Head(filepath.Join(filepath.Dir(f), "summary.json"), 65536)
		return jsonx.GetMap(s, "generated_title")["generated_title"]
	}
	return ""
}

func (grok) used(h *Hook) (u *usageLine, cost string) {
	if wire.IsID(h.RawSid) {
		cost = usage.GrokCost(usage.AccountOf(h.Agent).Dir, h.RawSid)
	}
	return nil, cost
}

func (grok) usedIn() func(h *Hook, dir, sid, file string) (*usageLine, string) {
	return func(_ *Hook, dir, sid, _ string) (*usageLine, string) { return nil, usage.GrokCost(dir, sid) }
}

// startedBy: the prompt id of a turn that it starts itself begins with a fixed word (static, 1.0.70).
func (grok) startedBy(h *Hook) (report string) {
	id := h.PromptID
	switch {
	case hasAny(id, "task-completed-", "subagent-completed-"):
		h.PromptBy, h.PromptReport = "task", true
		_, report, _ = strings.Cut(id, "-completed-")
	case hasAny(id, "bash-completed-", "monitor-completed-", "workflow-completed-"):
		h.PromptBy = "task"
	case hasAny(id, "scheduler-fired-"):
		h.PromptBy = "schedule"
	case hasAny(id, "parent-agent-message-", "parent-message-", "notifications-", "goal-summary-", "goal-classifier-nudge-", "plan-resume-"):
		h.PromptBy = "agent"
	}
	// Grok 1.0.77 runs each scheduled run as a background subagent: the turn its
	// result opens says how to drop the schedule, scheduler_delete("<id>") (the quotes
	// may still be escaped). Its Stop decides.
	if hasAny(id, "subagent-completed-") {
		if _, r, ok := strings.Cut(h.Prompt, "scheduler_delete("); ok {
			if r, ok = strings.CutPrefix(strings.TrimPrefix(r, "\\"), "\""); ok {
				if k := strings.IndexAny(r, "\"\\"); k >= 0 {
					r = r[:k]
				}
				if wire.IsID(r) && !strings.Contains(r, ":") {
					h.PromptSched = r
				}
			}
		}
	}
	return report
}

// grokModel is the model of the last prompt in updates tail s (SimpleTerm
// if/transcript-grok#model). Grok's record names no effort.
func grokModel(s string) (model string) {
	sys.Lines(s, func(l string) {
		if strings.Contains(l, "\"modelId\"") {
			var e string
			pick(&model, &e, jsonx.GetMap(l, "params.update._meta.modelId")["params.update._meta.modelId"], "")
		}
	})
	return model
}

func (grok) signals(*Hook) bool { return false }
func (grok) work(*Hook, *Job)   {}
