package hook

import (
	"io"
	"os"
	"strconv"
	"strings"

	"github.com/AhMunGa/simpleterm-agent-hooks/internal/ctl"
	"github.com/AhMunGa/simpleterm-agent-hooks/internal/sys"
	"github.com/AhMunGa/simpleterm-agent-hooks/internal/tabid"
	"github.com/AhMunGa/simpleterm-agent-hooks/internal/wire"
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
func (openCode) sees(*Hook) basis            { return byForm }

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

func (openCode) keepsTurns() bool { return false }

func (openCode) doing(*Hook, string, int) (string, int64) { return "", 0 }

// --- its events ---------------------------------------------------------------------------------

func (openCode) reads() []string {
	w := strings.Fields(claudeFields + " turn_by oc_tab.bind oc_tab.bg oc_tab.n oc_tab.pid view_state")
	for k := range 8 {
		w = append(w, "oc_tab.cl."+strconv.Itoa(k))
	}
	return w
}

func (openCode) event(h *Hook) event { return usualEvents[h.Event] }

func (openCode) begins(*Hook) bool                        { return true }
func (openCode) input(_ []string, stdin io.Reader) string { return readInput(stdin) }

func (openCode) foreign() bool { return false }

func (openCode) prompts(h *Hook) prompting {
	return promptIf(h.Ev == evAsk || h.Ev == evNotice || h.Ev == evForm)
}

func (openCode) early(h *Hook) reach {
	// The plugin runs this program from the server process of the session (ctl/owner.go).
	if h.Ev != evEnd {
		ctl.NoteServer(h.RawSid, os.Getppid())
	}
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
		h.ask(byForm, "oc_form")
		h.keepAlert(h.Rid, "r "+h.ReqIn)
		h.alert("question")
	case evNotice:
		h.MsgF = h.Last
		h.prep(byForm, nil)
		h.alert("question")
	case evStop:
		// Who started the turn is known only at its end: turn_by, from what the session's
		// inbox handed the execution. Without it, shells that were open at the last Stop do
		// not hold this one back.
		h.noteTurn()
		h.ocTurnBy()
		h.stopFlow()
		h.sessTurn("idle", "")
	case evPrompt:
		h.noteTurn()
		h.PromptBy = "user"
		h.turnMark()
		h.spokenTo(tabid.Person)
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
		h.ocTurnBy()
		h.failed(h.told(), h.Last)
		h.sessTurn("idle", "")
	case evCancel:
		// The plugin's report of session.execution.interrupted for the session's own turn
		// (Esc): no succeeded follows. The turn ends as an interrupt, idle with turn.end
		// interrupt and no alert, as at Claude Code's Esc and Grok's StopCancelled.
		h.interrupted()
	case evEnd:
		// It was deleted (session.deleted). OpenCode tells no other end.
		h.sessionOver()
	}
}

// ocTurnBy keeps who started the turn, where the plugin says it.
func (h *Hook) ocTurnBy() {
	if b := h.In.TurnBy; b == "schedule" || b == "user" || b == "task" {
		h.PromptBy = b
		h.turnMark()
	}
}

// --- its answers --------------------------------------------------------------------------------

func (openCode) waitKey() string        { return "opencode_wait" }
func (openCode) undecided(*Hook) string { return "" }
func (openCode) sequences() bool        { return false }
func (openCode) questions() askFields   { return usualQuestions }

// others: the plugin's bridge keeps them in run/oc.<session>.pending. Always and reject settle them too: these
// decisions are judged by the requests open now.
func (openCode) others(h *Hook, id string) (ids, settle []string) {
	s, _ := sys.Head(h.run("oc."+h.Sid+".pending"), 16384)
	sys.Lines(s, func(l string) {
		if wire.IsID(l) && l != id {
			ids = append(ids, l)
		}
	})
	return ids, []string{"allow_scope", "deny", "deny_reason"}
}

// cut: the bridge ends the hook when its prompt was answered.
func (openCode) cut() string { return "terminal" }

// shown: Windows has no signal for the bridge to send. The request is open while the bridge keeps it.
func (openCode) shown(h *Hook, _ int, id string) standing {
	if sys.Windows && has(h.others(""), id) {
		return ocPending{h, id}
	}
	return untold{}
}

type ocPending struct {
	h  *Hook
	id string
}

func (p ocPending) answered() string {
	if has(p.h.others(""), p.id) {
		return ""
	}
	return "not pending"
}

func (ocPending) leave(bool) {}

func (a openCode) way(h *Hook) way {
	return hookReply{h, func(c choice) string { return a.give(h, c) }}
}

// give: the plugin's bridge replies.
func (openCode) give(_ *Hook, c choice) string {
	switch c.act {
	case "allow", "deny":
		return "{" + field("decision", c.act) + "}"
	case "allow_scope":
		return "{\"decision\":\"allow\",\"scope\":\"always\"}"
	case "deny_reason":
		return "{\"decision\":\"deny\"," + field("message", c.reason) + "}"
	case "answer":
		if c.answers != "" {
			return "{\"decision\":\"answer\",\"answers\":" + c.answers + "}"
		}
	}
	return ""
}

// --- what is known of its sessions ---------------------------------------------------------------

func (openCode) version(h *Hook) (v, src string)                                   { return h.cachedVersion(h.Agent), "cache" }
func (openCode) config() (name, usual string)                                      { return "", "" }
func (openCode) mode(h *Hook) string                                               { return h.PMode }
func (openCode) model(*Hook) (model, effort string)                                { return "", "" }
func (openCode) title(h *Hook) string                                              { return h.OCTitle }
func (openCode) used(*Hook) (u *usageLine, cost string)                            { return nil, "" }
func (openCode) usedIn() func(h *Hook, dir, sid, file string) (*usageLine, string) { return nil }
func (openCode) startedBy(h *Hook) (report string)                                 { return h.startedUsual() }
func (openCode) joins(_, _ string) bool                                            { return false }
func (openCode) endedBy(*Hook)                                                     {}
func (openCode) lists() (tasks, schedules string)                                  { return "background_tasks", "session_crons" }
func (openCode) doneWait() int64                                                   { return 0 }
func (openCode) opens(string) (turn string, is bool)                               { return "", false }
func (openCode) verdict(string, string, int64, int64) turnVerdict                  { return turnVerdict{} }
func (openCode) probe() *probe                                                     { return nil }
func (openCode) served() bool                                                      { return true }

// speaks: the plugin gives the session's title in the place of its last words.
func (openCode) speaks() bool { return false }

// records: only with the tab claims, and only a root session (if/session-record#opencode2). A hook of another
// session of the service makes no record: a prompt does.
func (openCode) records(h *Hook, f string) bool {
	return h.OC.Claims != "" && h.SubParSession == "" && (h.Ev == evPrompt || hasRecord(f))
}

func (openCode) signals(*Hook) bool { return false }
func (openCode) work(*Hook, *Job)   {}
