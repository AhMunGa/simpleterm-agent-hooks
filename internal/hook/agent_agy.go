package hook

import (
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"time"

	"github.com/AhMunGa/simpleterm-agent-hooks/internal/fault"
	"github.com/AhMunGa/simpleterm-agent-hooks/internal/jsonx"
	"github.com/AhMunGa/simpleterm-agent-hooks/internal/sys"
	"github.com/AhMunGa/simpleterm-agent-hooks/internal/tabid"
	"github.com/AhMunGa/simpleterm-agent-hooks/internal/usage"
	"github.com/AhMunGa/simpleterm-agent-hooks/internal/ways"
	"github.com/AhMunGa/simpleterm-agent-hooks/internal/wire"
)

// agy: Antigravity CLI's own approval window (if/hook-events#agy-window). Its PreToolUse runs for
// every call, before it is known whether agy asks, and no hook tells that it does. The hook goes with
// the call by agy's own store (agent_agy_store.go): a call whose step waits for the person is told as a
// question a phone can only show, and ended when it waits no more. A call agy allows by itself sends
// nothing. agy runs the calls of one answer side by side; the next model call and the turn's end say that all
// before are over. A sub-agent's conversation has its own: its session goes on and ends its turn beside it.
type agy struct{}

func (agy) app() string { return "antigravity" }

// Every call comes under its own conversation.
func (agy) asks(*Hook) []subAsker { return nil }

func (agy) ends(h *Hook) ending {
	switch h.Ev {
	case evToolStart, evToolEnd:
		return ending{} // (another call of the same answer; its end is its step's)
	case evModelStart:
		return ending{what: endTurn, out: "terminal"}
	}
	return endsUsual(h)
}

func (agy) handed(h *Hook) string { return "c " + h.ToolUseID }

func (agy) keepsTurns() bool { return false }

// doing: its store says whether the conversation is in a turn, however the last one ended (Esc and a refused call run no
// hook) [measured 1.6.5]; it may be late by a second with one that has just begun. Without it, its record has the step that
// Esc cancelled.
func (agy) doing(h *Hook, id string, _ int) (string, int64) {
	_, all, conv := agyStores(h.recorded(agy{}.app(), id))
	if rests, ok := agyRests(all, conv); conv != "" && ok {
		// (Where the hooks heard the end too, a sub-agent of it may still ask: that is told first.)
		if heard, at := h.heardDoing(id); !rests || heard == "idle" || (heard == "running" && h.Now-at < 3) {
			return turnGoes, 0
		}
		return "idle", 0
	}
	return recordSays(h.recorded(agy{}.app(), id), []string{`"status":"CANCELED"`}, []string{`"type":"USER_INPUT"`, `"type":"PLANNER_RESPONSE"`})
}

// watch: the call's step, and the store it stands in.
func (agy) watch(h *Hook) Watch {
	pid, _ := agentPid()
	w := Watch{Pid: pid, At: h.Start, Asked: h.ToolUseID}
	w.File, _, _ = agyStores(inputFile(h.TPath))
	return w
}

// agyCall follows a call that agy may ask about.
func (h *Hook) agyCall() {
	if h.Linked && h.ToolUseID != "" {
		h.mayAsk("c "+h.ToolUseID, h.agent().watch(h))
	}
}

// sees: its store, or what it told its multiplexer.
func (agy) sees(*Hook) basis { return byForm }

// window goes with a call until its step ends, however long that takes: a call may ask more than once.
func (agy) window(h *Hook, w *Watch) window {
	step, _ := sys.Uint(strings.TrimPrefix(w.Asked, "s"))
	a := &agyWindow{h: h, sure: h.Tool == "ask_question", store: w.File, step: step, place: placeLook{t: h.tab(), was: seeLost}, since: time.Now()}
	return window{first: subLife, misses: 1, lost: 10, kind: "agy_seen", match: "c " + w.Asked,
		every: func(age time.Duration) time.Duration { return min(agyPace(age), testSeconds("PW_EVERY", 1)) },
		look:  a.look, over: a.over, again: a.again}
}

// --- its events ---------------------------------------------------------------------------------

func (agy) reads() []string {
	w := strings.Fields("conversationId stepIdx toolCall.name toolCall.args.CommandLine toolCall.args.questions.0.question toolCall.args.Path " +
		"toolCall.args.ServerName toolCall.args.ToolName toolCall.args.ArtifactMetadata.RequestFeedback terminationReason error fullyIdle " +
		"executionNum transcriptPath lastUserInput invocationNum initialNumSteps modelName rootConversationId")
	for k := range 8 {
		w = append(w, "workspacePaths."+strconv.Itoa(k))
	}
	return w
}

// event: its hooks name their event on the command line, and their call by its step.
func (agy) event(h *Hook) event {
	h.Event = h.Mode
	if n, ok := sys.Uint(h.In.Step); ok {
		h.ToolUseID = "s" + strconv.FormatInt(n, 10)
	}
	return usualEvents[h.Event]
}

func (agy) begins(*Hook) bool                        { return true }
func (agy) input(_ []string, stdin io.Reader) string { return readInput(stdin) }

func (agy) foreign() bool { return false }

// prompts: every call may ask, for the hook comes before its permission policy.
func (agy) prompts(h *Hook) prompting {
	switch {
	case h.Ev != evToolStart && h.Ev != evToolEnd:
		return noPrompt
	case h.Tool == "ask_question":
		return isPrompt
	}
	return mayPrompt
}

// early: PreInvocation runs before every model call; only the first of a turn is its start. A later one
// still ends the session's kept waits (the answer to ask_question) and heals the usage entry (usageAsk).
func (agy) early(h *Hook) reach {
	if h.Ev != evModelStart || h.In.Invocation == "" || h.In.Invocation == "0" {
		return reachAll
	}
	h.callsOver(h.AwSid+"."+h.AwWho+".", false)
	h.usageAsk()
	if !hasWaits(h.runDir(), "agy."+h.AwSid) {
		return reachNone
	}
	return reachWaits
}

// enter: a sub-agent's hooks come under its own id (measured on 1.5.16).
func (agy) enter(h *Hook) bool {
	switch h.Ev {
	case evModelStart, evStop:
		if p := h.agyUp(); p != "" {
			if h.Ev == evStop && h.agyLift(p) {
				h.sendState("sub_stop", nil)
			}
			return false
		}
		// No steps and no input: a sub-agent's first model call, whoever it names (a person's first call has 1 and the prompt).
		return h.Ev != evModelStart || h.In.Steps != "0" || h.In.LastInput != ""
	case evToolStart, evToolEnd:
		// A sub-agent's conversation (invoke_subagent) asks on its session's screen: a call of it
		// that agy may ask about is its session's (agyCall). Nothing else of it is kept.
		if p := h.agyUp(); p != "" {
			return h.Ev == evToolStart && h.In.Feedback != "true" && h.agyLift(p)
		}
	}
	return true
}

// agyUp is the session that a sub-agent's conversation of Antigravity CLI belongs to, "" for a
// session's own: every hook names it.
func (h *Hook) agyUp() string {
	if p := h.In.Root; wire.IsID(p) && p != h.RawSid {
		return p
	}
	return ""
}

// agyLift makes the hook its session's, the sub-agent named as the session's own record has it.
func (h *Hook) agyLift(parent string) bool {
	id := h.RawSid
	if !h.liftTo(parent) {
		return false
	}
	h.SubType = "subagent"
	if t, ok := readAgyTurn(inputFile(strings.ReplaceAll(h.TPath, id, parent))); ok && t.agents[id] != nil {
		h.SubName = t.agents[id].role
		first(&t.agents[id].kind, h.SubType)
		h.SubType = t.agents[id].kind
	}
	return true
}

// inWorkspace tells whether a path is inside one of Antigravity's workspace folders. One
// with a .. part, or none given, counts as outside.
func (h *Hook) inWorkspace(esc string) bool {
	p := jsonx.Path(esc)
	if p == "" || has(strings.FieldsFunc(p, func(r rune) bool { return r == '/' || r == filepath.Separator }), "..") {
		return false
	}
	// (Windows: \x and C:x are not absolute, and not below the folder agy runs in either.)
	if !filepath.IsAbs(p) && !os.IsPathSeparator(p[0]) && filepath.VolumeName(p) == "" {
		return true
	}
	for _, w := range h.In.Workspaces {
		d := jsonx.Path(w)
		if r, err := filepath.Rel(d, p); d != "" && err == nil && r != ".." && !strings.HasPrefix(r, ".."+string(filepath.Separator)) {
			return true
		}
	}
	return false
}

func (agy) on(h *Hook) {
	in := &h.In
	switch h.Ev {
	case evToolStart, evToolEnd:
		if h.Tool == "write_file" && in.Feedback == "true" {
			// A plan for review (RequestFeedback): the Stop that ends this turn is its review.
			h.keepFacts("plan.", "agyplan", "toolCall.", "stepIdx")
			return
		}
		if h.Ev != evToolStart {
			return
		}
		// This hook runs before every call, before agy's permission policy, and holds none of them: whether agy asks,
		// the call's step tells (agyCall). A tool that is not named here may ask as well: its rules know addresses to
		// read and to act on, and leaving the plan mode is asked.
		h.MsgF = "approve " + h.Tool
		switch h.Tool {
		case "update_steps": // its checklist
			return
		case "ask_question":
			// It always asks: with no store to go by it is told of at once, and the next model call ends it.
			if h.MsgF = in.Question; !sys.IsFile(h.agent().watch(h).File) {
				if h.SubID == "" {
					h.ask(byForm, "agy_seen")
					h.keepAlert(h.Rid, "n")
					h.alert("question")
				}
				return
			}
		case "read_file":
			// agy asks before a read only outside the workspace.
			if h.inWorkspace(in.Path) {
				return
			}
			h.MsgF += ": " + in.Path
		case "run_command", "write_file", "edit_file":
			d := in.Detail
			first(&d, in.Path)
			h.MsgF += ": " + d
		case "call_mcp_tool":
			h.MsgF += ": " + in.Server + "/" + in.MTool
		}
		h.agyCall()
	case evModelStart:
		// Antigravity has no prompt hook, and this one comes for a person's prompt, a
		// background task's report and a scheduled run alike.
		h.noteTurn()
		if in.Invocation == "0" { // the turn's first model call
			// A person's prompt stands in its record by now, the message that wakes a scheduled run
			// not yet [measured 1.6.3]: of a turn that is not there nothing is told.
			says := tabid.Person
			if t, ok := readAgyTurn(inputFile(h.TPath)); ok && t.ended {
				says = tabid.Untold
			} else if ok {
				h.PromptBy = t.by
			}
			h.spokenTo(says)
			h.turnRuns()
			h.watchStop(inputFile(h.TPath))
		} else {
			h.sendState("running", nil)
		}
		h.sessTurn("running", in.LastInput)
		h.usageAsk()
	case evStop:
		h.agyStop()
	}
}

// stops: Esc cancels the step that runs and with it the turn [measured 1.6.4].
func (agy) stops(*Hook, int64) func(l string) turnLine {
	return func(l string) turnLine {
		if !strings.Contains(l, "\"USER_INPUT\"") && !strings.Contains(l, "\"CANCELED\"") {
			return turnNothing
		}
		switch g := jsonx.GetMap(l, "type", "status"); {
		case g["type"] == "USER_INPUT":
			return turnBegan
		case g["status"] == "CANCELED":
			return turnStopped
		}
		return turnNothing
	}
}

// stopsStill: "No, cancel" at an approval ends the turn too, and leaves a step like one that failed; Esc while the model
// thinks leaves none. Its store says then that the conversation rests, and no Stop hook came, which would have ended this
// watch [measured 1.6.5]. Asked once a second; the store may be late by one.
func (agy) stopsStill(record string) func() bool {
	_, all, id := agyStores(record)
	start, worked, n := time.Now(), false, 0
	return func() bool {
		if id == "" {
			return false
		}
		if rests, ok := agyRests(all, id); !rests {
			worked, n = worked || ok, 0
			return false
		}
		n++
		return n > 1 && (worked || time.Since(start) > 5*time.Second)
	}
}

func (h *Hook) agyStop() {
	in := &h.In
	_ = sys.Remove(h.run(h.Sid + ".pend"))
	_ = sys.Remove(h.run(h.Sid + ".stops"))
	h.noteTurn()
	if in.Err == "null" {
		in.Err = ""
	}
	if f := h.run(h.Sid + ".agyplan"); sys.IsFile(f) && in.FullyIdle != "false" && in.Err == "" {
		// The turn ended on a plan for review: a question. Nothing waits for it at agy's server, and a hook that held the
		// turn's end would keep the screen at work and the review from it [measured 1.6.6].
		h.addFacts(h.keptFacts("agyplan", time.Hour))
		_ = sys.Remove(f)
		h.MsgF = "approve plan"
		h.ask(byForm, "agy_plan")
		h.keepAlert(h.Rid, "n")
		h.alert("question")
		h.turnEnded()
		h.turnCleanup()
		h.sessTurn("idle", "")
		return
	}
	h.Last = ""
	if in.Err != "" {
		// The text is Google's API error: its codes stand at their places there, in no field.
		t, _ := readAgyTurn(inputFile(h.TPath))
		h.TurnBy = t.by
		h.failed(fault.Told{Text: jsonx.Decode(in.Err), Forms: agyCodes}, in.Err)
	} else if in.FullyIdle == "true" || in.FullyIdle == "false" {
		// A turn a schedule woke rests while a schedule is left, and its last one is the quiet
		// done of if/hook-events-scheduled#scheduled-end; any other turn with only schedules left is done.
		t, _ := readAgyTurn(inputFile(h.TPath))
		h.TurnBy = t.by
		h.addFacts(append(t.crons, t.subs...))
		h.takeTasks(append(t.crons, t.subs...))
		h.Crons.Next = t.next
		h.runHere() // (Measured, 1.6.4: each on a terminal of its own; it writes the file of the output itself.)
		only := t.cmds == 0 && t.nsubs == 0 && t.sched > 0
		switch {
		case in.FullyIdle == "true", only && h.TurnBy != "schedule",
			// As stopFlow has it: a person's prompt is answered beside work that ran before it, and a server
			// is not waited for.
			len(h.BG) > 0 && t.old && h.TurnBy == "user",
			len(h.BG) > 0 && h.onlyServers() && (h.Crons.N == 0 || h.TurnBy != "schedule"):
			h.MsgF = ""
			if in.FullyIdle != "true" && len(h.BG) > 0 {
				h.MsgF = h.doneMsg(h.bgSummary())
			}
			h.prep(byForm, h.turnParams("done", "", false))
			scope := "all"
			if h.TurnBy == "schedule" {
				scope = "tunnel"
			}
			h.send("done", h.Rid, scope, "", "")
			h.turnEnded()
		case only:
			h.bgPause(false)
		default:
			// Commands and sub-agents that still run (each reports back when it ends), or work the record
			// does not name.
			if t.cmds+t.nsubs == 0 {
				h.BG = append(h.BG, bgTask{K: -1})
			}
			h.bgPause(false)
		}
	}
	h.usageReport()
	h.turnCleanup()
	h.sessTurn("idle", in.LastInput)
}

// --- its answers --------------------------------------------------------------------------------

func (agy) waitKey() string { return "agy_wait" }
func (agy) sequences() bool { return false }
func (agy) questions() askFields {
	return askFields{path: "toolCall.args.questions", q: "question", label: "label", free: true}
}
func (agy) others(*Hook, string) (ids, settle []string) { return nil, nil }
func (agy) cut() string                                 { return "gone" }
func (agy) shown(*Hook, int, string) standing           { return untold{} }

// undecided: it gets an explicit answer from every run. PreToolUse: allow, which leaves the call to its
// permission policy; others {} (go on).
func (agy) undecided(h *Hook) string {
	if h.Mode == "PreToolUse" {
		return "{\"decision\":\"allow\"}"
	}
	return "{}"
}

// way: a call's window is answered by its step, at agy's own server, wherever agy runs.
func (agy) way(h *Hook) way {
	step, ok := sys.Uint(strings.TrimPrefix(h.Watch.Asked, "s"))
	if !ok || h.Watch.File == "" {
		return nil
	}
	// A step may ask for its command, and then to run it outside the sandbox: the card says which, of this window and not of
	// the one before.
	h.setFact("asks.action", "")
	app := filepath.Dir(filepath.Dir(h.Watch.File))
	s, ask, err := ways.FindAgy(hostCtx(), app, h.Watch.Pid, strings.TrimSuffix(filepath.Base(h.Watch.File), ".db"), step)
	if err != nil {
		h.log("agy server not reached err=" + cleanID(err.Error()))
		return nil
	}
	if ask.Action != "command" {
		h.setFact("asks.action", ask.Action)
	}
	return agyWay{s, ask}
}

type agyWay struct {
	s   *ways.Agy
	ask ways.AgyAsk
}

func (a agyWay) takes() []string {
	switch {
	case !a.ask.Waits:
	case a.ask.Kind == ways.Permission:
		return []string{"allow", "deny", "deny_reason"}
	case a.ask.Kind == ways.Question:
		return []string{"answer", "deny"}
	}
	return nil
}

func (a agyWay) hand(c choice) handed { return handedAs(a.s.Hand(hostCtx(), a.ask, c.asChoice())) }

// --- what is known of its sessions ---------------------------------------------------------------

func (agy) version(h *Hook) (v, src string)                                   { return h.cachedVersion(h.Agent), "cache" }
func (agy) config() (name, usual string)                                      { return "", "" }
func (agy) mode(h *Hook) string                                               { return h.PMode }
func (agy) title(*Hook) string                                                { return "" }
func (agy) used(*Hook) (u *usageLine, cost string)                            { return nil, "" }
func (agy) usedIn() func(h *Hook, dir, sid, file string) (*usageLine, string) { return nil }
func (agy) startedBy(h *Hook) (report string)                                 { return h.startedUsual() }
func (agy) joins(_, _ string) bool                                            { return false }
func (agy) endedBy(*Hook)                                                     {}
func (agy) speaks() bool                                                      { return true }

// agyCodes: "...: Error 401, Message: ..., Status: UNAUTHENTICATED, Details: [map[... reason:API_KEY_INVALID]]"
// [measured 1.6.2].
var agyCodes = []*regexp.Regexp{
	regexp.MustCompile(`(?s)\bError (?P<status>[45][0-9]{2}), Message: .*, Status: (?P<code>[A-Z_]+)(?:, Details: |$)`),
	regexp.MustCompile(`\breason:(?P<code>[A-Z_]+)`),
}

func (agy) lists() (tasks, schedules string)                 { return "background_tasks", "session_crons" }
func (agy) doneWait() int64                                  { return 0 }
func (agy) opens(string) (turn string, is bool)              { return "", false }
func (agy) verdict(string, string, int64, int64) turnVerdict { return turnVerdict{} }
func (agy) records(*Hook, string) bool                       { return true }
func (agy) served() bool                                     { return false }

// model: every hook's input names it.
func (agy) model(h *Hook) (m, e string) { return agyID(jsonx.Decode(h.In.Model)) }

// probe: its login cannot be used from outside it, so nobody else asks.
func (agy) probe() *probe {
	return &probe{
		only:     true,
		keychain: true,
		at:       func(e event) (ask, heal bool) { return e == evStop || e == evModelStart, e == evModelStart },
		// On macOS it has no file that could tell, so its mark ends after an hour.
		again: func(mark string) bool {
			a, _ := sys.Age(mark)
			again := a > time.Hour
			for _, f := range agyTokens() {
				again = again || sys.Newer(f, mark)
			}
			return again
		},
		start: func(h *Hook, exe string, _ *talk) (*exec.Cmd, error) {
			c, err := probeCmd(h, exe, "usage", "--json")
			if err == nil {
				err = h.agyEnv(c)
			}
			return c, err
		},
		read: func(h *Hook, t *talk, ended bool) (r usage.Report, fail string) {
			if !ended {
				return r, usage.Timeout
			}
			out, errOut := string(t.out.b), string(t.err.b)
			return usage.AgyAnswer(out, errOut, !strings.Contains(out, "\"SUCCESS\"") && keychainLocked(), h.TS)
		},
	}
}

// An agy model id ends with its effort (gemini-4-neon-xhigh).
var reAgyID = regexp.MustCompile(`^(.+)-(none|low|medium|high|xhigh|max)$`)

// agyID takes an agy model id apart: the model and the effort it ends with ("" without one).
func agyID(id string) (model, eff string) {
	if m := reAgyID.FindStringSubmatch(id); m != nil {
		pick(&model, &eff, m[1], m[2])
	} else {
		pick(&model, &eff, id, "")
	}
	return model, eff
}

// agyTokens are the files where agy keeps its login, when it keeps it in a file. Only their
// presence and time are looked at.
func agyTokens() (out []string) {
	for _, d := range [...]string{".gemini/antigravity-cli", ".gemini"} {
		es, _ := os.ReadDir(filepath.Join(sys.Home(), filepath.FromSlash(d)))
		for _, e := range es {
			if strings.HasSuffix(e.Name(), "-oauth-token") {
				out = append(out, filepath.Join(sys.Home(), filepath.FromSlash(d), e.Name()))
			}
		}
	}
	return out
}

// agyEnv keeps agy's sign-in from opening a browser on the server: the commands that open one
// fail. In an SSH session agy reads its login from a file alone; where there is none (not
// macOS) it is not told of SSH, so that it opens the keyring the user signed in to.
func (h *Hook) agyEnv(c *exec.Cmd) error {
	drop, add := []string{"BROWSER", "DISPLAY", "WAYLAND_DISPLAY"}, []string{"BROWSER=false"}
	if runtime.GOOS != "darwin" && len(agyTokens()) == 0 {
		drop = append(drop, "SSH_CONNECTION", "SSH_CLIENT", "SSH_TTY")
	}
	if !sys.Windows {
		bin := filepath.Join(h.StDir, "probe", "bin")
		if err := sys.MkPrivate(bin); err != nil {
			return err
		}
		for _, n := range [...]string{"open", "xdg-open", "sensible-browser", "x-www-browser", "www-browser", "gnome-open", "wslview"} {
			const fails = "#!/bin/sh\nexit 1\n"
			if f := filepath.Join(bin, n); sys.Size(f) != int64(len(fails)) {
				if err := sys.Replace(f, fails, 0o700); err != nil {
					return err
				}
			}
		}
		drop, add = append(drop, "PATH"), append(add, "PATH="+bin+":"+os.Getenv("PATH"))
	}
	c.Env = sys.EnvWithout(c.Env, drop, add...)
	return nil
}

func (agy) signals(*Hook) bool { return false }
func (agy) work(*Hook, *Job)   {}
