package hook

import (
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/AhMunGa/simpleterm-agent-hooks/internal/jsonx"
	"github.com/AhMunGa/simpleterm-agent-hooks/internal/sys"
	"github.com/AhMunGa/simpleterm-agent-hooks/internal/text"
	"github.com/AhMunGa/simpleterm-agent-hooks/internal/wire"
)

// What the agents' own records say of the turn that ended.

func asksUser(s string) bool { return text.Asks(s) }

// promptSum names the start of a prompt, to compare a scheduled one (Stop's
// session_crons) with the prompt a later UserPromptSubmit carries.
func promptSum(p string) string { return wire.Key(jsonx.Trim(p, 200, 800)) }

// indexed splits "<list>.<k>.<field>" with a list of one of the names.
func indexed(p string, names ...string) (k int, field string, ok bool) {
	for _, n := range names {
		r, ok := strings.CutPrefix(p, n+".")
		if !ok {
			continue
		}
		a, f, ok := strings.Cut(r, ".")
		v, num := sys.Uint(a)
		return int(v), f, ok && num && v < 64
	}
	return 0, "", false
}

// takeTasks reads the background work (the first ten tasks) and the schedules listed in
// facts. Claude Code 2.1.316 labels: work that reports back and wakes the agent
// (subagent, workflow, cloud session, MCP task), work that may run for good (shell,
// monitor, an idle teammate, labels we do not know), and its own housekeeping.
func (h *Hook) takeTasks(facts []jsonx.Line) {
	var ts [10]bgTask
	var typed [10]bool
	for _, l := range facts {
		if k, f, ok := indexed(l.P, "background_tasks", "backgroundTasks"); ok && k < 10 && l.T != 'j' {
			t := &ts[k]
			switch f {
			case "id":
				if wire.IsID(l.V) && !strings.ContainsAny(l.V, ".:") {
					t.ID = l.V
				}
			case "type":
				t.Type, typed[k] = l.V, true
			case "description":
				t.Desc = l.V
			case "command":
				t.Cmd = l.V
			}
		}
		if k, f, ok := indexed(l.P, "session_crons", "sessionCrons"); ok && l.T != 'j' {
			h.Crons.N = max(h.Crons.N, k+1)
			switch {
			case l.V == "":
			case f == "id":
				h.Crons.IDs = append(h.Crons.IDs, l.V)
			case f == "schedule" && k == 0:
				h.Crons.Sched = l.V
			case f == "prompt":
				h.Crons.Sums = append(h.Crons.Sums, promptSum(l.V))
			}
		}
	}
	for k, t := range ts {
		if !typed[k] || wire.Housekeeping(t.Type) {
			continue
		}
		t.K = k
		switch t.Type {
		case "subagent", "workflow", "cloud session", "MCP task":
			t.Finite = true
		case "shell":
			t.Svc = text.Service(t.Cmd)
		}
		h.BG = append(h.BG, t)
	}
}

// addFacts adds values a record gave to the event's.
func (h *Hook) addFacts(ls []jsonx.Line) {
	f := h.facts()
	h.Facts = append(f[:len(f):len(f)], ls...)
}

type factList struct {
	name string
	n    int
	out  []jsonx.Line
}

// add appends one item; empty values are left out.
func (f *factList) add(kv ...string) {
	p := f.name + "." + strconv.Itoa(f.n) + "."
	for k := 0; k+1 < len(kv); k += 2 {
		if kv[k+1] != "" {
			f.out = append(f.out, jsonx.Line{P: p + kv[k], T: 's', V: kv[k+1]})
		}
	}
	f.n++
}

// ordered is a set that keeps the order its members came in.
type ordered[T any] struct {
	ids []string
	m   map[string]*T
}

func (o *ordered[T]) put(id string) *T {
	if o.m == nil {
		o.m = map[string]*T{}
	}
	if o.m[id] == nil {
		o.ids = append(o.ids, id)
		o.m[id] = new(T)
	}
	return o.m[id]
}
func (o *ordered[T]) drop(id string) {
	if o.m[id] == nil {
		return
	}
	delete(o.m, id)
	for k, v := range o.ids {
		if v == id {
			o.ids = append(o.ids[:k:k], o.ids[k+1:]...)
			return
		}
	}
}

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
}

// agyTurn is who opened the turn that just ended and what is still left.
type agyTurn struct {
	by          string // user, schedule, task, agent; "" when no turn start was read
	ended       bool   // that turn is over, and no step of a next one is there yet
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
				t.by = r.by
				const mark = "\\nTask Description: "
				if k := strings.LastIndex(l, mark); k >= 0 && hasAny(l[k+len(mark):], "Cron: ", "Timer: ") {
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
					t.by = r.by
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
	r.ended = open
	crons, bg := factList{name: "session_crons"}, factList{name: "background_tasks"}
	for _, id := range tasks.ids {
		t := tasks.m[id]
		switch {
		case over[id]:
		case !t.sched:
			r.cmds++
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
			bg.add("id", id, "type", "subagent", "agent_type", t.kind, "description", t.role)
		}
	}
	r.crons, r.sched, r.subs, r.nsubs, r.agents = crons.out, crons.n, bg.out, bg.n, agents.m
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

// --- GitHub Copilot CLI ------------------------------------------------------------------------

var (
	reSchedID = regexp.MustCompile("\"data\":\\{[^}]*\"id\":([0-9]+)")
	reEvery   = regexp.MustCompile("\"intervalMs\":([0-9]+)")
)

type copShell struct{ cmd, desc string }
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
	callOf := map[string]string{}
	sys.Lines(s, func(l string) {
		is := func(t string) bool { return strings.Contains(l, "\"type\":\""+t+"\"") }
		in := func(v string) bool { return strings.Contains(l, v) }
		switch {
		case is("assistant.message"):
			if c := jsonx.Str(l, "content"); c != "" {
				last = c
			}
		case is("tool.execution_start"):
			id := jsonx.Str(l, "shellId")
			switch {
			case in("\"toolName\":\"stop_bash\""):
				shells.drop(id)
			case id == "" || !in("\"toolName\":\"bash\"") || !in("\"mode\":\"async\""):
			case in("\"detach\":true"):
				// No work to wait for, but its end wakes the agent too (measured on 1.0.109), so
				// a scheduled turn keeps its id like those of its other work.
				h.Cop.Det = append(h.Cop.Det, id)
			default:
				*shells.put(id) = copShell{jsonx.Str(l, "command"), jsonx.Str(l, "description")}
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

// codexPlan is the plan of this turn from the rollout (item_completed with item.type
// Plan, measured on 0.165.0), JSON-escaped.
func (h *Hook) codexPlan(rollout string) string {
	if rollout == "" || !wire.IsID(h.Tid) {
		return ""
	}
	s, _, _ := sys.Tail(rollout, recordMax)
	plan := ""
	sys.Lines(s, func(l string) {
		if !strings.Contains(l, "\"type\":\"item_completed\"") || !strings.Contains(l, "\"turn_id\":\""+h.Tid+"\"") {
			return
		}
		if k := strings.Index(l, "\"item\":{\"type\":\"Plan\""); k >= 0 {
			if t := jsonx.Str(l[k:], "text"); t != "" {
				plan = t
			}
		}
	})
	return plan
}
