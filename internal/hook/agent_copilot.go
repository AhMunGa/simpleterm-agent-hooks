package hook

import (
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/AhMunGa/simpleterm-agent-hooks/internal/fault"
	"github.com/AhMunGa/simpleterm-agent-hooks/internal/jsonx"
	"github.com/AhMunGa/simpleterm-agent-hooks/internal/sys"
	"github.com/AhMunGa/simpleterm-agent-hooks/internal/tabid"
	"github.com/AhMunGa/simpleterm-agent-hooks/internal/usage"
	"github.com/AhMunGa/simpleterm-agent-hooks/internal/wire"
)

// Copilot CLI 1.0.118: the session's events.jsonl has each request, with the sub-agent's id and an id of
// its own, and its answer.
type copilot struct{}

func (copilot) app() string { return "copilot-cli" }

func (copilot) asks(h *Hook) (may []subAsker) {
	rec := h.copilotRecord()
	if h.NType != "permission_prompt" || rec == "" {
		return nil
	}
	told, subs := h.askedIDs(), len(h.subIDs()) > 0
	pid, _ := agentPid()
	tellsSoon(func(last bool) bool {
		s, size := lastOf(rec)
		id, req, line, found := copilotOpen(s, h.Last, time.Now(), told, last)
		if found {
			// What it asks for stands there by kind and field; the notification has a sentence.
			h.addFacts(jsonx.Facts(line))
		}
		w := Watch{Pid: pid, At: h.Start, File: rec, Off: size - int64(len(s)), Asked: req}
		if found && subs && wire.IsID(id) {
			may = []subAsker{{id: id, kind: sys.Line(h.run(sidKey(id)+".subof"), 3), w: w}}
		} else if found {
			h.Watch = w
		}
		return found
	})
	return may
}

func (copilot) watch(h *Hook) Watch {
	pid, _ := agentPid()
	return Watch{Pid: pid, At: h.Start}
}

// sees: its session's events.
func (copilot) sees(*Hook) basis { return byForm }

func (copilot) window(_ *Hook, w *Watch) window {
	return recordWindow(w, func(s string) (over bool) {
		sys.Lines(s, func(l string) {
			if strings.Contains(l, "\"permission.completed\"") {
				g := jsonx.GetMap(l, "type", "data.requestId")
				over = over || (g["type"] == "permission.completed" && cleanID(g["data.requestId"]) == cleanID(w.Asked))
			}
		})
		return over
	})
}

func (copilot) ends(h *Hook) ending { return endsUsual(h) }

func (copilot) handed(h *Hook) string {
	if id := jsonx.Map(h.facts())[wire.CopilotAsk+"toolCallId"].V; id != "" {
		return "c " + id
	}
	return "n"
}

// doing: Esc cancels a request and its turn with no hook; the session's events say so [measured 1.0.129].
func (copilot) keepsTurns() bool { return false }

func (copilot) doing(_ *Hook, id string, _ int) (string, int64) {
	return recordSays(filepath.Join(copilotHome(), "session-state", id, "events.jsonl"), []string{`"type":"abort"`}, []string{`"type":"user.message"`})
}

// copilotOpen is who asks ("" for the session itself), the id and the event of the open request in events
// s whose command the notification's text holds; else of the one asked last, within the last seconds, but one with
// another command only at last: its own may still come. One that was told already is another's.
func copilotOpen(s, text string, now time.Time, told map[string]bool, last bool) (id, rid, line string, ok bool) {
	type asked struct {
		rid, id, line string
		named         bool
	}
	var open []asked
	sys.Lines(s, func(l string) {
		if !strings.Contains(l, "\"permission.") {
			return
		}
		g := jsonx.GetMap(l, "type", "agentId", "timestamp", "data.requestId", "data.permissionRequest.fullCommandText")
		rid := g["data.requestId"]
		switch g["type"] {
		case "permission.completed":
			for k := range open {
				if open[k].rid == rid {
					open = append(open[:k:k], open[k+1:]...)
					break
				}
			}
		case "permission.requested":
			t, err := time.Parse(time.RFC3339Nano, g["timestamp"])
			cmd := g["data.permissionRequest.fullCommandText"]
			named := cmd != "" && strings.Contains(text, jsonx.Trim(cmd, 40, 160))
			if !told[cleanID(rid)] && (named || ((cmd == "" || last) && err == nil && now.Sub(t) < 5*time.Second)) {
				open = append(open, asked{rid, g["agentId"], l, named})
			}
		}
	})
	best := -1
	for k := range open {
		if best < 0 || open[k].named || !open[best].named {
			best = k
		}
	}
	if best < 0 {
		return "", "", "", false
	}
	return open[best].id, open[best].rid, open[best].line, true
}

// --- its events ---------------------------------------------------------------------------------

func (copilot) reads() []string {
	return strings.Fields("hookName hook_event_name hookEventName sessionId session_id cwd transcriptPath transcript_path message notification_type " +
		"toolName tool_name agentId agent_id agentType agent_type agentDisplayName parentAgentId parent_agent_id stopReason prompt reason " +
		"error.message error.name error stop_hook_active timestamp recoverable errorContext error_context toolCallId")
}

var copilotEvents = map[string]event{"preToolUse": evToolStart, "postToolUse": evToolEnd, "notification": evNotice,
	"agentStop": evStop, "userPromptSubmitted": evPrompt, "sessionStart": evStart, "sessionEnd": evEnd,
	"subagentStart": evSubStart, "subagentStop": evSubStop, "errorOccurred": evError}

// event: its hooks name it on the command line. (permissionRequest is none of these: on.)
func (copilot) event(h *Hook) event {
	h.Event = h.Mode
	return copilotEvents[h.Event]
}

// begins: Copilot runs postToolUse after every tool call, for nothing but ending a kept wait. And its
// session's end clears the tab before anything else, but not for a Copilot CLI that another agent's session
// ran (ours).
func (copilot) begins(h *Hook) bool {
	if h.Mode == "postToolUse" && !hasWaits(h.runDir(), "copilot") {
		return false
	}
	if h.Mode == "sessionEnd" && h.look().Origin().Under == "" {
		copilotClear()
	}
	return true
}

func (copilot) input(_ []string, stdin io.Reader) string { return readInput(stdin) }

func (copilot) foreign() bool { return false }

func (copilot) prompts(h *Hook) prompting {
	return promptIf(h.Ev == evNotice || (h.Ev == evToolStart && (h.Tool == "exit_plan_mode" || h.Tool == "ask_user")))
}

func (copilot) early(h *Hook) reach {
	if h.Ev == evToolEnd {
		return reachWaits
	}
	return reachAll
}

// enter: a sub-agent's hooks come under its own id (measured on 1.0.115).
func (copilot) enter(h *Hook) bool {
	switch h.Ev {
	case evSubStart:
		// Its own hooks come under its id, a request without agentId: known from here (ofSubAgent).
		// Line 3: what it is (whoAsks).
		if wire.IsID(h.AgentID) && wire.IsID(h.RawSid) && h.AgentID != h.RawSid {
			_ = sys.Write(h.run(sidKey(h.AgentID)+".subof"), h.RawSid+"\n\n"+jsonx.Trim(h.SubType, 64, 256)+"\n")
		}
	case evPrompt, evStop:
		if h.AgentID != "" && h.RawSid == h.AgentID {
			if h.Ev == evStop {
				_ = sys.Remove(h.run(h.Sid + ".subof"))
			}
			return h.Ev == evStop && h.liftTo(h.SubPar)
		}
	case evToolStart:
		// Its approval comes as its session's.
		return !wire.IsID(sys.Line(h.run(h.Sid+".subof"), 1))
	}
	return true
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

// stops: Ctrl+C [measured 1.0.129; Esc stops no turn]. A sub-agent's line names it. Lines may be written late: a stop from
// before this turn's prompt is the turn's before.
func (copilot) stops(_ *Hook, since int64) func(l string) turnLine {
	return func(l string) turnLine {
		if strings.Contains(l, "\"agentId\":\"") || !strings.Contains(l, "\"user.message\"") && !strings.Contains(l, "\"abort\"") {
			return turnNothing
		}
		switch g := jsonx.GetMap(l, "type", "timestamp"); g["type"] {
		case "user.message":
			return turnBegan
		case "abort":
			if t, err := time.Parse(time.RFC3339Nano, g["timestamp"]); err != nil || t.UnixMilli() >= since {
				return turnStopped
			}
		}
		return turnNothing
	}
}

func (copilot) on(h *Hook) {
	in := &h.In
	switch h.Ev {
	case evEnd:
		if h.Reason == "error" {
			if t, say, ok := h.copilotEnd(); ok {
				h.Last, h.TLast = "", ""
				h.failed(t, say)
			}
		}
		h.sessionEnd()
	// permissionRequest comes for calls whose prompt never shows too: until that can be told
	// from the hook it sends and prints nothing (Copilot's "no
	// decision").
	case evToolStart:
		switch h.Tool {
		case "exit_plan_mode":
			h.MsgF = jsonx.Map(h.facts())["toolArgs.summary"].V
			first(&h.MsgF, "plan ready")
			h.ask(byForm, "cop_plan")
			h.keepAlert(h.Rid, "c "+h.ToolUseID)
			h.alert("question")
		case "ask_user":
			// Its notification (elicitation_dialog) carries no question.
			h.keepFacts("pre.", "coppre", "toolArgs")
			_ = sys.Write(h.run(h.Sid+".coppre.id"), h.ToolUseID)
		}
	case evNotice:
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
		if match == "n" {
			match = h.agent().handed(h)
		}
		h.MsgF = h.Last
		if h.NType == "permission_prompt" && h.Linked && h.Watch.File != "" {
			h.offer("cop_notif", match)
			return
		}
		h.ask(byForm, "cop_notif")
		h.keepAlert(h.Rid, match)
		h.alert("question")
	case evPrompt:
		// A watch still running means the turn before ended on a failure, with no hook.
		if sys.IsFile(h.run(h.Sid + ".aw")) {
			h.turnEnded()
		}
		_ = sys.Remove(h.run(h.Sid + ".aw"))
		_ = sys.Remove(h.run(h.Sid + ".aw.sent"))
		h.newTurn(h.Prompt)
		h.watchStop(h.copilotRecord())
	case evStart:
		h.sessStart()
		if f := h.sessFile(); f != "" && !sys.IsFile(f+".json") {
			h.sessTurn("idle", "")
		}
		h.sessModel()
	case evStop:
		// A subagent's own stop is not the session's.
		if h.AgentID != "" {
			h.sendState("sub_stop", nil)
			return
		}
		h.noteTurn()
		h.copilotSettled()
		h.readCopilot()
		h.runHere() // (Measured, 1.0.129: each leads a group of its own.)
		h.stopFlow()
		h.sessTurn("idle", "")
	case evError:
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
				h.failWatch(rec, "")
			}
			return
		}
		h.noteTurn()
		h.failed(h.told(), h.Last)
		h.sessTurn("idle", "")
	}
}

// --- its answers --------------------------------------------------------------------------------

func (copilot) waitKey() string                             { return "copilot_wait" }
func (copilot) undecided(*Hook) string                      { return "" }
func (copilot) sequences() bool                             { return false }
func (copilot) questions() askFields                        { return usualQuestions }
func (copilot) others(*Hook, string) (ids, settle []string) { return nil, nil }
func (copilot) cut() string                                 { return "gone" }
func (copilot) shown(*Hook, int, string) standing           { return untold{} }

// way: Copilot CLI opens no way in for another program. Its permissionRequest hook runs before its rules do, for calls they
// allow as well and with nothing that tells them apart [measured 1.0.129], so it is not held; the answer to one request
// (session.permissions.handlePendingPermissionRequest) is there for its own process, --ui-server and its extensions alone.
// So the answer is a key in its pane, "1" (Yes, once) or Esc, where something types one there: the pane's multiplexer, on
// Windows the console it is in, wherever that is.
func (copilot) way(h *Hook) way {
	pane := h.tab().Typing(h.Watch.Pid, testSeconds("PW_READ", 5))
	f := jsonx.Map(h.facts())
	what := ""
	for _, k := range [...]string{"url", "fullCommandText", "fileName", "path", "toolTitle", "toolName"} { // (a command that opens a URL asks for that)
		first(&what, jsonx.Decode(f[wire.CopilotAsk+k].V))
	}
	if pane == nil || h.Watch.File == "" || h.Watch.Asked == "" || copilotFlat(what) == "" {
		return nil
	}
	args := jsonx.Decode(f[wire.CopilotAsk+"args"].V) // a tool's, which its window shows below the name
	if args == "{}" {
		args = ""
	}
	rec, req, call := h.Watch.File, h.Watch.Asked, f[wire.CopilotAsk+"toolCallId"].V
	k := &keyWay{h: h, pid: h.Watch.Pid, pane: pane,
		alone: func() bool { return readCopilotCalls(rec).alone(req, call) },
		over: func() (allowed, ok bool) {
			how := readCopilotCalls(rec).over[req]
			return strings.HasPrefix(how, "approved"), how != ""
		},
		asks: func(screen string) bool { return copilotShows(screen, what, args) },
		keys: map[string]tabid.Key{"allow": tabid.KeyOne, "deny": tabid.KeyEsc}}
	// No button that would do nothing: another call is at work, or the pane cannot be reached (its multiplexer's command is
	// not on the agent's PATH, say). What it shows is looked at when a decision comes.
	if !k.alone() {
		return nil
	} else if pane.Screen() == "" {
		h.log("no way into the pane")
		return nil
	}
	return k
}

// copilotCalls are the calls at work in a session and its requests, by its events.
type copilotCalls struct {
	work, open map[string]bool
	over       map[string]string // how a request ended
	read       bool
}

func readCopilotCalls(rec string) copilotCalls {
	c := copilotCalls{work: map[string]bool{}, open: map[string]bool{}, over: map[string]string{}}
	s, size := lastOf(rec)
	c.read = size > 0
	sys.Lines(s, func(l string) {
		if !strings.Contains(l, "\"tool.execution_") && !strings.Contains(l, "\"permission.") && !strings.Contains(l, "\"abort\"") {
			return
		}
		g := jsonx.GetMap(l, "type", "data.toolCallId", "data.requestId", "data.result.kind")
		switch call, req := g["data.toolCallId"], g["data.requestId"]; g["type"] {
		case "tool.execution_start":
			c.work[call] = true
		case "tool.execution_complete":
			delete(c.work, call)
		case "permission.requested":
			c.open[req] = true
		case "permission.completed":
			delete(c.open, req)
			how := g["data.result.kind"]
			first(&how, "over")
			c.over[req] = how
		case "abort":
			clear(c.work)
		}
	})
	return c
}

// alone: the request is open and no other call is at work: of several in one answer, all are written down before the first
// window, and the next window stands a moment after the one before.
func (c copilotCalls) alone(req, call string) bool {
	if !c.read || !c.open[req] || len(c.open) != 1 {
		return false
	}
	for id := range c.work {
		if id != call {
			return false
		}
	}
	return true
}

var (
	// (What a Windows console keeps of a character beyond U+FFFF is U+FFFD.)
	reCopilotLine = regexp.MustCompile("[\\s│┃─╭╮╰╯\\x{FFFD}\\x{10000}-\\x{10FFFF}]+")
	reCopilotPick = regexp.MustCompile("(?m)^[ │┃]*(❯?) *([1-9])[.] (.*?)[ │┃]*$")
)

// copilotFlat is a text without what a window changes of it: its spaces, the lines around it, characters that a console drops.
func copilotFlat(s string) string { return reCopilotLine.ReplaceAllString(s, "") }

// copilotShows tells whether a screen has the request, by what it is for and, where they are given, its arguments, and below them the
// choices, where 1 allows it this once ("Yes" and no more) and is a choice: with the last one marked, what is typed are words for the
// model. A request of which nothing is left to look for is on no screen.
func copilotShows(screen, what, args string) bool {
	if copilotFlat(what) == "" {
		return false
	}
	from, marked, last := -1, 0, 0
	for _, m := range reCopilotPick.FindAllStringSubmatchIndex(screen, -1) {
		n := int(screen[m[4]] - '0')
		if n == 1 {
			from, marked, last = -1, 0, 0
			if screen[m[6]:m[7]] == "Yes" {
				from = m[0]
			}
		} else if n != last+1 {
			from = -1
		}
		if last = n; m[2] < m[3] {
			marked = n
		}
	}
	if from < 0 || marked == 0 || marked == last {
		return false
	}
	above := copilotFlat(screen[:from])
	has := func(s string) bool {
		w := []rune(copilotFlat(s))
		return strings.Contains(above, string(w[:min(len(w), 60)]))
	}
	return has(what) && has(args)
}

// --- what is known of its sessions ---------------------------------------------------------------

func (copilot) version(*Hook) (v, src string)                                     { return os.Getenv("COPILOT_CLI_BINARY_VERSION"), "env" }
func (copilot) config() (name, usual string)                                      { return "COPILOT_HOME", "" }
func (copilot) mode(h *Hook) string                                               { return h.PMode }
func (copilot) usedIn() func(h *Hook, dir, sid, file string) (*usageLine, string) { return nil }
func (copilot) joins(_, _ string) bool                                            { return false }
func (copilot) speaks() bool                                                      { return true }
func (copilot) lists() (tasks, schedules string)                                  { return "background_tasks", "session_crons" }
func (copilot) doneWait() int64                                                   { return 0 }
func (copilot) verdict(l, turn string, at, cut int64) turnVerdict {
	return copilotLine(l, turn, at, cut)
}
func (copilot) probe() *probe              { return nil }
func (copilot) records(*Hook, string) bool { return true }
func (copilot) served() bool               { return false }

func (copilot) model(h *Hook) (m, e string) {
	m, e = copilotModel(h.recTail())
	if m == "" {
		// The start names the model chosen for the session; a long record has it only at its
		// head.
		if f := inputFile(h.TPath); f != "" {
			s, _ := sys.Head(f, 65536)
			hm, he := copilotModel(s)
			m = hm
			first(&e, he)
		}
	}
	return m, e
}

func (copilot) title(h *Hook) string {
	f := inputFile(h.TPath)
	// The session's name: a model-made title (interactive), else the first prompt.
	if f == "" {
		return ""
	}
	s, _ := sys.Head(filepath.Join(filepath.Dir(f), "workspace.yaml"), 65536)
	for _, l := range strings.Split(s, "\n") {
		if v, ok := strings.CutPrefix(l, "name:"); ok {
			v = strings.Trim(v, " \r")
			if v != "" && (v[0] == '"' || v[0] == '\'') {
				v = v[1:]
			}
			if n := len(v); n > 0 && (v[n-1] == '"' || v[n-1] == '\'') {
				v = v[:n-1]
			}
			return jsonx.Text(v, 120, 400)
		}
	}
	return ""
}

func (copilot) used(h *Hook) (u *usageLine, cost string) {
	a := usage.AccountOf(h.Agent)
	r := usage.CopilotEvents(inputFile(h.TPath))
	r.Merge(a.CopilotCache())
	if len(r.Windows) == 0 {
		return nil, ""
	}
	usage.CacheIn(h.StDir).Seen(a, usage.Report{Windows: append([]usage.Window{}, r.Windows...)})
	return &usageLine{Report: r}, ""
}

// startedBy: a scheduled prompt starts with [Scheduled prompt #<id>] (measured 1.0.109).
func (copilot) startedBy(h *Hook) (report string) {
	if hasAny(h.Prompt, "<system_notification>") {
		h.PromptBy = "task"
	} else if hasAny(h.Prompt, "[Scheduled prompt #") {
		h.PromptBy = "schedule"
	}
	return ""
}

func (copilot) endedBy(h *Hook) {
	// A prompt that starts like a scheduled one is a person's when the session's last
	// user.message has no schedule-<id> source.
	if r, ok := strings.CutPrefix(strings.TrimPrefix(h.Cop.Src, ":"), "schedule-"); h.TurnBy == "schedule" && h.Cop.Src != "" &&
		(!ok || r == "" || !jsonx.IsDigits(r[:1])) {
		h.TurnBy = "user"
	}
	// The work a notification reports on may be a scheduled turn's.
	if h.TurnBy == "task" && h.listed(".schedtasks", h.Cop.Rep) {
		h.TurnBy = "schedule"
	}
}

func (copilot) opens(l string) (turn string, is bool) {
	if !strings.Contains(l, "\"type\":\"user.message\"") {
		return "", false
	}
	return submatch(reMessageID, l), true
}

// copilotModel is the model and effort last named in events.jsonl text s by the session, not a
// sub-agent: its start or resume, a model change, an answer's model, a prompt's effort
// (SimpleTerm if/transcript-copilot#model).
func copilotModel(s string) (model, eff string) {
	sys.Lines(s, func(l string) {
		if strings.Contains(l, "\"agentId\"") {
			return
		}
		g := jsonx.GetMap(l, "type")
		switch g["type"] {
		case "session.start", "session.resume":
			g = jsonx.GetMap(l, "data.selectedModel", "data.reasoningEffort")
			pick(&model, &eff, g["data.selectedModel"], g["data.reasoningEffort"])
		case "session.model_change":
			g = jsonx.GetMap(l, "data.newModel", "data.reasoningEffort")
			pick(&model, &eff, g["data.newModel"], g["data.reasoningEffort"])
		case "assistant.message":
			pick(&model, &eff, jsonx.GetMap(l, "data.model")["data.model"], "")
		case "user.message":
			pick(&model, &eff, "", jsonx.GetMap(l, "data.responsesReasoning.effort")["data.responsesReasoning.effort"])
		}
	})
	return model, eff
}

// copilotTold is what a session.error of Copilot's record tells; say its text (escaped).
func copilotTold(l string) (t fault.Told, say string) {
	say = jsonx.Str(l, "message")
	t = fault.Told{Text: jsonx.Decode(say), Status: status(submatch(reCopStatus, l))}
	if strings.Contains(l, "\"remediation\":\"sign_in\"") {
		t.Names = append(t.Names, "unauthorized")
	}
	for _, re := range reCopNames {
		if n := submatch(re, l); n != "" {
			t.Names = append(t.Names, n)
		}
	}
	return t, say
}

// copilotLine judges a line of Copilot's record for a turn: fail, or end (another turn, or a
// reply from byte cut on, as one before is the turn's own).
func copilotLine(l, turn string, at, cut int64) (r turnVerdict) {
	switch {
	case strings.Contains(l, "\"type\":\"session.error\""):
		if m := reOrigin.FindStringSubmatch(l); m != nil && turn != "" && turn != "-" && m[1] != turn {
			return r
		}
		r.V = "fail"
		r.Told, r.Say = copilotTold(l)
	case strings.Contains(l, "\"type\":\"user.message\""),
		strings.Contains(l, "\"type\":\"assistant.message\"") && at >= cut:
		r.V = "end"
	}
	return r
}

func copilotHome() string {
	if d := os.Getenv("COPILOT_HOME"); d != "" {
		return d
	}
	return filepath.Join(sys.Home(), ".copilot")
}

// copilotRecord is Copilot CLI's record of this session (measured on 1.0.114), only for
// an id that is a plain folder name.
func (h *Hook) copilotRecord() string {
	if h.RawSid == "" || h.RawSid != h.Sid {
		return ""
	}
	f := filepath.Join(copilotHome(), "session-state", h.Sid, "events.jsonl")
	if !sys.IsFile(f) {
		return ""
	}
	return f
}

// copilotEnd: copilot -p ends a failed session with sessionEnd reason error. It gives what the
// turn's record says of the error, ok false when the watch sent that already. Copilot writes the
// record just after it starts this hook (0.07 s on 1.0.114): it is waited for 2 seconds at most.
func (h *Hook) copilotEnd() (t fault.Told, say string, ok bool) {
	mark := h.run(h.Sid + ".aw")
	turn, off := "", int64(-1)
	if f := strings.Fields(sys.Line(mark, 1)); len(f) > 3 && sys.Remove(mark) == nil {
		turn = f[1]
		if n, ok := sys.Uint(f[3]); ok {
			off = n
		}
	} else if sys.IsFile(mark + ".sent") {
		return t, "", false
	}
	// The last try's error, when the record says nothing.
	say = sys.Line(h.run(h.Sid+".cerr"), 1)
	t.Text = jsonx.Decode(say)
	first(&say, "error: the session ended on an error")
	rec := h.copilotRecord()
	if rec == "" {
		return t, say, true
	}
	if off < 0 {
		var found bool
		if off, turn, found = h.recordStart(rec, sys.Size(rec)); !found {
			return t, say, true
		}
	}
	for n := 0; n < 10; n++ {
		r, _, read := h.recordScan(rec, off, turn, 0, true)
		if r.V == "fail" {
			return r.Told, r.Say, true
		}
		if !read {
			break
		}
		time.Sleep(200 * time.Millisecond)
	}
	return t, say, true
}

var (
	reOrigin    = regexp.MustCompile("\"originatingMessageId\":\"([^\"\\\\]*)\"")
	reMessageID = regexp.MustCompile("\"messageId\":\"([A-Za-z0-9._:-]{1,128})\"")
	// Copilot's own words for an error and its provider's, the provider's first: they say more.
	reCopNames = [...]*regexp.Regexp{
		regexp.MustCompile("\"providerErrorCode\":\"([^\"\\\\]*)\""),
		regexp.MustCompile("\"providerErrorType\":\"([^\"\\\\]*)\""),
		regexp.MustCompile("\"errorType\":\"([^\"\\\\]*)\""),
	}
	reCopStatus = regexp.MustCompile("\"statusCode\":([0-9]{3})[^0-9]")
)

func (copilot) signals(*Hook) bool { return false }
func (copilot) work(*Hook, *Job)   {}
