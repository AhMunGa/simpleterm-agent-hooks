package hook

import (
	"strconv"
	"time"

	"github.com/AhMunGa/simpleterm-agent-hooks/internal/sys"
	"github.com/AhMunGa/simpleterm-agent-hooks/internal/wire"
)

// Codex, Copilot CLI and Antigravity CLI run no hook of ours for a turn that the person stops (Esc, Ctrl+C), but write it
// into their record at once: it is read for as long as the turn goes on, once a second and after ten minutes less often (pace).

// turnLine is what a line of an agent's record says of the turn that goes on.
type turnLine int

const (
	turnNothing  turnLine = iota
	turnBegan             // one began: the turn that is watched, or the next with no prompt of a person's
	turnComplete          // it ended by itself: a Stop told of that, or a watch of its failure does
	turnStopped           // the person stopped it
)

// stopper is an agent that is watched so. stops gives what reads its lines, one after the other; since: when the turn began,
// in ms.
type stopper interface {
	stops(h *Hook, since int64) func(l string) turnLine
}

// stillStopper is a stopper whose record does not have every stop: stopsStill gives what tells, at a look, that the turn is
// over though no hook and no line said so.
type stillStopper interface {
	stopsStill(record string) func() bool
}

// watchStop starts the watch of the turn that begins, by the agent's record.
func (h *Hook) watchStop(record string) {
	if record == "" || h.AgentID != "" || h.SubID != "" {
		return
	}
	pid, _ := agentPid()
	since, err := strconv.ParseInt(h.In.Stamp, 10, 64) // (Copilot CLI: when the prompt was given)
	if err != nil {
		since = h.T0.UnixMilli() - 2000
	}
	// One a session: the watch that is named there goes on.
	if sys.Write(h.run(h.Sid+".stops"), h.Rid+"\n") == nil {
		h.later(Job{Kind: "stops", A: []string{record, itoa(sys.Size(record)), h.Rid, itoa(since)}, N: int64(pid)})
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
	since, _ := strconv.ParseInt(j.A[3], 10, 64)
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
	says, runs, next, stopped := a.stops(h, since), true, false, false
	line := func(l string, _ int) bool {
		switch says(l) {
		case turnBegan:
			// (What was stopped before it is the turn before: an agent may write some lines at once.)
			next, runs, stopped = next || !runs, true, false
		case turnComplete:
			runs = false
		case turnStopped:
			stopped = true
		}
		return true
	}
	still := func() bool { return false }
	if a, ok := a.(stillStopper); ok {
		still = a.stopsStill(j.A[0])
	}
	start, grew := time.Now(), time.Now()
	for pid := int(j.N); sys.Sleep(pace(start), 15*time.Second, mine); {
		// Where the agent's process is not known, a record that did not grow for an hour is nobody's any more.
		if pid > 0 && !sys.Alive(pid) || pid == 0 && time.Since(grew) > testSeconds("STOPS_QUIET", 3600) {
			return
		}
		if sys.Size(j.A[0]) > off {
			grew = time.Now()
			s, err := sys.From(j.A[0], off, most)
			if err != nil {
				return
			}
			n := wholeLines(s, line)
			if n == 0 && len(s) == most {
				n = most // a line longer than that: what is left of it says nothing
			}
			off += int64(n)
			if next && runs && !stopped {
				// No hook tells that a turn of a goal began, and the Stop before it wrote that the session rests. (One that is
				// over again had its own Stop.)
				h.Now = time.Now().Unix()
				h.sessTurn("running", "")
			}
			next = false
		}
		if stopped = stopped || still(); stopped && mine() {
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

// pace is how long a watch waits before it looks again: a window may stand all night, and a turn go on for hours.
func pace(start time.Time) time.Duration {
	if time.Since(start) > testSeconds("PACE_AFTER", 600) {
		return 5 * time.Second
	}
	return time.Second
}
