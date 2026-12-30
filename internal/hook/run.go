package hook

import (
	"io"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/AhMunGa/simpleterm-agent-hooks/internal/jsonx"
	"github.com/AhMunGa/simpleterm-agent-hooks/internal/sys"
	"github.com/AhMunGa/simpleterm-agent-hooks/internal/tabid"
	"github.com/AhMunGa/simpleterm-agent-hooks/internal/wire"
)

// New is a run for an agent; nil for one that is not known or without a home folder.
func New(agent, mode string) *Hook {
	home := sys.Home()
	if home == "" || agents[agent] == nil || agents[agent].foreign() {
		return nil
	}
	h := &Hook{Agent: agent, Mode: mode, StDir: filepath.Join(home, ".simpleterm"), T0: time.Now(), Rid: wire.RandHex(8)}
	h.App = h.agent().app()
	h.Now = h.T0.Unix()
	h.TS = h.Now
	if r := sys.TestEnv("RID"); r != "" {
		h.Rid = r
	}
	h.TS, h.Now = testInt("TS", h.TS), testInt("NOW", h.Now)
	h.Start = h.Now
	return h
}

// AppOf is the app value of an agent's events, "" for one it does not know.
func AppOf(agent string) string {
	if a := agents[agent]; a != nil {
		return a.app()
	}
	return ""
}

// Skip is a hook whose plugin needs a newer program (hook <agent>@<version>): it reads the
// event to its end, so the agent's write does not fail, and prints only the answer Antigravity
// gets from every run (allow leaves a tool call to its own policy). No alert, record or decision.
func Skip(agent, mode string, stdin io.Reader) {
	h := &Hook{Agent: agent, Mode: mode}
	h.guard()
	defer func() {
		if h.limit != nil {
			h.limit.Stop()
		}
	}()
	_ = h.agent().input(nil, stdin)
	h.undecided()
}

// Run is a hook: simpleterm-hook hook <agent> [event]. It prints only what the agent
// defines and never fails.
func Run(agent, mode string, args []string, stdin io.Reader) {
	h := New(agent, mode)
	if h == nil {
		Skip(agent, mode, stdin)
		return
	}
	h.guard()
	defer h.finish()
	if !h.agent().begins(h) {
		_, _ = io.Copy(io.Discard, stdin)
		return
	}
	h.input = h.agent().input(args, stdin)
	// A usage ask runs the agent with SIMPLETERM_PROBE=1: hooks it runs do nothing, or the
	// ask would make sessions and alerts of its own.
	if os.Getenv("SIMPLETERM_PROBE") == "1" {
		return
	}
	h.parse()
	who := h.hears()
	if who != everyone {
		// A subordinate or nested session still spends the host account's plan limits
		// and runs with this session's keychain: heal or refresh the account's usage
		// cache without sending any session identity, state, or alert.
		c := h.fork()
		c.usageAskAs(true)
		h.adopt(c)
		if who == nobody {
			return
		}
	}
	h.Worker = who == appsAlone
	h.refreshLinks()
	// Where it cannot be made the states still go to the screen.
	_ = sys.MkPrivate(h.StDir, h.runDir())
	h.handle()
	h.carryOn()
}

// audience is who hears of a session.
type audience int

const (
	nobody    audience = iota
	appsAlone          // the apps that are connected, of what it does; it rings no device and asks nobody (Worker)
	everyone
)

// hears tells who hears of this run (AhMunGa/simple-term#1590). An agent that another
// agent's session started (a command it ran, its MCP server) has that session's environment and
// terminal, and nobody at a prompt of its own: nothing of it is sent, recorded or waited for. A
// session started as another's worker in a pane or tab of its own (subordinate), where the
// process table shows no agent above it, is a session there like any other, and its app shows what it does; but it answers to
// the one that started it, so it rings and asks nobody, unless the user switched its bell on (belled). A run of one prompt
// (claude -p, codex exec, ...) is
// reported, but asks nobody: no one answers at its prompt, and a wait would only hold it up. A
// sub-agent of a session (agent_id) runs in the session's own process and is the session's; so is
// what it asks, for its window stands on the session's screen (if/event-v2-turn#sub). What the
// process table cannot tell is reported.
func (h *Hook) hears() audience {
	o, asks, sub := origin(h), h.agent().prompts(h), subordinate()
	why := ""
	switch {
	case o.Under != "": // (first: what a worker runs has its environment)
		why = "nested under=" + o.Under
	case o.Headless && (asks != noPrompt || sub):
		why = "headless"
	case sub && !h.belled():
		return appsAlone
	default:
		return everyone
	}
	// A request it would have sent.
	if asks == isPrompt {
		h.log("skip "+why, h.Event)
	}
	return nobody
}

// subordinate tells whether whoever started this session marked it as another session's worker:
// SIMPLETERM_SUBAGENT=1, or a team's name in SIMPLETERM_TEAM. It runs in a pane or tab of its
// own and reports to the one that started it, not to a person.
func subordinate() bool {
	return os.Getenv("SIMPLETERM_SUBAGENT") == "1" || os.Getenv("SIMPLETERM_TEAM") != ""
}

// belled tells whether the user picked this session by its bell in the app: it has a line that lets something through
// (if/session-alerts-file).
func (h *Hook) belled() bool {
	h.alertSession()
	h.Al.Mk = h.alertMarker()
	h.alertLevel(false, false, false)
	return h.Al.Found != "-" && h.Al.Found != "none"
}

// finish ends the run: Antigravity's answer, the background work, the log.
func (h *Hook) finish() {
	h.undecided()
	h.flush()
	h.trimLog()
	if h.limit != nil {
		h.limit.Stop()
	}
}

// inline does the sends of this run before it ends: the agent is exiting and may take its
// hooks' children with it (measured with Copilot -p).
func (h *Hook) inline() {
	jobs := h.jobs
	h.jobs = nil
	// A relay may hold a call for some seconds.
	by := time.Now().Add(leaveFor)
	h.allow(leaveFor + time.Second)
	var wg sync.WaitGroup
	for k := range jobs {
		switch jobs[k].Kind {
		case "send", "state", "results", "seats":
			jobs[k].H.leaveBy = by
			wg.Go(jobs[k].do)
		default:
			h.jobs = append(h.jobs, jobs[k])
		}
	}
	wg.Wait()
	// What a relay did not take is for a child, if the agent leaves it alive; else for a later hook (carryOn).
	if slices.ContainsFunc(jobs, func(j Job) bool { return j.H.behind }) {
		h.later(Job{Kind: "results"})
	}
}

// leaveFor is how long an agent that exits is held at most.
const leaveFor = 8 * time.Second

// once is true for the first delivery of an event within 30 seconds: a copy of the plugin
// configured another way runs the same hook again, with the same timestamp.
func (h *Hook) once(key string) bool {
	if sys.Take(h.run("dd."+key), itoa(h.Now)+"\n", func(f string) bool {
		t, ok := sys.Uint(sys.Line(f, 1))
		return ok && h.Now-t > 30
	}) {
		return true
	}
	h.log("duplicate", h.Event)
	return false
}

// askOnce: Claude Code reports one AskUserQuestion twice (PreToolUse, PermissionRequest).
func (h *Hook) askOnce() bool {
	q := h.In.Question
	first(&q, h.In.Desc)
	return h.once("q." + wire.Key(h.Sid+"|"+q))
}

// keepFacts saves this event's values that a later event of the session needs.
func (h *Hook) keepFacts(prefix, name string, want ...string) {
	var b strings.Builder
	for _, l := range h.facts() {
		if hasAny(l.P, want...) && b.Len()+len(l.P)+len(l.V)+len(prefix)+4 <= 65536 {
			b.WriteString(prefix + l.P + "\t" + string(l.T) + "\t" + l.V + "\n")
		}
	}
	_ = sys.Replace(h.run(h.Sid+"."+name), b.String(), 0o600)
}

func (h *Hook) keptFacts(name string, age time.Duration) (out []jsonx.Line) {
	f := h.run(h.Sid + "." + name)
	if a, ok := sys.Age(f); !ok || a > age {
		return nil
	}
	s, _ := sys.Head(f, 65536)
	sys.Lines(s, func(l string) {
		if p := strings.SplitN(l, "\t", 3); len(p) == 3 && len(p[1]) == 1 {
			out = append(out, jsonx.Line{P: p[0], T: p[1][0], V: p[2]})
		}
	})
	return out
}

func (h *Hook) keptCall(name string) string {
	f := h.run(h.Sid + "." + name)
	if a, ok := sys.Age(f); ok && a < 10*time.Minute {
		if s, _ := sys.Head(f, 200); s != "" {
			return "c " + s
		}
	}
	return "n"
}

// sessTurn is the session's record at a turn's start (running, its prompt) or end.
func (h *Hook) sessTurn(state, prompt string) {
	h.noteDoing(state)
	if h.sessFile() == "" {
		return
	}
	h.common()
	if state == "running" {
		h.sessStart()
	} else {
		h.sessBeat(true)
	}
	h.sessWrite(state, prompt)
}

func (h *Hook) ask(on basis, kind string, extra ...wire.Param) {
	h.prep(on, append([]wire.Param{{K: "rkind", V: kind}, {K: "rid", V: h.Rid}}, extra...))
}

// alert sends the event of this run to every link.
func (h *Hook) alert(ev string) {
	h.send(ev, h.Rid, "all", "", "")
}

// turnOpen tells whether the session has a turn that began and whose end no hook told: Esc while
// the model writes runs none, and a hook can be killed.
func (h *Hook) turnOpen() bool { return sys.Line(h.run(h.Sid+".turn"), 4) == "open" }

// idleAlert is an idle_prompt that reminds of the turn which told no end (turnOpen), once: it
// closes that turn. Every other end was told as it came: a done (with turn.asks when it asks the
// user something), a pause, an error, an interrupt. A session where only the agent's own commands
// ran has no turn to remind of: Claude Code sends idle_prompt 60 s after a /model or /effort too
// [measured 2.1.354]. It needs no answer: a question to the tunnels only, never a relay push
// (needs-reply would let a question through, and the relay merges none).
func (h *Hook) idleAlert() {
	h.MsgF = h.Last
	h.prep(byForm, nil)
	h.send("question", h.Rid, "tunnel", "", "")
	h.turnEnded()
	h.turnClose()
}

// begunSince: the first prompt's hook was quicker than this one, of the session's start: the session does not rest.
func (h *Hook) begunSince() bool {
	st, err := sys.Stat(h.run(h.Sid + ".turn"))
	return err == nil && st.ModTime().After(h.T0)
}

// sessBegins: a session started or was resumed and rests: its state, with the model it starts on,
// before any prompt, so the app knows the session (and the one after a /clear) from then on. A
// compaction starts none, and one can run inside a turn.
func (h *Hook) sessBegins() {
	h.sessStart()
	if h.Src == "compact" {
		return
	}
	if h.begunSince() {
		return
	}
	// A turn its last run left open (Esc, then the end) is over.
	h.turnClose()
	if f := h.sessFile(); f != "" && !sys.IsFile(f+".json") {
		h.sessTurn("idle", "")
	}
	// Whatever state its last run ended on.
	h.StForce = true
	h.sendState("idle", nil)
	h.StForce = false
}

// interrupted: Esc or Ctrl+C ended the turn; no Stop follows. Not where that was told (Claude Code may tell of it twice, by the
// tool that was stopped and by the turn), nor where the turn's Stop came just before and what it told stands: its done still to
// go, or its pause. Any other goes, also of a turn that no hook told the beginning of.
func (h *Hook) interrupted() {
	switch mark, err := sys.Head(h.run(h.Sid+".turn"), 65536); {
	case err != nil || sys.LineOf(mark, 4) == "open":
	case sys.LineOf(mark, 4) == "cut" || h.paused() || sys.IsFile(h.run(h.Sid+".pend")):
		return
	}
	h.noteTurn()
	h.printState("idle", "")
	h.sendState("idle", h.turnParams("interrupt", "", false))
	h.turnShut("cut")
	h.sessTurn("idle", "")
}

// goesOn: a tool of the main talk runs though its turn's Stop came: another Stop hook kept the agent going, as Claude Code's
// /goal does. The turn is open again, and what its Stop left is over: a pause that stood on would ring as a done in the middle of
// the work (serves). Not one that Esc has ended: a tool may tell of that late.
func (h *Hook) goesOn() {
	mark, err := sys.Head(h.run(h.Sid+".turn"), 65536)
	// (No mark: no hook told of its beginning. Its pause says that its Stop came.)
	if (err != nil && !h.paused()) || sys.LineOf(mark, 4) != "" || h.turnOther() {
		return
	}
	h.pauseOver()
	h.turnShut("open")
	h.sendState("running", nil)
	h.sessTurn("running", "")
	h.flush() // (before a request that this hook waits with)
}

// turnOver: the session's turn was told to be at its end.
func (h *Hook) turnOver() bool {
	mark, err := sys.Head(h.run(h.Sid+".turn"), 65536)
	return err == nil && sys.LineOf(mark, 4) != "open"
}

func (h *Hook) handle() {
	a := h.agent()
	far := a.early(h)
	if far == reachNone {
		return
	}
	// Before enter: a sub-agent's waits are kept under its own id.
	h.FP = wire.Key(h.Tool + "\t" + jsonx.Trim(h.In.Detail, 200, 800))
	h.waitEnds()
	if far == reachWaits {
		// A served agent keeps one record per session, with no process of its own, so its live
		// record stays refreshed here; all other agents record only after enter().
		if a.served() && h.Ev != evEnd {
			h.placeSeen(false)
		}
		return
	}
	if !a.enter(h) {
		return
	}
	switch h.Ev {
	case evEnd:
	case evStart, evPrompt, evModelStart:
		h.placeSeen(true)
	default:
		h.placeSeen(false)
	}
	// A done waits done_delay seconds in case another Stop hook keeps the agent going; any
	// later event of the main thread ends that wait. Not the events that send a done
	// themselves, a subagent's, a screen change, a notice (it may be of a sub-agent's window, or of another session), or an
	// Esc that comes after the turn's Stop (another Stop hook still ran): nothing else tells of that end.
	switch h.Ev {
	case evStop, evEnd, evView, evNotice:
	default:
		if h.AgentID == "" && h.SubID == "" && (h.Ev != evCancel || !h.turnOver()) {
			back := sys.Remove(h.run(h.Sid+".pend")) == nil
			switch h.Ev {
			case evAsk, evToolStart, evToolEnd, evToolFail:
				// Whose done was taken back, and whose done waits for this because its hooks can keep it going.
				if back || a.doneWait() > 0 {
					h.goesOn()
				}
			}
		}
	}
	h.alertEarly()
	if h.Ev == evStart && h.Src != "compact" && !h.begunSince() {
		h.noteDoing("idle") // whatever its last run was at when it went
	}
	switch h.Ev {
	case evView, evPrompt, evStart, evEnd:
	default:
		h.sessBeat(false)
	}
	switch h.Ev {
	case evSubStart:
		h.sendState("sub_start", nil)
	case evSubStop:
		h.sendState("sub_stop", nil)
	default:
		a.on(h)
	}
}

// permission is a request that this hook may answer, of the kind the app knows; mode tells whether the agent's
// own window stands meanwhile (wait).
func (h *Hook) permission(kind, mode string) {
	in := &h.In
	if h.Mode == "signal" {
		// A subagent's may yet be settled with no window, and it raises no alert.
		if h.AgentID == "" {
			h.printState("waiting", "approve "+h.Tool+": "+in.Detail)
		}
		return
	}
	if h.Tool == "AskUserQuestion" {
		// The question's decidable report (if/hook-events#can): this one, not the PreToolUse
		// before it, which waits ask_delay seconds for it.
		h.MsgF = in.Question
		first(&h.MsgF, in.Desc)
		if !h.askOnce() {
			return
		}
		h.ask(byForm, kind)
		h.wait("question", "shared")
		return
	}
	d := in.Detail
	if h.Tool == "apply_patch" {
		d = in.Desc
		first(&d, "patch")
	}
	first(&d, in.Desc)
	h.MsgF = "approve " + h.Tool
	if d != "" && d != "*" { // (OpenCode's word for every call of an MCP tool)
		h.MsgF += ": " + d
	}
	h.ask(byForm, kind)
	h.wait("permission", mode)
}

// sessionOver is what goes with the session, its record first: Codex gives this hook 3 seconds at most.
func (h *Hook) sessionOver() {
	for _, e := range [...]string{".ownwin", ".cerr", ".fault", ".schedtasks", ".cronids", ".aw.sent", ".out", ".serve", ".doing"} {
		_ = sys.Remove(h.run(h.Sid + e))
	}
	h.sessEnd()
	h.placeLeft()
	h.seatsLater() // its seat is another's now
}

// sessionEnd tells it at once, and a watch for a failed turn ends with it: the agent is exiting.
func (h *Hook) sessionEnd() {
	_ = sys.Remove(h.run(h.Sid + ".aw"))
	h.sessionOver()
	h.sendState("ended", nil)
	h.inline()
}

func (h *Hook) newTurn(prompt string) {
	h.turnBegins()
	h.turnGoes(prompt)
}

func (h *Hook) turnBegins() {
	h.noteTurn()
	h.promptOrigin()
	h.turnMark()
}

func (h *Hook) turnGoes(prompt string) {
	h.spokenTo(tabid.Person)
	h.turnRuns()
	h.sessTurn("running", prompt)
}

// turnRuns sends the state of a turn that starts, though it is the one sent last: Claude Code,
// Codex, Copilot CLI and Antigravity CLI run no hook for a turn that Esc ended, and an app that
// saw it end by itself would show this one at rest.
func (h *Hook) turnRuns() {
	h.StForce = true
	h.sendState("running", nil)
	h.StForce = false
}

// --- simpleterm notify ------------------------------------------------------------------------------

// Notify is simpleterm notify "title" ["body" | -]: an OSC 777 notification on this terminal
// (in a SimpleTerm session) and a notify event to every link, in the background; with
// --strict sent here, a relay tried again after a failure (post), and the exit code says
// whether a link took it.
func Notify(o NotifyOpts) int {
	fail := func(s string) int {
		_, _ = os.Stderr.WriteString("simpleterm notify: " + s + "\n")
		return NotifyFailed
	}
	// Read before anything else: a program that writes into the pipe is never cut off.
	body, err := notifyBody(o, os.Stdin, func() string { return stdinKind(os.Stdin, sys.IsTerminal) })
	if err != nil {
		_, _ = os.Stderr.WriteString("simpleterm notify: " + err.Error() + "\n" + NotifyUsage)
		return NotifyMisuse
	}
	h := New("notify", "")
	if h == nil {
		if o.Strict {
			return fail("no home folder; nothing sent")
		}
		return NotifyOK
	}
	defer h.finish()
	h.refreshLinks()
	if len(h.Links) > 0 {
		h.carryOn()
	}
	st := os.Getenv("SIMPLETERM") == "1"
	if len(h.Links) == 0 && !st {
		if o.Strict {
			return fail("not a SimpleTerm session and no linked device (~/.simpleterm/links); nothing sent")
		}
		if i, err := os.Stderr.Stat(); err == nil && i.Mode()&os.ModeCharDevice != 0 {
			_, _ = os.Stderr.WriteString("simpleterm: not a SimpleTerm session and no linked device (~/.simpleterm/links); nothing sent\n")
		}
		return NotifyOK
	}
	t, b := jsonx.Notify(o.Title, 64, 256), jsonx.Notify(body, 200, 800)
	if t+b == "" {
		if o.Strict {
			return fail("the title and the body are empty; nothing sent")
		}
		return NotifyOK
	}
	if sys.MkPrivate(h.StDir, h.runDir()) != nil {
		if o.Strict {
			return fail("cannot write " + h.runDir() + "; nothing sent")
		}
		return NotifyOK
	}
	if st {
		if f, err := sys.Terminal(); err == nil {
			s := "\x1b]777;notify;" + t + ";" + b + "\x07"
			if os.Getenv("TMUX") != "" {
				// tmux forwards it only with set -g allow-passthrough on.
				s = "\x1bPtmux;\x1b" + s + "\x1b\\"
			}
			_, _ = f.WriteString(s)
			_ = f.Close()
		}
	}
	// Already within the limits; escaping can double the bytes, not the count.
	h.TitleF, h.MsgF = jsonx.Text(t, 64, 512), jsonx.Text(b, 200, 1600)
	// Where it ran, as every event says it (if/event-v2#script): the app opens that tab or pane.
	// Looked up only for an event a link gets.
	h.setWorkDir()
	if len(h.Links) > 0 {
		h.prep(noClaim, nil)
	}
	if !o.Strict {
		h.alert("notify")
		return NotifyOK
	}
	if len(h.Links) == 0 {
		return fail("no linked device (~/.simpleterm/links); only this terminal was told")
	}
	h.retry = true
	if n := h.sendNow("notify"); n == 0 {
		return fail("no linked device took it (" + itoa(int64(len(h.Links))) + " tried; ~/.simpleterm/agent-hook.log says how each answered)")
	}
	return NotifyOK
}

// ensureCLI keeps ~/.simpleterm/bin/simpleterm (simpleterm notify) pointing at the binary.
// A plain file there (the user's own) is left alone.
func (h *Hook) ensureCLI() {
	ext := ""
	if sys.Windows {
		ext = ".exe"
	}
	bin := filepath.Join(h.StDir, "bin")
	target, cli := "simpleterm-hook"+ext, filepath.Join(bin, "simpleterm"+ext)
	if !sys.IsFile(filepath.Join(bin, target)) {
		return
	}
	if st, err := os.Lstat(cli); err == nil {
		if l, _ := os.Readlink(cli); l == target {
			return
		}
		if sys.Windows {
			// A hard link: an update puts another file in the program's place.
			if p, err := os.Stat(filepath.Join(bin, target)); err != nil || os.SameFile(p, st) {
				return
			}
		} else if st.Mode().IsRegular() {
			return
		}
	}
	tmp := cli + "." + strconv.Itoa(os.Getpid())
	var err error
	if sys.Windows {
		err = os.Link(filepath.Join(bin, target), tmp)
	} else {
		err = os.Symlink(target, tmp)
	}
	if err == nil && sys.Rename(tmp, cli) == nil {
		h.log("cli installed")
	}
	_ = sys.Remove(tmp)
}
