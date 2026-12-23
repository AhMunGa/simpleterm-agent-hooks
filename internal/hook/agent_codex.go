package hook

import (
	"io"
	"strings"

	"github.com/AhMunGa/simpleterm-agent-hooks/internal/sys"
	"github.com/AhMunGa/simpleterm-agent-hooks/internal/wire"
)

type codex struct{}

func (codex) app() string { return "codex" }

// Every request names who asks.
func (codex) asks(*Hook) []subAsker { return nil }

func (codex) watch(h *Hook) Watch {
	pid, _ := agentPid()
	w := Watch{Pid: pid, At: h.Start, File: inputFile(h.TPath), Blind: true}
	w.Off = max(sys.Size(w.File), 0)
	return w
}

// window: Esc in it ends the sub-agent's turn and runs no hook; its rollout says so [measured 0.177.4, 0.180.0].
// A call that was allowed there is not to be seen (Watch.Blind): its own hook tells, 10 s later at most
// for one that goes on.
func (codex) window(_ *Hook, w *Watch) window {
	return recordWindow(w, func(s string) bool {
		return strings.Contains(s, "\"type\":\"turn_aborted\"") || strings.Contains(s, "\"type\":\"task_complete\"")
	})
}

func (codex) ends(h *Hook) ending {
	if h.titleReply() {
		return ending{}
	}
	return endsUsual(h)
}

func (codex) handed(*Hook) string { return "t" }

// --- its events ---------------------------------------------------------------------------------

func (codex) reads() []string {
	return strings.Fields("hook_event_name tool_name tool_input.command tool_input.file_path tool_input.description session_id cwd " +
		"last_assistant_message transcript_path stop_hook_active turn_id permission_mode prompt source status tool_use_id agent_id agent_type model")
}

func (codex) event(h *Hook) event { return usualEvents[h.Event] }

func (codex) unread(*Hook) bool                        { return true }
func (codex) input(_ []string, stdin io.Reader) string { return readInput(stdin) }

func (codex) runBy(mode string) (agent, as string) { return "", mode }

func (codex) prompts(h *Hook) prompting { return promptIf(h.Ev == evAsk) }

// early: a model call that went well is nothing to tell.
func (codex) early(h *Hook) reach {
	if h.Ev == evModelEnd && h.In.Status != "failed" {
		return reachNone
	}
	return reachAll
}

// enter: a later hook of a session ends its open plan question: the session went on. Not the Stop of its
// title generation, and not a subagent's hook.
func (codex) enter(h *Hook) bool {
	if h.AgentID == "" && !h.titleReply() && h.Ev != evEnd {
		h.planMoved("terminal")
		if h.Ev == evPrompt {
			h.planApproved()
		}
	}
	return true
}

func (codex) on(h *Hook) {
	rollout := inputFile(h.TPath)
	switch h.Ev {
	case evAsk:
		// Codex hides its prompt while the hook waits, a subagent's too.
		h.permission("codex_perm", "hidden")
	case evEnd:
		// It keeps the children of a hook that ended in time (measured), so the watch of its last turn
		// reads on, and nothing need be sent before this one ends.
		h.sessionOver()
		h.planMoved("gone")
		h.sendState("ended", nil)
	case evStart, evCompact:
		h.usageReport()
		if h.Ev == evStart {
			h.sessStart()
			h.sessModel()
		}
	case evPrompt:
		// The turn before ended on a failure still watched, with no hook: the state
		// comparison starts over, so this turn's running goes.
		if f := strings.Fields(sys.Line(h.run(h.Sid+".aw"), 1)); len(f) > 1 && f[1] != h.Tid {
			h.turnEnded()
		}
		h.newTurn(h.Prompt)
	case evModelEnd:
		if rollout != "" && wire.IsID(h.Tid) {
			h.failWatch("cx", rollout, h.Tid)
		}
	case evStop:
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

// codexNotify is the notify program of an older Codex: one event, its words in an argument.
type codexNotify struct{ script }

func (codexNotify) app() string { return codex{}.app() }

func (codexNotify) reads() []string {
	return strings.Fields("type cwd last-assistant-message input-messages.0")
}

func (codexNotify) event(h *Hook) event {
	h.Event = "notify"
	return evOther
}

// input: Codex may leave standard input open.
func (codexNotify) input(args []string, _ io.Reader) string {
	if len(args) > 0 && len(args[len(args)-1]) <= maxInput {
		return args[len(args)-1]
	}
	return ""
}

func (codexNotify) on(h *Hook) {
	if h.In.Kind == "agent-turn-complete" && !hasAny(h.In.FirstInput, "Generate a concise, single-line task title") {
		h.MsgF = h.Last
		h.prep(nil)
		h.alert("done")
	}
}

// --- its answers --------------------------------------------------------------------------------

func (codex) waitKey() string                                { return "codex_wait" }
func (codex) undecided(*Hook) string                         { return "" }
func (codex) sequences() bool                                { return false }
func (codex) questions() askFields                           { return usualQuestions }
func (codex) settles(*Hook) []string                         { return nil }
func (codex) others(*Hook, string) (ids []string, told bool) { return nil, false }
func (codex) cut() string                                    { return "gone" }
func (codex) stands(*Hook, int, string) standing             { return untold{} }

func (codex) give(h *Hook, c choice) string {
	switch c.act {
	case "allow":
		return h.permissionOutput(field("behavior", "allow"))
	case "deny":
		return h.permissionOutput(field("behavior", "deny") + "," + field("message", denied))
	case "deny_reason":
		return h.permissionOutput(field("behavior", "deny") + "," + field("message", c.reason))
	}
	return ""
}
