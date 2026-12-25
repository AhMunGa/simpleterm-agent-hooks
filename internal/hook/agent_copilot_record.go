package hook

import (
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/AhMunGa/simpleterm-agent-hooks/internal/jsonx"
	"github.com/AhMunGa/simpleterm-agent-hooks/internal/sys"
)

// --- GitHub Copilot CLI ------------------------------------------------------------------------

var (
	reSchedID = regexp.MustCompile("\"data\":\\{[^}]*\"id\":([0-9]+)")
	reEvery   = regexp.MustCompile("\"intervalMs\":([0-9]+)")
)

type copShell struct {
	cmd, desc string
	detached  bool
}
type copAgent struct{ kind, name string }
type copCron struct {
	prompt, sched string
	once          bool
}

// readCopilot reads Copilot's session events (events.jsonl, the last 2 MiB): the last
// answer and the background shells, subagents and schedules that have not ended, as the
// facts Claude Code would give (if/hook-events-turn#turn-end).
func (h *Hook) readCopilot() {
	f := inputFile(h.TPath)
	if f == "" {
		return
	}
	s, _, _ := sys.Tail(f, 2<<20)
	var shells ordered[copShell]
	var agents ordered[copAgent]
	var crons ordered[copCron]
	last, opened := "", false
	callOf, bash := map[string]string{}, map[string]copShell{}
	sys.Lines(s, func(l string) {
		is := func(t string) bool { return strings.Contains(l, "\"type\":\""+t+"\"") }
		in := func(v string) bool { return strings.Contains(l, v) }
		switch {
		case is("assistant.message"):
			if c := jsonx.Str(l, "content"); c != "" {
				last = c
			}
		case is("tool.execution_start"):
			if in("\"toolName\":\"stop_bash\"") {
				shells.drop(jsonx.Str(l, "shellId"))
			} else if in("\"toolName\":\"bash\"") {
				bash[jsonx.Str(l, "toolCallId")] = copShell{jsonx.Str(l, "command"), jsonx.Str(l, "description"), in("\"detach\":true")}
			}
		case is("tool.execution_complete"):
			// A command that runs on when its call returns, started so or longer than the call waited: its shell's id
			// and no exit code (measured on 1.0.129).
			id, c := jsonx.Str(l, "shellId"), bash[jsonx.Str(l, "toolCallId")]
			switch {
			case id == "" || c == copShell{} || in("\"shellExecution\":"):
			case c.detached:
				// No work to wait for, but its end wakes the agent too (measured on 1.0.109), so
				// a scheduled turn keeps its id like those of its other work.
				h.Cop.Det = append(h.Cop.Det, id)
			default:
				*shells.put(id) = c
			}
		case is("subagent.started"):
			id := jsonx.Str(l, "toolCallId")
			if a := jsonx.Str(l, "agentId"); a != "" {
				callOf[a] = id
			}
			if id != "" && in("\"executionMode\":\"background\"") {
				*agents.put(id) = copAgent{jsonx.Str(l, "agentType"), jsonx.Str(l, "agentDisplayName")}
			}
		case is("subagent.completed") || is("subagent.failed"):
			agents.drop(jsonx.Str(l, "toolCallId"))
		case is("session.schedule_created"):
			if id := sub1(reSchedID, l); id != "" {
				c := copCron{jsonx.Str(l, "prompt"), jsonx.Str(l, "cron"), in("\"recurring\":false")}
				if ms, err := strconv.ParseInt(sub1(reEvery, l), 10, 64); c.sched == "" && err == nil {
					c.sched = "every " + itoa(ms/1000) + "s"
				}
				if c.sched == "" {
					c.sched = "once"
				}
				*crons.put(id) = c
			}
		case is("session.schedule_cancelled"):
			crons.drop(sub1(reSchedID, l))
		case is("user.message"):
			src := jsonx.Str(l, "source")
			if r, ok := strings.CutPrefix(src, "schedule-"); ok && crons.m[r] != nil && crons.m[r].once {
				crons.drop(r)
			}
			// A subagent writes its own prompt to the same file: only the main ones count.
			if !hasAny(src, "agent-") {
				h.Cop, opened = copilotTurn{Src: ":" + src}, false
			}
		case is("hook.end"):
			opened = opened || (in("\"hookType\":\"userPromptSubmitted\"") && !in("\"agentId\":"))
		case is("system.notification"):
			done := is("shell_completed") || is("shell_detached_completed")
			if done {
				shells.drop(jsonx.Str(l, "shellId"))
			}
			// The notification that follows the turn start hook opens a turn, which reports
			// on the work it names; one without is handed to the running turn (measured).
			if opened {
				h.Cop.Rep, h.Cop.Det = "", nil
				if done {
					h.Cop.Rep = jsonx.Str(l, "shellId")
				} else if is("agent_idle") {
					h.Cop.Rep = callOf[jsonx.Str(l, "agentId")]
				}
			}
			opened = false
		}
	})
	cs, bg := factList{name: "session_crons"}, factList{name: "background_tasks"}
	for _, id := range crons.ids {
		cs.add("id", id, "schedule", crons.m[id].sched, "prompt", crons.m[id].prompt)
	}
	for _, id := range shells.ids {
		bg.add("id", id, "type", "shell", "description", shells.m[id].desc, "command", shells.m[id].cmd)
	}
	for _, id := range agents.ids {
		bg.add("id", id, "type", "subagent", "agentType", agents.m[id].kind, "description", agents.m[id].name)
	}
	if last != "" {
		h.TLast, h.Last = last, last
	}
	all := append(cs.out, bg.out...)
	h.addFacts(all)
	h.takeTasks(all)
}

// copilotSettled waits (1 s at most) until Copilot wrote the lines of the turn: it writes
// its record in batches, and the line of this hook's own start comes after them. A file
// with no such line at all is read as it is. (A test may make the second longer: its own
// lines come late on a loaded machine.)
func (h *Hook) copilotSettled() {
	f := inputFile(h.TPath)
	if f == "" || !jsonx.IsDigits(h.In.Stamp) || len(h.In.Stamp) > 16 {
		return
	}
	t := "\"timestamp\":" + h.In.Stamp
	for range 10 * testInt("SETTLE", 1) {
		s, _, _ := sys.Tail(f, tailMax)
		any, found := false, false
		sys.Lines(s, func(l string) {
			if strings.Contains(l, "\"type\":\"hook.start\"") {
				any = true
				found = found || (strings.Contains(l, "\"hookType\":\"agentStop\"") && (strings.Contains(l, t+",") || strings.Contains(l, t+"}")))
			}
		})
		if found || !any {
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
	h.log("agentStop: no hook.start line of its own in its record after 1 s; read as it is")
}
