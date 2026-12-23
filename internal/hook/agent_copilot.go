package hook

import (
	"io"
	"os"
	"strings"
	"time"

	"github.com/AhMunGa/simpleterm-agent-hooks/internal/jsonx"
	"github.com/AhMunGa/simpleterm-agent-hooks/internal/sys"
	"github.com/AhMunGa/simpleterm-agent-hooks/internal/wire"
)

// Copilot CLI 1.0.118: the session's events.jsonl has each request, with the sub-agent's id and an id of
// its own, and its answer.
type copilot struct{}

func (copilot) app() string { return "copilot-cli" }

func (copilot) asks(h *Hook) (may []subAsker) {
	rec := h.copilotRecord()
	if h.NType != "permission_prompt" || rec == "" || len(h.subIDs()) == 0 {
		return nil
	}
	told := h.askedIDs()
	pid, _ := agentPid()
	tellsSoon(func(last bool) bool {
		s, size := lastOf(rec)
		id, req, found := copilotOpen(s, h.Last, time.Now(), told, last)
		if found && wire.IsID(id) {
			may = []subAsker{{id: id, kind: sys.Line(h.run(sidKey(id)+".subof"), 3),
				w: Watch{Pid: pid, At: h.Start, File: rec, Off: size - int64(len(s)), Asked: req}}}
		}
		return found
	})
	return may
}

func (copilot) watch(h *Hook) Watch {
	pid, _ := agentPid()
	return Watch{Pid: pid, At: h.Start}
}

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
func (copilot) handed(*Hook) string { return "n" }

// copilotOpen is who asks ("" for the session itself) and the id of the open request in events s
// that the notification's text names; else of the one asked last, within the last seconds, but one with
// another command only at last: its own may still come. One that was told already is another's.
func copilotOpen(s, text string, now time.Time, told map[string]bool, last bool) (id, rid string, ok bool) {
	type asked struct {
		rid, id string
		named   bool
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
				open = append(open, asked{rid, g["agentId"], named})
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
		return "", "", false
	}
	return open[best].id, open[best].rid, true
}

// --- its events ---------------------------------------------------------------------------------

func (copilot) reads() []string {
	return strings.Fields("hookName hook_event_name hookEventName sessionId session_id cwd transcriptPath transcript_path message notification_type " +
		"toolName tool_name agentId agent_id agentType agent_type agentDisplayName parentAgentId parent_agent_id stopReason prompt reason " +
		"error.message error.name error stop_hook_active timestamp recoverable errorContext error_context toolCallId")
}

// Its own names; a Claude-format hook has the usual ones. Its permissionRequest is none of them (on).
var copilotEvents = map[string]event{"preToolUse": evToolStart, "postToolUse": evToolEnd, "notification": evNotice,
	"agentStop": evStop, "userPromptSubmitted": evPrompt, "sessionStart": evStart, "sessionEnd": evEnd,
	"subagentStart": evSubStart, "subagentStop": evSubStop, "errorOccurred": evError, "PermissionRequest": evOther}

// event: our Copilot hooks name it on the command line; a Claude-format hook (the Claude Code plugin given to
// Copilot) has it in the input.
func (copilot) event(h *Hook) event {
	if h.Mode != "" {
		h.Event = h.Mode
	}
	if e, ok := copilotEvents[h.Event]; ok {
		return e
	}
	return usualEvents[h.Event]
}

// unread: Copilot runs postToolUse after every tool call, for nothing but ending a kept wait. And its
// session's end clears the tab before anything else, but not for a Copilot CLI that another agent's session
// ran (ours).
func (copilot) unread(h *Hook) bool {
	if h.Mode == "postToolUse" && !hasWaits(h.runDir(), "copilot") {
		return false
	}
	if h.Mode == "sessionEnd" && h.look().Origin().Under == "" {
		copilotClear()
	}
	return true
}

func (copilot) input(_ []string, stdin io.Reader) string { return readInput(stdin) }

func (copilot) runBy(mode string) (agent, as string) { return "", mode }

func (copilot) prompts(h *Hook) prompting {
	return promptIf(h.Ev == evNotice || (h.Ev == evToolStart && (h.Tool == "exit_plan_mode" || h.Tool == "ask_user")))
}

func (copilot) early(h *Hook) reach {
	if h.Ev == evEnd && h.Mode == "" {
		copilotClear()
	}
	if h.Mode == "postToolUse" {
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
	case evNotice, evToolStart:
		// Its approval comes as its session's (1.0.118), before that under its own id.
		if p := sys.Line(h.run(h.Sid+".subof"), 1); wire.IsID(p) {
			return h.Ev == evNotice && h.liftTo(p)
		}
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
			h.ask("cop_plan")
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
		h.MsgF = h.Last
		h.ask("cop_notif")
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
				h.failWatch("cop", rec, "")
			}
			return
		}
		h.noteTurn()
		h.failed(h.told(), h.Last)
		h.sessTurn("idle", "")
	}
}

// --- its answers --------------------------------------------------------------------------------

func (copilot) waitKey() string                                { return "claude_wait" }
func (copilot) undecided(*Hook) string                         { return "" }
func (copilot) sequences() bool                                { return false }
func (copilot) questions() askFields                           { return usualQuestions }
func (copilot) settles(*Hook) []string                         { return nil }
func (copilot) others(*Hook, string) (ids []string, told bool) { return nil, false }
func (copilot) cut() string                                    { return "gone" }
func (copilot) stands(*Hook, int, string) standing             { return untold{} }
func (copilot) give(*Hook, choice) string                      { return "" }
