package hook

import (
	"strings"
	"time"

	"github.com/AhMunGa/simpleterm-agent-hooks/internal/sys"
	"github.com/AhMunGa/simpleterm-agent-hooks/internal/wire"
)

// Codex, Copilot CLI and Antigravity CLI run no hook of ours for a turn that the person stops (Esc, Ctrl+C), but write it
// into their record at once: it is read once a second for as long as the turn goes on.

// turnLine is what a line of an agent's record says of the turn that goes on.
type turnLine int

const (
	turnNothing  turnLine = iota
	turnBegan             // another began, with no prompt of a person's
	turnComplete          // it ended by itself: a Stop told of that, or a watch of its failure does
	turnStopped           // the person stopped it
)

// stopper is an agent that is watched so. stops gives what reads its lines, one after the other.
type stopper interface {
	stops(h *Hook) func(l string) turnLine
}

// watchStop starts the watch of the turn that begins, by the agent's record.
func (h *Hook) watchStop(record string) {
	if record == "" || h.AgentID != "" || h.SubID != "" {
		return
	}
	pid, _ := agentPid()
	// One a session: the watch that is named there goes on.
	if sys.Write(h.run(h.Sid+".stops"), h.Rid+"\n") == nil {
		h.later(Job{Kind: "stops", A: []string{record, itoa(sys.Size(record)), h.Rid}, N: int64(pid)})
	}
}

// stopWatch is the child's side.
func (h *Hook) stopWatch(j *Job) {
	const most = 16 << 20 // read at once
	a, ok := h.agent().(stopper)
	if !ok {
		return
	}
	off, _ := sys.Uint(j.A[1])
	mark, name, goal := h.run(h.Sid+".turn"), h.run(h.Sid+".stops"), h.run(h.Sid+".goal")
	mine := func() bool {
		s, err := sys.Head(mark, 65536) // (Antigravity's turns have none: their Stop takes the name away)
		return sys.Line(name, 1) == j.A[2] && (err != nil || sys.LineOf(s, 4) == "open")
	}
	defer func() {
		if sys.Line(name, 1) == j.A[2] {
			_ = sys.Remove(name)
		}
	}()
	says, runs, stopped := a.stops(h), true, false
	line := func(l string, _ int) bool {
		switch says(l) {
		case turnBegan:
			runs = true
		case turnComplete:
			runs = false
		case turnStopped:
			stopped = true
		}
		return !stopped
	}
	for pid := int(j.N); sys.Sleep(time.Second, time.Second, mine) && (pid == 0 || sys.Alive(pid)); {
		if sys.Size(j.A[0]) > off {
			s, err := sys.From(j.A[0], off, most)
			if err != nil {
				return
			}
			n := wholeLines(s, line)
			if n == 0 && len(s) == most {
				n = most // a line longer than that: what is left of it says nothing
			}
			off += int64(n)
		}
		if stopped && mine() {
			h.Ev, h.Now, h.Rid, h.RidUsed = evCancel, time.Now().Unix(), wire.RandHex(8), false
			h.TS = h.Now
			h.refreshLinks()
			h.waitEnds()
			h.interrupted()
			h.turnCleanup()
		}
		// Its Stop, which came before, wrote whether a goal goes on.
		if stopped || (!runs && !sys.IsFile(goal)) {
			return
		}
	}
}

// aborted reads a record that has one word for a turn that was stopped, in a line of the session's own.
func aborted(word, other string) func(l string) turnLine {
	return func(l string) turnLine {
		if strings.Contains(l, word) && (other == "" || !strings.Contains(l, other)) {
			return turnStopped
		}
		return turnNothing
	}
}
