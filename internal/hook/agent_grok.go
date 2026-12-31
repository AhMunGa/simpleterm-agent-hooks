package hook

import (
	"io"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/AhMunGa/simpleterm-agent-hooks/internal/jsonx"
	"github.com/AhMunGa/simpleterm-agent-hooks/internal/sys"
	"github.com/AhMunGa/simpleterm-agent-hooks/internal/usage"
	"github.com/AhMunGa/simpleterm-agent-hooks/internal/ways"
	"github.com/AhMunGa/simpleterm-agent-hooks/internal/wire"
)

// Grok Build: the notification of a prompt comes 0.1 to 0.4 s after the asking call's own hook, under
// the session, and names neither the call nor whose it is. No record of it tells either: the hooks alone do (grokCalls)
// [measured 2.0.25].
type grok struct{}

func (grok) app() string { return "grok-build" }

func (grok) asks(h *Hook) []subAsker {
	subs := h.subIDs()
	if len(subs) == 0 {
		return nil
	}
	pid, _ := agentPid()
	return h.grokCalls(subs, h.askedIDs(), pid)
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

func (grok) watch(h *Hook) Watch {
	pid, _ := agentPid()
	return Watch{Pid: pid, At: h.Start}
}

// window: Grok's daemon has the request open as long as its window stands (grokHosted). Without it nothing shows the window:
// the end of the call, or of its turn, tells that it was answered.
func (grok) window(h *Hook, w *Watch) window {
	if w.File == "" {
		return noWindow()
	}
	return window{every: lookEvery, misses: 1, lost: 5, look: func(bool) see {
		g := h.grokHost(w.File)
		if g == nil {
			return seeLost
		}
		open, err := g.Open()
		if err != nil {
			g.Close()
			h.kept = nil
			return seeLost
		}
		if slices.ContainsFunc(open, func(a ways.GrokAsk) bool { return a.ID == w.Asked }) {
			return seeMine
		}
		return seeNone
	}}
}

// grokHost is the daemon behind socket that has the session of the request, kept while this process goes with it.
func (h *Hook) grokHost(socket string) *ways.Grok {
	if g, ok := h.kept.(*ways.Grok); ok {
		return g
	}
	g, err := ways.OpenGrok(hostCtx(), socket, h.RawSid)
	if err != nil {
		return nil
	}
	h.kept = g
	return g
}

// way: the daemon takes the answer for the request by its id, wherever the window is.
func (grok) way(h *Hook) way {
	if h.Watch.File == "" {
		return nil
	}
	g := h.grokHost(h.Watch.File)
	if g == nil {
		return nil
	}
	open, _ := g.Open()
	for _, a := range open {
		if a.ID == h.Watch.Asked {
			return grokWay{g, a}
		}
	}
	return nil
}

type grokWay struct {
	g   *ways.Grok
	ask ways.GrokAsk
}

func (g grokWay) takes() []string {
	switch g.ask.Kind {
	case ways.Permission:
		return []string{"allow", "deny", "deny_reason"}
	case ways.Question:
		return []string{"answer", "deny"}
	}
	return nil
}

func (g grokWay) hand(c choice) handed { return handedAs(g.g.Hand(hostCtx(), g.ask, c.asChoice())) }

// grokHosted tells of the requests that Grok's daemon has open in this session and that nobody was told of: the notification
// names none, the daemon has each whole. false: no daemon was reached, or it has none of that kind (a plan).
func (h *Hook) grokHosted(kind ways.Kind) bool {
	if !wire.IsID(h.RawSid) {
		return false
	}
	pid, above := agentPid()
	above = append(above, pid)
	for t, p := procs(), pid; len(above) < 8 && p > 1; {
		q, ok := t.Get(p)
		if !ok {
			break
		}
		p = q.Ppid
		above = append(above, p)
	}
	hosts := ways.FindGrok(hostCtx(), ways.GrokSockets(usage.AccountOf(h.Agent).Dir, above), h.RawSid)
	defer func() {
		for _, g := range hosts {
			g.Close()
		}
	}()
	stands, told := false, false // (one that was told of already is what a notification that comes again is about)
	if len(hosts) == 0 {
		return false
	}
	tellsSoon(func(bool) bool {
		for _, g := range hosts {
			open, _ := g.Open()
			for _, a := range open {
				if a.Kind != kind {
					continue
				}
				stands = true
				if sys.Take(h.run("grokask."+wire.Key(a.ID)), h.Rid+"\n", func(string) bool { return false }) {
					h.grokOffer(a, g.Socket, pid)
					told = true
				}
			}
		}
		return told
	})
	return stands
}

// grokOffer tells of request a, which the daemon behind socket has open.
func (h *Hook) grokOffer(a ways.GrokAsk, socket string, pid int) {
	c := *h
	c.jobs, c.Rid = nil, wire.RandHex(8)
	c.Watch = Watch{Pid: pid, At: h.Start, File: socket, Asked: a.ID}
	c.ToolUseID = a.Call
	// A sub-agent's: the hook before its call named the same call.
	for _, id := range h.subIDs() {
		if a.Call != "" && jsonx.Map(h.keptFacts(grokPre(id), time.Hour))["pre.toolUseId"].V == a.Call {
			by := h.grokSub(id, c.Watch)
			c.SubID, c.SubType, c.SubName, c.AwSid = by.id, by.kind, by.name, sidKey(by.id)
		}
	}
	c.Facts = append(slices.Clone(h.facts()), grokFacts(a)...)
	c.offer("grok_notif", c.agent().handed(&c), wire.Param{K: "ntype", V: h.NType})
	h.jobs = append(h.jobs, c.jobs...)
}

// grokTools are the names the hooks of these calls have.
var grokTools = map[string]string{"shell": "run_terminal_command", "edit": "edit_file", "delete": "delete_file", "read": "read_file",
	"fetch": "web_fetch", "search": "web_search", "question": "ask_user_question"}

// grokFacts are a request of the daemon's as the hook of its call has it (toolName, toolInput), for the event. What is shown is
// what the daemon will do: nothing of it is taken from elsewhere.
func grokFacts(a ways.GrokAsk) (f []jsonx.Line) {
	add := func(p, v string) {
		if v != "" {
			f = append(f, jsonx.Line{P: "pre." + p, T: 's', V: jsonx.Lines(v)})
		}
	}
	tool := grokTools[a.What]
	if a.What == "mcp" {
		tool = a.Fields["server"] + "__" + a.Fields["name"]
		args := a.Fields["args"]
		first(&args, "{}") // (the daemon leaves out what is empty)
		f = append(f, jsonx.Line{P: "pre.toolInput", T: 'j', V: jsonx.Esc(args)})
	}
	first(&tool, a.Fields["name"])
	first(&tool, a.Fields["tool"])
	add("toolName", tool)
	add("interactionId", a.ID)
	for k, q := range a.Questions {
		p := "toolInput.questions." + itoa(int64(k))
		add(p+".question", q.Prompt)
		if q.AllowMultiple {
			f = append(f, jsonx.Line{P: "pre." + p + ".multi_select", T: 'r', V: "true"})
		}
		for n, o := range q.Options {
			add(p+".options."+itoa(int64(n))+".label", o.Label)
		}
	}
	for _, k := range [...]string{"command", "path", "before", "after", "url", "query", "title"} {
		add("toolInput."+k, a.Fields[k])
	}
	return f
}

func (grok) sees(*Hook) basis { return byForm }

func (grok) ends(h *Hook) ending { return endsUsual(h) }

func (grok) handed(h *Hook) string {
	switch {
	case h.Watch.File != "" && h.ToolUseID != "":
		return "c " + h.ToolUseID // (grokHosted)
	case h.Watch.Blind && h.Watch.Asked != "":
		return "c " + h.Watch.Asked // (grokCalls)
	}
	return "n"
}

func (grok) keepsTurns() bool { return false }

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
		// Grok asks in its own prompt and takes no answer from a hook: its daemon has the request, and takes one (grokHosted).
		// Where that is not reached, and for the review of a plan, there is an alert alone.
		nt, call := h.NType, ""
		switch nt {
		case "permission_prompt":
			// The review of a plan comes as one too: it is the prompt of a call that is open.
			if h.keptCall("grokcall.exit_plan_mode") != "n" {
				nt, call = "plan", "exit_plan_mode"
			} else if h.MsgF = h.Last; h.Linked && h.grokHosted(ways.Permission) {
				return
			}
		case "elicitation_dialog":
			if h.MsgF = h.Last; h.Linked && h.grokHosted(ways.Question) {
				return
			}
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

func (grok) waitKey() string        { return "grok_wait" }
func (grok) undecided(*Hook) string { return "" }
func (grok) sequences() bool        { return false }
func (grok) questions() askFields {
	return askFields{path: "pre.toolInput.questions", q: "question", label: "label", free: true}
}
func (grok) others(*Hook, string) (ids, settle []string) { return nil, nil }
func (grok) cut() string                                 { return "gone" }
func (grok) shown(*Hook, int, string) standing           { return untold{} }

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
	if wire.IsID(h.RawSid) {
		sm, se := usage.GrokModel(usage.AccountOf(h.Agent).Dir, h.RawSid)
		pick(&m, &e, sm, se)
	}
	return m, e
}

func (grok) title(h *Hook) string {
	if !wire.IsID(h.RawSid) {
		return ""
	}
	return usage.GrokTitle(usage.AccountOf(h.Agent).Dir, h.RawSid)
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

func (grok) signals(*Hook) bool { return false }
func (grok) work(*Hook, *Job)   {}
