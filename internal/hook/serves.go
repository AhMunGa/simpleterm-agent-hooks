package hook

import (
	"slices"
	"strings"
	"time"

	"github.com/AhMunGa/simpleterm-agent-hooks/internal/jsonx"
	"github.com/AhMunGa/simpleterm-agent-hooks/internal/sys"
	"github.com/AhMunGa/simpleterm-agent-hooks/internal/wire"
)

// A turn that ends beside work the agent started is a pause: the agent wakes from it by itself, however long
// it takes, and no done goes for it (the user's decision, AhMunGa/simple-term#2237). A server is the exception: it
// never ends, so nothing wakes the agent, and the turn is over. Whether a command serves is told by its state,
// never by its words: sys.Load, at the processes that its id or its output file leads to.

// keepOutput keeps where the output of background command id goes: <session>.out, "<id> <file>" a line, the last
// 64 of them.
func (h *Hook) keepOutput(id, file string) {
	if !wire.IsID(id) || file == "" {
		return
	}
	f := h.run(h.Sid + ".out")
	s, _ := sys.Head(f, 65536)
	ls := strings.Split(strings.TrimSuffix(s, "\n"), "\n")
	if ls[0] == "" {
		ls = nil
	}
	ls = append(ls, id+" "+jsonx.Path(file))
	_ = sys.Write(f, strings.Join(ls[max(len(ls)-64, 0):], "\n")+"\n")
}

// output is that file of command id, "" where it was not told.
func (h *Hook) output(id string) (file string) {
	s, _ := sys.Head(h.run(h.Sid+".out"), 65536)
	sys.Lines(s, func(l string) {
		if k, v, ok := strings.Cut(l, " "); ok && k == id {
			file = v
		}
	})
	return file
}

// looks are the times after a turn's end at which its commands are looked at; a server is known at the second
// that finds it at rest. It may take a while to build before it opens its port.
var looks = [...]time.Duration{0, 10 * time.Second, 20 * time.Second, 40 * time.Second, time.Minute + 20*time.Second,
	3 * time.Minute, 6 * time.Minute, 10 * time.Minute}

// unknown are the commands of a pause of which it is not known whether they serve, with what leads to their processes.
func (h *Hook) unknown() (out []*bgTask) {
	for k := range h.BG {
		t := &h.BG[k]
		if t.Type != "shell" || t.Svc {
			continue
		}
		if t.File == "" {
			t.File = h.output(t.ID)
		}
		if t.Pid > 0 || t.Host > 0 || t.File != "" {
			out = append(out, t)
		}
	}
	return out
}

// runHere has the commands of this turn's end be children of the agent, which says nowhere which process is which.
func (h *Hook) runHere() {
	agent, _ := agentPid()
	for k := range h.BG {
		if h.BG[k].Type == "shell" {
			h.BG[k].Host = agent
		}
	}
}

// hosted gives such commands their processes: in the order in which they began, when the agent runs as many as its
// record has; else none of them is known.
func (h *Hook) hosted() {
	var of []*bgTask
	for k := range h.BG {
		if h.BG[k].Host > 0 {
			of = append(of, &h.BG[k])
		}
	}
	if len(of) == 0 {
		return
	}
	pids := sys.Commands(of[0].Host)
	for k, t := range of {
		if t.Pid = 0; len(pids) == len(of) {
			t.Pid = pids[k]
		}
	}
}

// lookForServers goes with the pause that has token when it has such a command, on a system that shows them. No link is
// needed: the app may be back before the done.
func (h *Hook) lookForServers(token string) {
	if !sys.ShowsLoad() || len(h.unknown()) == 0 {
		return
	}
	// The child has no input, and the agent is not above it.
	h.facts()
	h.common()
	pid, _ := agentPid()
	h.later(Job{Kind: "serves", A: []string{token, itoa(int64(pid))}})
}

// serves is the child's side: it writes down which commands serve (<session>.serve; the next Stop reads it), and
// once nothing else is left the turn is over: done goes, saying what still runs.
func (h *Hook) serves(j *Job) {
	f, start, before := h.run(h.Sid+".bg"), time.Now(), map[string]sys.Load{}
	mine := func() bool { return sys.Line(f, 3) == j.A[0] }
	for _, at := range looks {
		at = time.Duration(float64(at) * testSeconds("LOOK", 1).Seconds())
		if !sys.Sleep(time.Until(start.Add(at)), 15*time.Second, mine) {
			return
		}
		h.hosted()
		for _, t := range h.unknown() {
			if t.Pid == 0 && t.File == "" {
				delete(before, t.ID)
				continue
			}
			l, ok := sys.LoadOf(t.Pid, t.File)
			if b, again := before[t.ID]; ok && again && l.Serves(b) {
				t.Svc = sys.Append(h.run(h.Sid+".serve"), t.ID+"\n") == nil
			}
			before[t.ID] = l
		}
		// (A turn that a schedule started waits for the schedule too, and its end rings nowhere: stopFlow, stopDone.)
		bySchedule := h.TurnBy == "schedule"
		over := h.onlyServers() && (h.Crons.N == 0 || !bySchedule)
		if over && h.worksOn(j.A[1]) {
			continue // the next look tells, or the turn's own end
		}
		if over && !sys.Sleep(time.Until(start.Add(time.Duration(h.doneDelay())*time.Second)), 15*time.Second, mine) {
			return
		}
		if over && h.asksInstead(j.A[1], mine) {
			if mine() {
				_ = sys.Remove(f)
			}
			return
		}
		if over && sys.Remove(f) == nil {
			h.MsgF, h.NoMsg = h.doneMsg(h.bgSummary()), false
			h.prep(byForm, h.turnParams("done", h.Asks, true))
			scope := "all"
			if bySchedule {
				scope = "tunnel"
			}
			h.sendAgain("done", scope)
			return
		}
		if !over && len(h.unknown()) == 0 {
			return
		}
	}
}

// onlyServers: every command left serves, so the agent waits for nothing.
func (h *Hook) onlyServers() bool {
	return !slices.ContainsFunc(h.BG, func(t bgTask) bool { return !t.Svc })
}
