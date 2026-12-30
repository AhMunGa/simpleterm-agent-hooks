package hook

import (
	"encoding/gob"
	"errors"
	"os"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/AhMunGa/simpleterm-agent-hooks/internal/sys"
	"github.com/AhMunGa/simpleterm-agent-hooks/internal/wire"
)

// Job is work that goes on after the hook has answered the agent. There is no
// daemon: a run writes its jobs to one file that only the user can read and starts
// one detached child (simpleterm-hook __bg <file>), which deletes the file, does the
// jobs side by side and ends. Every kind of job has a limit of its own.
type Job struct {
	Kind       string
	H          *Hook
	Ev         *Event
	Scope      string   // send: all, tunnel or relay
	Hold       holds    // send: the relay links the levels keep it from (holdRelays)
	Skip       []string // send to the relays (a request's alert): the link ids its tunnels left out
	File, Text string   // send: written once a link took the event
	To         []Addressed
	A          []string     // the job's words, as its kind has them (a file, a rid, a version)
	P          []wire.Param // offer: what its request has besides
	N          int64        // the job's number, as its kind has it (seconds, a size, a time)
}

// route is the route of a send to the relays alone: the request that sends it asked the
// tunnels, and its event carries fast as their answers said.
func (j *Job) route() route {
	rt := route{skip: map[string]bool{}, fast: j.Ev.Fast, away: j.Ev.NoTunnel}
	for _, id := range j.Skip {
		rt.skip[id] = true
	}
	return rt
}

// later adds a job with this run's state as it is now.
func (h *Hook) later(j Job) {
	c := *h
	c.jobs = nil
	j.H = &c
	h.jobs = append(h.jobs, j)
}

// flush starts the child for the jobs so far.
func (h *Hook) flush() {
	if len(h.jobs) == 0 {
		return
	}
	jobs := h.jobs
	h.jobs = nil
	name := "job."
	if slices.ContainsFunc(jobs, func(j Job) bool { return j.Kind == "stops" }) {
		name = "watch." // (so a list of processes tells one that lasts as long as a turn)
	}
	path := h.run(name + strconv.Itoa(os.Getpid()) + "." + wire.RandHex(4))
	if err := writeJobs(path, jobs); err != nil {
		h.log("job write-failed")
		_ = sys.Remove(path)
		return
	}
	if err := spawn(h.runDir(), "__bg", path); err != nil {
		h.log("job start-failed")
		_ = sys.Remove(path)
	}
}

func writeJobs(path string, jobs []Job) error {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	return errors.Join(gob.NewEncoder(f).Encode(jobs), f.Close())
}

// spawn starts this program again, detached, with nothing of the agent's: no
// standard streams and not its folder.
func spawn(dir string, args ...string) error { return spawnFed(dir, nil, args...) }

// spawnFed is spawn with in as the child's standard input (nil: none). A variable: a Go test
// runs the child's jobs in its own process, not the test program again.
var spawnFed = startChild

func startChild(dir string, in *os.File, args ...string) error {
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	mk := func() *exec.Cmd {
		c := exec.Command(exe, args...)
		c.Dir = dir
		if in != nil {
			c.Stdin = in
		}
		sys.Detach(c)
		return c
	}
	c := mk()
	if err = c.Start(); err != nil {
		c = mk()
		if !sys.DetachAgain(c) {
			return err
		}
		if err = c.Start(); err != nil {
			return err
		}
	}
	return c.Process.Release()
}

// RunJobs is the child: simpleterm-hook __bg <file>.
func RunJobs(path string) {
	f, err := os.Open(path)
	if err != nil {
		return
	}
	var jobs []Job
	err = gob.NewDecoder(f).Decode(&jobs)
	_ = f.Close()
	_ = sys.Remove(path)
	if err != nil {
		return
	}
	sys.IgnoreHup()
	var wg sync.WaitGroup
	for k := range jobs {
		// Nobody waits for the child: a relay that failed for a moment is tried again (toRelay).
		if jobs[k].H == nil {
			continue
		}
		jobs[k].H.retry = true
		wg.Go(func() { jobs[k].do() })
	}
	wg.Wait()
	for k := range jobs {
		if jobs[k].H != nil && atomic.LoadInt32(&jobs[k].H.logged) != 0 {
			jobs[k].H.trimLog()
			break
		}
	}
}

func (j *Job) do() {
	h := j.H
	defer func() {
		if recover() != nil {
			h.log("job", j.Kind, "failed")
		}
		h.flush()
	}()
	switch j.Kind {
	case "send":
		h.deliver(j)
	case "state":
		h.lateState(j)
	case "results":
		h.sendResults(j.To)
		h.carry()
	case "seats":
		if len(j.A) > 0 {
			h.tellSoon()
		} else {
			h.tellSeats()
		}
	case "fail":
		h.runFailWatch(j)
	case "mayask":
		h.goWithCall(j.A[0])
	case "follow":
		h.goOn(j.A[0])
	case "offer":
		h.offered(j.A[0], j.A[1], j.P)
	case "subover":
		h.subOver(j.A[0], j.A[1])
	case "done":
		h.lateDone(j)
	case "serves":
		h.serves(j)
	case "stops":
		h.stopWatch(j)
	case "ask":
		h.askJob(j)
	case "askguard":
		h.askGuard(j)
	case "version":
		h.runVersion(j.A[0], j.A[1])
	default:
		h.agent().work(h, j)
	}
}

// runVersion asks an executable for its version (15 seconds at most): the first
// dotted number, as the output's form is not measured.
func (h *Hook) runVersion(agent, exe string) {
	c := h.run("ver." + agent)
	defer sys.Remove(c + ".lock")
	out, _ := probeOutput(h, exe, "--version")
	v := reDotted.FindString(strings.ToValidUTF8(out[:min(len(out), 4096)], ""))
	if !verOK(v) {
		v = ""
	}
	_ = sys.Replace(c, exe+"\n"+v+"\n", 0o600)
}
