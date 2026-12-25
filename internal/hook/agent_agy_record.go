package hook

import (
	"regexp"
	"strings"
	"time"

	"github.com/AhMunGa/simpleterm-agent-hooks/internal/jsonx"
	"github.com/AhMunGa/simpleterm-agent-hooks/internal/sys"
)

// --- Antigravity CLI ------------------------------------------------------------------------

var (
	reSender    = regexp.MustCompile("sender=([0-9A-Za-z-]+/task-[0-9]+)")
	reAnySender = regexp.MustCompile("sender=([0-9A-Za-z_-]+) ")
	reIdle      = regexp.MustCompile("Subagent ([0-9A-Za-z_-]+) has gone idle")
	reTaskID    = regexp.MustCompile("task id: ([0-9A-Za-z-]+/task-[0-9]+)")
	reCancelled = regexp.MustCompile("Task \\\\\"([0-9A-Za-z-]+/task-[0-9]+)\\\\\" cancelled\\.")
	reConvID    = regexp.MustCompile("conversationId[^0-9A-Za-z]*([0-9A-Za-z][0-9A-Za-z_-]*)")
	reCreated   = regexp.MustCompile("\"created_at\" *: *\"([^\"]+)\"")
)

func sub1(re *regexp.Regexp, s string) string {
	if m := re.FindStringSubmatch(s); m != nil {
		return m[1]
	}
	return ""
}

// agyTask is background work an Antigravity turn started.
type agyTask struct {
	sched, timer bool
	desc, prompt string
	next         int64
	by           string
	role, kind   string
	turn         int // the turn that started it
}

// agyTurn is who opened the turn that just ended and what is still left.
type agyTurn struct {
	by          string // user, schedule, task, agent; "" when no turn start was read
	ended       bool   // that turn is over, and no step of a next one is there yet
	n           int    // how many turns were read
	old         bool   // whatever is left ran before that turn began
	crons, subs []jsonx.Line
	sched       int
	cmds, nsubs int
	first       string
	next        map[int]int64
	agents      map[string]*agyTask // every sub-agent of the record
}

// readAgyTurn reads Antigravity's record (transcript_full.jsonl, one step a line;
// measured on 1.5.5), its last 4 MiB. A PLANNER_RESPONSE without tool_calls ends a turn
// and the next step opens the next one: a person's USER_INPUT, or a SYSTEM_MESSAGE that a
// background task sent. The GENERIC result of the tool that started a task names it;
// "Cron: " or "Timer: " is a schedule, anything else a command. A timer ends with its
// message, a cron with "Cron schedule completed|cancelled", a command with "Task id ...
// finished", any of them with "Task ... cancelled.", a sub-agent by going idle.
func readAgyTurn(file string) (r agyTurn, ok bool) {
	if file == "" {
		return r, false
	}
	s, cut, err := sys.Tail(file, 4<<20)
	if err != nil {
		return r, false
	}
	var tasks, agents ordered[agyTask]
	over := map[string]bool{}
	var calls []agyTask
	called := 0
	open, first := !cut, cut
	is := func(l, t string) bool { return strings.Contains(l, "\"type\":\""+t+"\"") }
	byWho := func(t *agyTask) string {
		if t.sched || t.by == "schedule" {
			return "schedule"
		}
		return "task"
	}
	sys.Lines(s, func(l string) {
		if first {
			first = false
			return
		}
		sysMsg, generic, plan := is(l, "SYSTEM_MESSAGE"), is(l, "GENERIC"), is(l, "PLANNER_RESPONSE")
		if open {
			open, r.by = false, ""
			r.n++
			if is(l, "USER_INPUT") {
				r.by = "user"
			} else if sysMsg {
				r.by = "agent"
				if t := tasks.m[sub1(reSender, l)]; t != nil {
					r.by = byWho(t)
				} else if t := agents.m[sub1(reIdle, l)]; t != nil {
					r.by = byWho(t)
				}
			}
		}
		if generic && strings.Contains(l, "background task with task id: ") {
			if id := sub1(reTaskID, l); id != "" && tasks.m[id] == nil {
				t := tasks.put(id)
				t.by, t.turn = r.by, r.n
				const mark = "\\nTask Description: "
				if k := strings.LastIndex(l, mark); k >= 0 && !hasAny(l[k+len(mark):], "Cron: ", "Timer: ") {
					d, _, _ := strings.Cut(jsonx.StrAt(l, k+len(mark)), "\\n")
					t.desc = jsonx.Trim(d, 80, 320)
				} else if k >= 0 {
					d := jsonx.StrAt(l, k+len(mark))
					t.sched, t.timer = true, hasAny(d, "Timer: ")
					d, t.prompt, _ = strings.Cut(d, ", Prompt: ")
					d, _, _ = strings.Cut(d, "\\n")
					t.prompt, _, _ = strings.Cut(t.prompt, "\\n")
					t.desc = jsonx.Trim(d, 80, 80)
					// A timer's run is known for sure: its start and its length.
					if at, err := time.Parse(time.RFC3339, sub1(reCreated, l)); err == nil && t.timer {
						if d, err := time.ParseDuration(strings.TrimPrefix(t.desc, "Timer: ")); err == nil && d > 0 {
							t.next = at.Add(d).Unix()
						}
					}
				}
			}
		}
		if sysMsg {
			id := sub1(reSender, l)
			if t := tasks.m[id]; t != nil && (t.timer ||
				(t.sched && (strings.Contains(l, "content=Cron schedule completed") || strings.Contains(l, "content=Cron schedule cancelled"))) ||
				(!t.sched && strings.Contains(l, "content=Task id \\\""))) {
				over[id] = true
			}
			if id := sub1(reIdle, l); id != "" {
				over[id] = true
			}
		}
		// Sub-agents (invoke_subagent, measured on 1.5.16): the Role and TypeName of each
		// call in order, the conversation each "Created the following subagent:" names.
		if plan {
			const call = "\"name\":\"invoke_subagent\""
			for q := l; ; {
				k := strings.Index(q, call)
				if k < 0 {
					break
				}
				q = q[k+len(call):]
				a, _, _ := strings.Cut(q, "{\"name\":")
				calls = append(calls, agyTask{role: jsonx.Str(a, "Role"), kind: jsonx.Str(a, "TypeName")})
			}
		}
		if generic {
			if k := strings.Index(l, "Created the following subagent:"); k >= 0 {
				if id := sub1(reConvID, l[k:]); id != "" && agents.m[id] == nil {
					t := agents.put(id)
					if called < len(calls) {
						*t = calls[called]
					}
					called++
					t.by, t.turn = r.by, r.n
				}
			}
			if id := sub1(reCancelled, l); id != "" {
				over[id] = true
			}
		}
		if plan && !strings.Contains(l, "\"tool_calls\":[") {
			open = true
		}
	})
	r.ended, r.old = open, true
	crons, bg := factList{name: "session_crons"}, factList{name: "background_tasks"}
	for _, id := range tasks.ids {
		t := tasks.m[id]
		switch {
		case over[id]:
		case !t.sched:
			r.cmds++
			r.old = r.old && t.turn < r.n
			_, short, _ := strings.Cut(id, "/")
			bg.add("id", short, "type", "shell", "description", t.desc)
		default:
			if r.first == "" {
				r.first = t.desc
			}
			if t.next > 0 {
				if r.next == nil {
					r.next = map[int]int64{}
				}
				r.next[crons.n] = t.next
			}
			crons.add("id", id, "schedule", t.desc, "prompt", t.prompt)
		}
	}
	for _, id := range agents.ids {
		if t := agents.m[id]; !over[id] {
			r.old = r.old && t.turn < r.n
			bg.add("id", id, "type", "subagent", "agent_type", t.kind, "description", t.role)
		}
	}
	r.crons, r.sched, r.subs, r.nsubs, r.agents = crons.out, crons.n, bg.out, bg.n-r.cmds, agents.m
	return r, true
}

// agyParent is the conversation that started this one, for a sub-agent's: the sender of
// the message its record starts with (measured on 1.5.16). A schedule's or a command's
// message names <id>/task-<n> and the system's system: none.
func agyParent(file string) string {
	if file == "" {
		return ""
	}
	s, _ := sys.Head(file, 4096)
	l := sys.LineOf(s, 1)
	if p := sub1(reAnySender, l); strings.Contains(l, "\"type\":\"SYSTEM_MESSAGE\"") && p != "system" {
		return p
	}
	return ""
}
