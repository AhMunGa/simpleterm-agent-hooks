// Package setup puts SimpleTerm's own files where each coding agent on this host reads its user's
// hooks (setup), tells what is there (status) and takes them away again (remove). A file is wholly
// ours: none of the user's or the agent's is edited. What an agent needs beyond files, it does itself,
// by its own commands (Codex).
//
// setup can be run again and again: what is as it should be is not written, and what a run that
// broke off left is mended by the next. New files are written before old ones go, so that at no
// moment nothing of ours is there.
package setup

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/AhMunGa/simpleterm-agent-hooks/internal/sys"
	"github.com/AhMunGa/simpleterm-agent-hooks/internal/version"
)

// The states of an agent.
const (
	On      = "on"      // all of ours is there, as this program has it
	Half    = "half"    // some of it, or another form of it: setup mends that
	Missing = "missing" // the agent is here, nothing of ours
	Unknown = "unknown" // it could not be read
)

// Agent is one coding agent of this host.
type Agent struct {
	Agent     string `json:"agent"` // the app value of its events (SimpleTerm if/event-v2#fields)
	State     string `json:"state"`
	Why       string `json:"why,omitempty"`        // what keeps it from on (the codes of why)
	Off       bool   `json:"off,omitempty"`        // the user turned ours off in the agent
	DaemonOff bool   `json:"daemon_off,omitempty"` // Codex: its shared server is turned off
	Bin       string `json:"bin,omitempty"`        // the agent's command where its installer puts it
}

// Report is the answer of setup, status and remove.
type Report struct {
	V       int     `json:"v"`
	OK      bool    `json:"ok"`
	Error   string  `json:"error,omitempty"` // the run itself could not be done: no-home, busy or a code of why
	Version string  `json:"version"`
	On      *bool   `json:"on,omitempty"` // as Switch
	Agents  []Agent `json:"agents"`
}

// file is one file of ours and its text.
type file struct{ path, text string }

// host is this host as setup sees it.
type host struct {
	home string
	st   string // ~/.simpleterm
}

func here() (*host, bool) {
	home := sys.Home()
	return &host{home: home, st: filepath.Join(home, ".simpleterm")}, home != ""
}

func (h *host) in(p ...string) string { return filepath.Join(append([]string{h.home}, p...)...) }

const maxRead = 1 << 20

var (
	errNotOurs    = errors.New("a file of another's at our path")
	errNoCommand  = errors.New("the agent's command was not found")
	errCommand    = errors.New("the agent's command did not do it")
	errOldPlugin  = errors.New("the plugin of before is still there")
	errOldAgent   = errors.New("the agent is too old")
	errApproval   = errors.New("the agent does not run our hooks")
	errIncomplete = errors.New("not all of it is there")
)

// why is the word for what kept an agent from on.
func why(err error) string {
	for e, w := range map[error]string{errNotOurs: "not-ours", errNoCommand: "no-command", errCommand: "command-failed",
		errOldPlugin: "old-plugin", errOldAgent: "agent-too-old", errApproval: "not-approved", errIncomplete: "incomplete", sys.ErrSymlink: "symlink",
		sys.ErrNotFile: "not-a-file", sys.ErrNotOwn: "not-own", sys.ErrBusy: "busy"} {
		if errors.Is(err, e) {
			return w
		}
	}
	return sys.Why(err)
}

// ours tells whether a text at one of our paths is ours, in this form or another: every file of
// ours names the program.
func ours(text string) bool { return strings.Contains(text, "simpleterm") }

// read is a file's text, "" and false when there is none.
func read(p string) (text string, there bool, err error) {
	text, err = sys.Head(p, maxRead)
	if errors.Is(err, fs.ErrNotExist) {
		return "", false, nil
	}
	return text, err == nil, err
}

// look tells how an agent is, with reads alone.
func (h *host) look(a agent) Agent {
	out := Agent{Agent: a.app(), State: Missing, Bin: a.bin(h)}
	same, some := 0, 0
	fail := func(err error) Agent {
		out.State, out.Why = Unknown, why(err)
		return out
	}
	files := a.files(h)
	for _, f := range files {
		t, there, err := read(f.path)
		switch {
		case err != nil:
			return fail(err)
		case there && !ours(t):
			out.Why = why(errNotOurs)
		case there && t == f.text:
			same++
			some++
		case there:
			some++
		}
	}
	registered, err := a.registered(h)
	if err != nil {
		return fail(err)
	}
	old := len(a.old(h)) > 0
	switch {
	case same == len(files) && registered && !old:
		out.State = On
	case old:
		out.State, out.Why = Half, why(errOldPlugin)
	case some > 0 || (registered && a.registers()):
		out.State = Half
		if out.Why == "" {
			out.Why = why(errIncomplete)
		}
	}
	a.more(h, &out)
	return out
}

// Look tells how each agent of this host is, with reads alone: what the app reads at every connect.
func Look() []Agent {
	out := []Agent{}
	h, ok := here()
	if !ok {
		return out
	}
	for _, a := range agents {
		if a.found(h) {
			out = append(out, h.look(a))
		}
	}
	return out
}

// Status is Look, and what only the agents themselves can say: whether Codex runs our hooks, and
// whether an agent is too old to read them. It starts their commands.
func Status() Report {
	h, ok := here()
	if !ok {
		return Refused("no-home")
	}
	r := h.report()
	for k := range r.Agents {
		if g := &r.Agents[k]; g.State == On {
			if err := byName(g.Agent).ask(h, g); err != nil {
				g.State, g.Why = Half, why(err)
			}
		}
	}
	return r
}

// Refused is the answer of a run that could not be done.
func Refused(code string) Report {
	return Report{V: 1, Error: code, Version: version.Version, Agents: []Agent{}}
}

func (h *host) report() Report {
	return Report{V: 1, OK: true, Version: version.Version, On: h.on(), Agents: Look()}
}

// Run puts ours into every agent of this host and remembers that SimpleTerm is on here. ifOn: only
// where it is on already (the app's update without a tap, the program's own): an agent that came
// since gets it too, and a host where it was turned off, or never turned on, stays as it is.
func Run(ifOn bool) Report {
	return change(func(h *host) (map[string]error, error) {
		if on := h.on(); ifOn && (on == nil || !*on) {
			return nil, nil
		}
		// First, so that a run that breaks off is finished by the next one without a tap.
		if err := h.turn(true); err != nil {
			return nil, err
		}
		bad := map[string]error{}
		for _, a := range agents {
			if a.found(h) {
				if err := h.put(a); err != nil {
					bad[a.app()] = err
				}
			}
		}
		h.oldRest()
		return bad, nil
	})
}

// Remove takes everything of ours out of every agent and remembers that SimpleTerm is off here.
// The program and ~/.simpleterm with its links stay.
func Remove() Report {
	return change(func(h *host) (map[string]error, error) {
		if err := h.turn(false); err != nil {
			return nil, err
		}
		bad := map[string]error{}
		for _, a := range agents {
			// Also from an agent that is not found any more: its folder can outlive it.
			if err := h.take(a); err != nil {
				bad[a.app()] = err
			}
		}
		h.oldRest()
		return bad, nil
	})
}

// change runs one of the two alone on this host and tells how the agents are then.
func change(do func(h *host) (map[string]error, error)) Report {
	h, ok := here()
	if !ok {
		return Refused("no-home")
	}
	if err := sys.MkPrivate(h.st, filepath.Join(h.st, "run")); err != nil {
		return Refused(why(err))
	}
	unlock, err := hold(filepath.Join(h.st, "run", "setup.lock"))
	if err != nil {
		return Refused(why(err))
	}
	defer unlock()
	bad, err := do(h)
	if err != nil {
		return Refused(why(err))
	}
	r := h.report()
	for k := range r.Agents {
		if g := &r.Agents[k]; bad[g.Agent] != nil {
			g.Why = why(bad[g.Agent])
			if g.State == On {
				g.State = Half
			}
		}
	}
	return r
}

// hold takes the lock of setup and remove. An agent's command can take longer than a lock of
// sys.Lock counts: it is renewed while this process lives.
func hold(path string) (func(), error) {
	unlock, err := sys.Lock(path, 90*time.Second)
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

// put writes an agent's files that are not as they should be, the last of them the one that makes
// the agent read the others, has the agent register them where it must, and then takes the
// plugin of before away.
func (h *host) put(a agent) error {
	for _, f := range a.files(h) {
		t, there, err := read(f.path)
		switch {
		case err != nil:
			return err
		case there && t == f.text:
			continue
		case there && !ours(t):
			return errNotOurs
		}
		if err := os.MkdirAll(filepath.Dir(f.path), 0o700); err != nil {
			return err
		}
		if _, err := sys.Save(f.path, []byte(f.text), sys.SaveOpts{Mode: 0o600}); err != nil {
			return err
		}
	}
	if ok, err := a.registered(h); err != nil {
		return err
	} else if !ok {
		if err := a.register(h); err != nil {
			return err
		}
	}
	return h.takeOld(a)
}

// take removes an agent's files, never one that is not ours, and the folders that were ours alone.
func (h *host) take(a agent) error {
	err := errors.Join(h.takeOld(a), a.forget(h))
	files := a.files(h)
	for _, f := range slices.Backward(files) {
		t, there, e := read(f.path)
		if e != nil {
			err = errors.Join(err, e)
		} else if there && ours(t) {
			if e := sys.Remove(f.path); e != nil && !errors.Is(e, fs.ErrNotExist) {
				err = errors.Join(err, e)
			}
		}
	}
	root := a.folder(h)
	if root == "" {
		return err
	}
	var dirs []string
	for _, f := range files {
		for d := filepath.Dir(f.path); len(d) > len(root); d = filepath.Dir(d) {
			dirs = append(dirs, d)
		}
	}
	if !a.reads(h) {
		dirs = append(dirs, root)
	}
	// The deepest first; one that holds anything else stays.
	slices.SortFunc(dirs, func(x, y string) int { return len(y) - len(x) })
	for _, d := range slices.Compact(dirs) {
		_ = os.Remove(d)
	}
	return err
}

// --- on or off ------------------------------------------------------------------------------

// Switch tells whether SimpleTerm was turned on on this host (setup) or off (remove); nil: neither,
// nobody has been asked. It is the host's, for every device of the user's.
func Switch() *bool {
	h, ok := here()
	if !ok {
		return nil
	}
	return h.on()
}

func (h *host) on() *bool {
	t, _, _ := read(filepath.Join(h.st, "setup"))
	for _, l := range strings.Split(t, "\n") {
		if v, ok := strings.CutPrefix(l, "on="); ok && (v == "1" || v == "0") {
			on := v == "1"
			return &on
		}
	}
	return nil
}

func (h *host) turn(on bool) error {
	if was := h.on(); was != nil && *was == on {
		return nil
	}
	v := map[bool]string{true: "1", false: "0"}[on]
	_, err := sys.Save(filepath.Join(h.st, "setup"), []byte("v=1\non="+v+"\n"), sys.SaveOpts{Mode: 0o600})
	return err
}
