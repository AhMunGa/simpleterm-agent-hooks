// Package setup puts SimpleTerm's own files where each coding agent on this host reads its user's
// hooks (setup), tells what is there (status) and takes them away again (remove). A file is wholly
// ours: none of the user's or the agent's is edited. What an agent needs beyond files, it does itself,
// by its own commands (Codex).
//
// setup can be run again and again: what is as it should be is not written, and what a run that
// broke off left is mended by the next. New files are written before old ones go, so that at no
// moment nothing of ours is there. What it put where is on record (record.go), and nothing else counts
// as ours.
//
// What its user turned off in an agent stays off: setup leaves that agent as it is, asks it nothing and
// tells it as off, which is no failure. What they took out of an agent stays out: an update leaves it so and
// tells it as off too, and only their own setup puts it back.
package setup

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"time"

	"github.com/AhMunGa/simpleterm-agent-hooks/internal/sys"
	"github.com/AhMunGa/simpleterm-agent-hooks/internal/version"
)

// The states of an agent.
const (
	On      = "on"      // all of ours is there, as this program has it, and the agent runs it
	Half    = "half"    // some of it, or another form of it: setup mends that
	Missing = "missing" // the agent is here, nothing of ours
	Off     = "off"     // its user turned ours, or every hook, off in the agent, or took ours out of it (taken-out)
	Unknown = "unknown" // it could not be read
)

// Agent is one coding agent of this host.
type Agent struct {
	Agent     string `json:"agent"` // the app value of its events (SimpleTerm if/event-v2#fields)
	State     string `json:"state"`
	Why       string `json:"why,omitempty"`        // what keeps it from on (the codes of why); with on: partly-off; with off: taken-out, or none
	DaemonOff bool   `json:"daemon_off,omitempty"` // Codex: its shared server is turned off
	Bin       string `json:"bin,omitempty"`        // the agent's command where its installer puts it
}

// Report is the answer of setup, status and remove.
type Report struct {
	V       int     `json:"v"`
	OK      bool    `json:"ok"`
	Error   string  `json:"error,omitempty"`  // the run itself could not be done, as every admin command says it: no-home, busy, io, …
	Detail  string  `json:"detail,omitempty"` // of io: no-space, read-only, permission, …
	Version string  `json:"version"`
	On      *bool   `json:"on,omitempty"` // as Switch
	Agents  []Agent `json:"agents"`
}

// file is one file of ours: its path below the agent's folder, with slashes, and its text.
type file struct{ path, text string }

// host is this host as setup sees it.
type host struct {
	home string
	st   string // ~/.simpleterm
	rec  record
}

func here() (*host, bool) {
	home := sys.Home()
	if home == "" {
		return nil, false
	}
	h := &host{home: home, st: filepath.Join(home, ".simpleterm")}
	h.rec = h.load()
	return h, true
}

func (h *host) isOn() bool { return h.rec.On != nil && *h.rec.On }

func (h *host) in(p ...string) string { return filepath.Join(append([]string{h.home}, p...)...) }

const maxRead = 1 << 20

var (
	errNotOurs    = errors.New("a file of another's at our path")
	errNoCommand  = errors.New("the agent's command was not found")
	errCommand    = errors.New("the agent's command did not do it")
	errOldPlugin  = errors.New("the plugin of before is still there")
	errApproval   = errors.New("the agent does not run our hooks")
	errIncomplete = errors.New("not all of it is there")
	errPartOff    = errors.New("some of our hooks are turned off in the agent")
	errTakenOut   = errors.New("its user took ours out of the agent")
	errOffHere    = errors.New("SimpleTerm is off on this host")
)

const offHere = "off"

// words are the codes of why, in the order in which they are told where more than one holds.
var words = []struct {
	err  error
	word string
}{{errNotOurs, "not-ours"}, {errNoCommand, "no-command"}, {errCommand, "command-failed"}, {errOldPlugin, "old-plugin"},
	{errApproval, "not-approved"}, {errIncomplete, "incomplete"}, {errPartOff, "partly-off"}, {errTakenOut, "taken-out"}, {errOffHere, offHere}, {sys.ErrSymlink, "symlink"}, {sys.ErrNotFile, "not-a-file"},
	{sys.ErrNotOwn, "not-own"}, {sys.ErrBusy, "busy"}}

// why is the word for what kept an agent from on.
func why(err error) string {
	if w := wordOf(err); w != "" {
		return w
	}
	return sys.Why(err)
}

func wordOf(err error) string {
	for _, w := range words {
		if errors.Is(err, w.err) {
			return w.word
		}
	}
	return ""
}

// read is a file's text, "" and false when there is none.
func read(p string) (text string, there bool, err error) {
	text, err = sys.Head(p, maxRead)
	if errors.Is(err, fs.ErrNotExist) {
		return "", false, nil
	}
	return text, err == nil, err
}

// look tells how an agent is in all its places, with reads alone: on when it is on in each. A place
// that is off counts only when there is no other.
func (h *host) look(a agent) Agent {
	out := Agent{Agent: a.app(), Bin: a.bin(h)}
	var all []standing
	for _, p := range h.places(a, false) {
		all = append(all, p.look())
		p.more(p, &out)
	}
	if on := slices.DeleteFunc(slices.Clone(all), func(s standing) bool { return s.state == Off }); len(on) > 0 {
		all = on
	}
	some := false
	var err error
	for k, s := range all {
		some = some || s.some
		if err == nil {
			err = s.why
		}
		switch {
		case k == 0:
			out.State = s.state
		case s.state == Unknown || out.State == Unknown:
			out.State = Unknown
		case s.state != out.State:
			out.State = Half
		}
	}
	if out.State == Half && !some {
		out.State = Missing
	}
	if err == nil && out.State == Half {
		err = errIncomplete
	}
	if err != nil {
		out.Why = why(err)
	}
	return out
}

// Look tells how each agent of this host is, with reads alone: what the app reads at every connect.
func Look() []Agent {
	h, ok := here()
	if !ok {
		return []Agent{}
	}
	return h.agents()
}

func (h *host) agents() []Agent {
	out := []Agent{}
	for _, a := range agents {
		if len(h.places(a, false)) > 0 {
			out = append(out, h.look(a))
		}
	}
	return out
}

// Status is Look, and what only the agents themselves can say: whether Codex runs our hooks. It starts its command,
// but not where ours is not on.
func Status() Report {
	h, ok := here()
	if !ok {
		return Refused("no-home", "")
	}
	r := h.report()
	var heard []placed
	for k := range r.Agents {
		g := &r.Agents[k]
		if g.State != On && g.Why != why(errApproval) {
			continue
		}
		var err error
		for _, p := range h.places(byName(g.Agent), false) {
			was := p.rec.Approved
			if p.off(p) != allOff {
				err = errors.Join(err, p.ask(p))
			}
			if p.rec.Approved != was {
				heard = append(heard, *p.rec)
			}
		}
		if g.State = On; err != nil {
			g.State, g.Why = Half, why(err)
		} else if g.Why != why(errPartOff) {
			g.Why = ""
		}
	}
	h.remember(heard)
	return r
}

// remember keeps what Codex said when it was asked: state goes by that.
func (h *host) remember(heard []placed) {
	if len(heard) == 0 {
		return
	}
	unlock, err := hold(h.lockPath(), 2*time.Second)
	if err != nil {
		return
	}
	defer unlock()
	h.rec = h.load()
	for _, r := range heard {
		p := h.place(byName(r.Agent), r.Dir)
		p.rec.Approved = r.Approved
		p.keep()
	}
	_ = h.save()
}

// Refused is the answer of a run that could not be done.
func Refused(code, detail string) Report {
	return Report{V: 1, Error: code, Detail: detail, Version: version.Version, Agents: []Agent{}}
}

func refusedBy(err error) Report {
	if w := wordOf(err); w != "" {
		return Refused(w, "")
	}
	return Refused("io", sys.Why(err))
}

func (h *host) report() Report {
	return Report{V: 1, OK: true, Version: version.Version, On: h.rec.On, Agents: h.agents()}
}

// Run puts ours into every agent of this host and remembers that SimpleTerm is on here. ifOn: only
// where it is on already (the app's update without a tap, the program's own): an agent that came
// since gets it too, one that its user took ours out of does not, and a host where it was turned off, or never
// turned on, stays as it is, without a file or folder more.
func Run(ifOn bool) Report {
	h, ok := here()
	if !ok {
		return Refused("no-home", "")
	}
	if ifOn && !h.isOn() {
		return h.report()
	}
	return h.change(func() (map[string]error, error) {
		if ifOn && !h.isOn() {
			return nil, nil // turned off while this one waited
		}
		// First, so that a run that breaks off is finished by the next one without a tap: also with the agents it did
		// not get to that ours had been taken out of, which their user has back with this.
		if !ifOn {
			for _, r := range h.rec.Places {
				if p := (&place{byName(r.Agent), h, r.Dir, r}); p.takenOut() || r.Out {
					r.Put = false
					r.Out = false
				}
			}
		}
		if err := h.turn(true); err != nil {
			return nil, err
		}
		// A folder that is gone took ours with it, unless an installed agent was opted out before its folder existed.
		h.prune()
		bad := map[string]error{}
		for _, a := range agents {
			// (One that was installed and never started has no folder yet.)
			for _, p := range h.places(a, !a.found(h) && a.hasCommand()) {
				if ifOn && p.takenOut() {
					continue
				}
				if err := p.put(); err != nil && bad[a.app()] == nil {
					bad[a.app()] = err
				}
			}
		}
		h.oldRest()
		return bad, h.save()
	})
}

// Remove takes everything of ours out of every agent and remembers that SimpleTerm is off here: hooks
// that an agent still runs do nothing from then on (Silent). The program and ~/.simpleterm with its
// links stay.
func Remove() Report {
	h, ok := here()
	if !ok {
		return Refused("no-home", "")
	}
	return h.change(func() (map[string]error, error) {
		if err := h.turn(false); err != nil {
			return nil, err
		}
		bad := map[string]error{}
		for _, a := range agents {
			// Also from an agent that is not found any more: its folder can outlive it.
			for _, p := range h.places(a, true) {
				if err := errors.Join(p.take(), h.takeOldOf(p)); err != nil && bad[a.app()] == nil {
					bad[a.app()] = err
				}
			}
		}
		h.oldRest()
		return bad, h.save()
	})
}

// One is setup or remove for one agent (app), where SimpleTerm is on: the others stay as they are. Taken out so, it
// is as if its user had done it in the agent: an update leaves it out, and it comes back with this or with their
// own setup.
func One(app string, on bool) Report {
	h, ok := here()
	if !ok {
		return Refused("no-home", "")
	}
	a := byName(app)
	if a == nil {
		return Refused("bad-agent", "")
	}
	if !h.isOn() {
		return Refused(offHere, "")
	}
	return h.change(func() (map[string]error, error) {
		if !h.isOn() {
			return nil, errOffHere // turned off while this one waited
		}
		if on {
			h.prune()
		}
		var bad error
		for _, p := range h.places(a, !on || !a.found(h) && a.hasCommand()) {
			if on {
				if p.takenOut() || p.rec.Out {
					p.rec.Put = false
					p.rec.Out = false
				}
				bad = errors.Join(bad, p.put())
				continue
			}
			err := errors.Join(p.take(), h.takeOldOf(p))
			if err == nil && (sys.IsDir(p.dir) || samePath(p.dir, a.dir(h)) && (a.found(h) || a.hasCommand())) {
				p.rec.Out = true
				p.keep()
			}
			bad = errors.Join(bad, err)
		}
		return map[string]error{app: bad}, h.save()
	})
}

func (h *host) prune() {
	h.rec.Places = slices.DeleteFunc(h.rec.Places, func(r *placed) bool {
		if sys.IsDir(r.Dir) {
			return false
		}
		a := byName(r.Agent)
		return !(r.Out && samePath(r.Dir, a.dir(h)) && (a.found(h) || a.hasCommand()))
	})
}

// change runs one of them alone on this host and tells how the agents are then.
func (h *host) change(do func() (map[string]error, error)) Report {
	if err := sys.MkPrivate(h.st, filepath.Join(h.st, "run")); err != nil {
		return refusedBy(err)
	}
	unlock, err := hold(h.lockPath(), 90*time.Second)
	if err != nil {
		return refusedBy(err)
	}
	defer unlock()
	h.rec = h.load()
	bad, err := do()
	if err != nil {
		return refusedBy(err)
	}
	r := h.report()
	for k := range r.Agents {
		if g := &r.Agents[k]; bad[g.Agent] != nil {
			g.Why = why(bad[g.Agent])
			if g.State == On || g.State == Off {
				g.State = Half
			}
		}
	}
	return r
}

func (h *host) lockPath() string { return filepath.Join(h.st, "run", "setup.lock") }

// hold takes the lock of setup and remove. An agent's command can take longer than a lock of
// sys.Lock counts: it is renewed while this process lives.
func hold(path string, wait time.Duration) (func(), error) {
	unlock, err := sys.Lock(path, wait)
	if err != nil {
		return nil, err
	}
	stop, stopped := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(stopped)
		for {
			select {
			case <-stop:
				return
			case now := <-time.After(3 * time.Second):
				_ = os.Chtimes(path, now, now)
			}
		}
	}()
	return func() {
		close(stop)
		<-stopped
		unlock()
	}, nil
}

// Switch tells whether SimpleTerm was turned on on this host (setup) or off (remove); nil: neither,
// nobody has been asked. It is the host's, for every device of the user's.
func Switch() *bool {
	h, ok := here()
	if !ok {
		return nil
	}
	return h.rec.On
}

// Silent: SimpleTerm was turned off here, or taken out of this agent (app), so a hook that it still runs does
// nothing: one of a session that was open then, or of an agent that did not let go of ours.
func Silent(app string) bool {
	h, ok := here()
	if !ok || h.rec.On == nil {
		return false
	}
	if !*h.rec.On {
		return true
	}
	a := byName(app)
	if a == nil {
		return false
	}
	at := h.places(a, false)
	return len(at) > 0 && !slices.ContainsFunc(at, func(p *place) bool { return !p.takenOut() })
}
