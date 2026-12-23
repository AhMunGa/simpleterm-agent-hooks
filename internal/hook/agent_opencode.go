package hook

import (
	"io"
	"os"
	"strconv"
	"strings"

	"github.com/AhMunGa/simpleterm-agent-hooks/internal/ctl"
)

type openCode struct{}

func (openCode) app() string { return "opencode" }

// A child session's request comes from that session (SubParSession).
func (openCode) asks(*Hook) []subAsker { return nil }

func (openCode) watch(h *Hook) Watch {
	pid, _ := agentPid()
	return Watch{Pid: pid, At: h.Start}
}

// Its bridge tells of every answer.
func (openCode) window(*Hook, *Watch) window { return noWindow() }

func (openCode) ends(h *Hook) ending {
	switch h.Ev {
	case evAnswered:
		if r := cleanID(h.ReqIn); r != "" {
			return ending{what: endRequest, out: "terminal", req: r}
		}
		return ending{}
	case evToolEnd, evToolFail:
		return ending{}
	}
	return endsUsual(h)
}

func (openCode) handed(h *Hook) string { return "r " + h.ReqIn }

// --- its events ---------------------------------------------------------------------------------

func (openCode) reads() []string {
	w := strings.Fields(claudeFields + " turn_by oc_tab.bind oc_tab.bg oc_tab.st oc_tab.n oc_tab.pid view_state")
	for k := range 8 {
		w = append(w, "oc_tab.cl."+strconv.Itoa(k))
	}
	return w
}

func (openCode) event(h *Hook) event { return usualEvents[h.Event] }

func (openCode) unread(*Hook) bool                        { return true }
func (openCode) input(_ []string, stdin io.Reader) string { return readInput(stdin) }

func (openCode) runBy(mode string) (agent, as string) { return "", mode }

func (openCode) prompts(h *Hook) prompting {
	return promptIf(h.Ev == evAsk || h.Ev == evNotice || h.Ev == evForm)
}

func (openCode) early(h *Hook) reach {
	// The plugin runs this program from the server process of the session (ctl/owner.go).
	ctl.NoteServer(h.RawSid, os.Getppid())
	if h.Ev == evAnswered {
		return reachWaits
	}
	return reachAll
}

func (openCode) enter(h *Hook) bool {
	h.takeTasks(h.facts())
	return true
}

func (openCode) on(h *Hook) {
	switch h.Ev {
	case evAsk:
		h.permission("oc_perm", "shared")
	case evForm:
		// form.created (a question): an alert, answered in the terminal.
		h.MsgF = h.In.Question
		first(&h.MsgF, h.Last)
		h.ask("oc_form")
		h.keepAlert(h.Rid, "r "+h.ReqIn)
		h.alert("question")
	case evNotice:
		h.MsgF = h.Last
		h.prep(nil)
		h.alert("question")
	case evStop:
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
	case evPrompt:
		h.noteTurn()
		h.PromptBy = "user"
		h.turnMark()
		h.sendState("running", nil)
		h.sessTurn("running", "")
	case evView:
		// A TUI's screen shows the session now: its state once, though the same one went
		// last. An idle session at a pause gives none: idle would end the pause in the app.
		if v := h.In.View; v == "running" || (v == "idle" && !h.paused()) {
			h.StForce = true
			h.sendState(v, nil)
			h.StForce = false
		}
	case evFail:
		h.noteTurn()
		if b := h.In.TurnBy; b == "schedule" || b == "user" {
			h.PromptBy = b
			h.turnMark()
		}
		h.failed(h.told(), h.Last)
		h.sessTurn("idle", "")
	case evCancel:
		// The plugin's report of session.execution.interrupted for the session's own turn
		// (Esc): no succeeded follows. The turn ends as an interrupt, idle with turn.end
		// interrupt and no alert, as at Claude Code's Esc and Grok's StopCancelled.
		h.interrupted()
	}
}
