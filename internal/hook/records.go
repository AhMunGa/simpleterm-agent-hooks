package hook

import (
	"slices"
	"strconv"
	"strings"

	"github.com/AhMunGa/simpleterm-agent-hooks/internal/jsonx"
	"github.com/AhMunGa/simpleterm-agent-hooks/internal/sys"
	"github.com/AhMunGa/simpleterm-agent-hooks/internal/text"
	"github.com/AhMunGa/simpleterm-agent-hooks/internal/wire"
)

// What the agents' own records say of the turn that ended.

// asksUser: it ends with a question mark (basis).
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
// (subagent, workflow, cloud session, MCP task, teammate, a monitor's events), a shell, which does
// too, unless it serves for good (serves.go), and its own housekeeping, which is not counted.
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
			case "pid":
				n, _ := sys.Uint(l.V)
				t.Pid = int(n)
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
		t.Svc = t.Type == "shell" && h.listed(".serve", t.ID)
		h.BG = append(h.BG, t)
	}
}

// addFacts adds values a record gave to the event's.
func (h *Hook) addFacts(ls []jsonx.Line) {
	f := h.facts()
	h.Facts = append(f[:len(f):len(f)], ls...)
}

// setFact gives a value of the event in place of the one it had, "" none.
func (h *Hook) setFact(p, v string) {
	h.Facts = slices.DeleteFunc(slices.Clone(h.facts()), func(l jsonx.Line) bool { return l.P == p })
	if v != "" {
		h.addFacts([]jsonx.Line{{P: p, T: 's', V: jsonx.Esc(v)}})
	}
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
