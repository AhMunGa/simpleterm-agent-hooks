package hook

import (
	"bytes"
	"encoding/json"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/AhMunGa/simpleterm-agent-hooks/internal/fault"
	"github.com/AhMunGa/simpleterm-agent-hooks/internal/jsonx"
	"github.com/AhMunGa/simpleterm-agent-hooks/internal/sys"
	"github.com/AhMunGa/simpleterm-agent-hooks/internal/usage"
	"github.com/AhMunGa/simpleterm-agent-hooks/internal/version"
	"github.com/AhMunGa/simpleterm-agent-hooks/internal/wire"
)

type codex struct{}

func (codex) app() string { return "codex" }

// Every request names who asks.
func (codex) asks(*Hook) []subAsker { return nil }

func (codex) watch(h *Hook) Watch {
	pid, _ := agentPid()
	w := Watch{Pid: pid, At: h.Start, File: inputFile(h.TPath), Blind: true}
	w.Off = max(sys.Size(w.File), 0)
	return w
}

// sees: its rollout.
func (codex) sees(*Hook) basis { return byForm }

// window: Esc in it ends the sub-agent's turn and runs no hook; its rollout says so [measured 0.177.4, 0.180.0].
// A call that was allowed there is not to be seen (Watch.Blind): its own hook tells, 10 s later at most
// for one that goes on.
func (codex) window(_ *Hook, w *Watch) window {
	return recordWindow(w, func(s string) bool {
		return strings.Contains(s, "\"type\":\"turn_aborted\"") || strings.Contains(s, "\"type\":\"task_complete\"")
	})
}

func (codex) ends(h *Hook) ending {
	return endsUsual(h)
}

func (codex) handed(*Hook) string { return "t" }

// doing: a plan of it waits to be confirmed. Else Esc ends a turn, and closes its window, with no hook; the
// session's rollout says so.
func (codex) doing(h *Hook, id string, _ int) (string, int64) {
	if at := h.planSince(id); at > 0 {
		return "waiting", at
	}
	return cutShort(h.recorded(codex{}.app(), id), `"type":"turn_aborted"`, `"type":"task_started"`), 0
}

// --- its events ---------------------------------------------------------------------------------

func (codex) reads() []string {
	return strings.Fields("hook_event_name tool_name tool_input.command tool_input.file_path tool_input.description session_id cwd " +
		"last_assistant_message transcript_path stop_hook_active turn_id permission_mode prompt source status tool_use_id agent_id agent_type model")
}

func (codex) event(h *Hook) event { return usualEvents[h.Event] }

func (codex) begins(*Hook) bool                        { return true }
func (codex) input(_ []string, stdin io.Reader) string { return readInput(stdin) }

func (codex) foreign() bool { return false }

func (codex) prompts(h *Hook) prompting { return promptIf(h.Ev == evAsk) }

// early: a model call that went well is nothing to tell.
func (codex) early(h *Hook) reach {
	if h.Ev == evModelEnd && h.In.Status != "failed" {
		return reachNone
	}
	return reachAll
}

// enter: a later hook of a session ends its open plan question: the session went on. Not a subagent's hook.
func (codex) enter(h *Hook) bool {
	if h.AgentID == "" && h.Ev != evEnd {
		h.planMoved("terminal")
		if h.Ev == evPrompt {
			h.planApproved()
		}
	}
	return true
}

func (codex) on(h *Hook) {
	rollout := inputFile(h.TPath)
	switch h.Ev {
	case evAsk:
		// Codex hides its prompt while the hook waits, a subagent's too.
		h.permission("codex_perm", "hidden")
	case evEnd:
		// It keeps the children of a hook that ended in time (measured), so the watch of its last turn
		// reads on, and nothing need be sent before this one ends.
		h.sessionOver()
		h.planMoved("gone")
		h.sendState("ended", nil)
	case evStart, evCompact:
		h.usageReport()
		if h.Ev == evStart {
			h.sessStart()
			h.sessModel()
		}
	case evPrompt:
		// The turn before ended on a failure still watched, with no hook: the state
		// comparison starts over, so this turn's running goes.
		if f := strings.Fields(sys.Line(h.run(h.Sid+".aw"), 1)); len(f) > 1 && f[1] != h.Tid {
			h.turnEnded()
		}
		h.newTurn(h.Prompt)
		if rollout != "" && wire.IsID(h.Tid) && h.AgentID == "" {
			pid, _ := agentPid()
			h.later(Job{Kind: "stopped", A: []string{rollout, itoa(sys.Size(rollout))}, N: int64(pid)})
		}
	case evModelEnd:
		if rollout != "" && wire.IsID(h.Tid) {
			h.failWatch(rollout, h.Tid)
		}
	case evCancel:
		// (stopWatch)
		if !h.turnOther() {
			h.interrupted()
			h.turnCleanup()
		}
	case evStop:
		h.noteTurn()
		if plan := h.codexPlan(rollout); plan != "" {
			// The turn ended on "Implement this plan?": a question, not a done; answered in
			// Codex's window.
			h.MsgF = plan
			h.ask(byForm, "codex_plan", wire.Param{K: "plan", V: plan})
			h.alert("question")
			h.planOpen(plan)
			h.turnEnded()
			h.usageReport()
			h.turnCleanup()
		} else if rollout != "" && goalActive(rollout) {
			h.usageReport()
			h.TGoal = "active"
			h.sendState("background", h.turnParams("background", "", false))
			h.TGoal = ""
			h.goalLater(rollout)
			h.turnCleanup()
		} else {
			h.stopFlow()
		}
		h.sessTurn("idle", "")
	}
}

// --- its answers --------------------------------------------------------------------------------

func (codex) waitKey() string                             { return "codex_wait" }
func (codex) undecided(*Hook) string                      { return "" }
func (codex) sequences() bool                             { return false }
func (codex) questions() askFields                        { return usualQuestions }
func (codex) others(*Hook, string) (ids, settle []string) { return nil, nil }
func (codex) cut() string                                 { return "gone" }
func (codex) shown(*Hook, int, string) standing           { return untold{} }

func (codex) give(h *Hook, c choice) string {
	switch c.act {
	case "allow":
		return h.permissionOutput(field("behavior", "allow"))
	case "deny":
		return h.permissionOutput(field("behavior", "deny") + "," + field("message", denied))
	case "deny_reason":
		return h.permissionOutput(field("behavior", "deny") + "," + field("message", c.reason))
	}
	return ""
}

// --- what is known of its sessions ---------------------------------------------------------------

func (codex) config() (name, usual string)                   { return "CODEX_HOME", ".codex" }
func (codex) mode(h *Hook) string                            { return h.codexMode() }
func (codex) startedBy(h *Hook) (report string)              { return h.startedUsual() }
func (codex) joins(_, _ string) bool                         { return false }
func (codex) endedBy(*Hook)                                  {}
func (codex) speaks() bool                                   { return true }
func (codex) lists() (tasks, schedules string)               { return "background_tasks", "session_crons" }
func (codex) doneWait() int64                                { return 0 }
func (codex) opens(string) (turn string, is bool)            { return "", false }
func (codex) verdict(l, turn string, _, _ int64) turnVerdict { return codexLine(l, turn) }
func (codex) served() bool                                   { return false }

func (codex) version(h *Hook) (v, src string) {
	if f := inputFile(h.TPath); f != "" {
		s, _ := sys.Head(f, 65536)
		v = submatch(reCliVersion, s)
	}
	return v, "rollout"
}

func (codex) model(h *Hook) (m, e string) {
	pick(&m, &e, h.In.Model, "")
	tm, te := codexModel(h.recTail())
	first(&m, tm)
	if e = te; e == "" {
		e = codexEffort()
	}
	return m, e
}

func (codex) title(h *Hook) string {
	home := os.Getenv("CODEX_HOME")
	if home == "" {
		home = filepath.Join(sys.Home(), ".codex")
	}
	return lastNamed(filepath.Join(home, "session_index.jsonl"), "\"id\":\""+h.RawSid+"\"", "thread_name")
}

func (codex) used(h *Hook) (u *usageLine, cost string) {
	c, r, ok, lims := usage.Codex(inputFile(h.TPath))
	if lims {
		usage.CacheIn(h.StDir).Seen(usage.AccountOf(h.Agent), r)
	}
	if ok {
		return &usageLine{ctx: c.Used, win: c.Win, src: "rollout", baseline: 12000, Report: r}, ""
	}
	return nil, ""
}

func (codex) usedIn() func(h *Hook, dir, sid, file string) (*usageLine, string) {
	return func(_ *Hook, _, _, file string) (*usageLine, string) {
		if c, _, ok, _ := usage.Codex(file); ok {
			return &usageLine{ctx: c.Used, win: c.Win, src: "rollout", baseline: 12000}, ""
		}
		return nil, ""
	}
}

func (codex) probe() *probe {
	return &probe{
		login: "auth.json",
		at:    func(e event) (ask, heal bool) { return e == evStop, false },
		start: func(h *Hook, exe string, t *talk) (*exec.Cmd, error) {
			t.say = "{\"id\":1,\"method\":\"initialize\",\"params\":{\"clientInfo\":{\"name\":\"simpleterm\",\"version\":\"" + version.Version + "\"}}}\n"
			// A response, never a notification that nests an object with that id.
			to := func(id string) func(string) bool {
				return func(l string) bool {
					return (strings.Contains(l, "\"id\":"+id+",") || strings.Contains(l, "\"id\":"+id+"}")) && !strings.Contains(l, "\"method\":")
				}
			}
			t.next = []turnOf{
				{after: to("1"), say: "{\"method\":\"initialized\"}\n{\"id\":3,\"method\":\"account/read\",\"params\":{}}\n"},
				{after: to("3"), say: "{\"id\":2,\"method\":\"account/rateLimits/read\"}\n"},
			}
			t.is = to("2")
			return probeCmd(h, exe, "app-server")
		},
		read: func(h *Hook, t *talk, ended bool) (usage.Report, string) {
			return t.line(h, ended, func(line string, at int64) (usage.Report, string) {
				return usage.CodexAnswer(line, t.next[1].was, at)
			})
		},
	}
}

// records: it has hooks that tell of a session without its start or a prompt (a title made in passing): such a
// one makes no record.
func (codex) records(h *Hook, f string) bool {
	return h.Ev == evStart || h.Ev == evPrompt || hasRecord(f)
}

// codexMode is the last turn's approval and sandbox policy from the rollout, as
// Codex's permission mode (on-request/read-only).
func (h *Hook) codexMode() string {
	pm := ""
	sys.Lines(h.recTail(), func(l string) {
		if !strings.Contains(l, "\"type\":\"turn_context\"") {
			return
		}
		a := reApproval.FindStringSubmatch(l)
		if a == nil || a[1] == "" {
			return
		}
		pm = a[1]
		if b := reSandbox.FindStringSubmatch(l); b != nil && b[1] != "" {
			pm += "/" + b[1]
		}
	})
	return pm
}

// codexModel is the model and effort of the last turn in rollout tail s: a turn_context, or
// the thread settings applied at a start and after /model (SimpleTerm if/transcript-codex).
func codexModel(s string) (model, eff string) {
	sys.Lines(s, func(l string) {
		switch {
		case strings.Contains(l, "\"type\":\"turn_context\""):
			g := jsonx.GetMap(l, "type", "payload.model", "payload.effort", "payload.collaboration_mode.settings.reasoning_effort")
			if g["type"] == "turn_context" {
				e := g["payload.effort"]
				first(&e, g["payload.collaboration_mode.settings.reasoning_effort"])
				pick(&model, &eff, g["payload.model"], e)
			}
		case strings.Contains(l, "\"thread_settings_applied\""):
			g := jsonx.GetMap(l, "payload.type", "payload.thread_settings.model", "payload.thread_settings.reasoning_effort")
			if g["payload.type"] == "thread_settings_applied" {
				pick(&model, &eff, g["payload.thread_settings.model"], g["payload.thread_settings.reasoning_effort"])
			}
		}
	})
	return model, eff
}

var reTomlEffort = regexp.MustCompile(`^model_reasoning_effort\s*=\s*"([A-Za-z]+)"`)

// codexEffort is the model_reasoning_effort of Codex's config.toml, before its first table:
// what a session starts with when nothing else set one.
func codexEffort() string {
	home := os.Getenv("CODEX_HOME")
	if home == "" {
		home = filepath.Join(sys.Home(), ".codex")
	}
	s, _ := sys.Head(filepath.Join(home, "config.toml"), 65536)
	for _, l := range strings.Split(s, "\n") {
		l = strings.TrimSpace(l)
		if strings.HasPrefix(l, "[") {
			break
		}
		if m := reTomlEffort.FindStringSubmatch(l); m != nil {
			return effOf(m[1])
		}
	}
	return ""
}

// codexTold is what the task_complete of a failed Codex turn tells.
func codexTold(l string) (t fault.Told, say string) {
	say = jsonx.Str(l, "message")
	t = fault.Told{Text: jsonx.Decode(say), Status: status(submatch(reCxStatus, l))}
	if n := submatch(reCxName, l); n != "" {
		t.Names = []string{n}
	}
	// A request the service calls wrong (HTTP 400) comes as its whole answer.
	var body struct {
		Error struct{ Message, Type, Code string }
	}
	if strings.HasPrefix(t.Text, "{") && json.Unmarshal([]byte(t.Text), &body) == nil && body.Error.Message != "" {
		t.Text, say = body.Error.Message, jsonx.TextAll(body.Error.Message)
		t.Names = append(t.Names, body.Error.Code, body.Error.Type)
	}
	return t, say
}

// codexLine judges a line of a Codex rollout for a turn: fail or over.
func codexLine(l, turn string) (r turnVerdict) {
	switch {
	case !strings.Contains(l, "\"turn_id\":\""+turn+"\""):
	case strings.Contains(l, "\"type\":\"task_complete\""):
		r.V = "over"
		if reCxError.MatchString(l) {
			r.V = "fail"
			r.Told, r.Say = codexTold(l)
		}
	case strings.Contains(l, "\"type\":\"turn_aborted\""):
		r.V = "over"
	}
	return r
}

var (
	// Codex: a word, or an object of one word with the status in it.
	reCxName   = regexp.MustCompile("\"codex_error_info\":[{]?\"([a-z_]+)\"")
	reCxStatus = regexp.MustCompile("\"http_status_code\":([0-9]{3})[^0-9]")
	reCxError  = regexp.MustCompile("\"error\":[{]")
)

var (
	reCliVersion = regexp.MustCompile("\"cli_version\" *: *\"([^\"]*)\"")
	reApproval   = regexp.MustCompile("\"approval_policy\":\"([A-Za-z0-9._-]*)\"")
	reSandbox    = regexp.MustCompile("\"sandbox_policy\":[{]\"type\":\"([A-Za-z0-9._-]*)\"")
)

// goalActive: while a Codex /goal is active Codex starts the next turn itself, and each
// turn ends with a Stop; the turns between are not done (measured with 0.165.0).
func goalActive(rollout string) bool {
	active, called := false, false
	sys.EachLine(rollout, func(l []byte) {
		if bytes.Contains(l, []byte("\"type\":\"thread_goal_updated\"")) {
			active, called = bytes.Contains(l, []byte("\"status\":\"active\"")), false
		} else if bytes.Contains(l, []byte("\"name\":\"update_goal\"")) {
			called = true
		}
	})
	return active && !called
}

// goalLater: a goal can also end without a trace in the rollout, and then no next turn
// starts. Codex starts one within milliseconds [measured]: if none started
// codex_goal_check seconds after this Stop, the turn was the last and done goes then.
func (h *Hook) goalLater(rollout string) {
	off := sys.Size(rollout)
	if off < 0 {
		return
	}
	c := h.fork()
	c.MsgF, c.TGoal = c.Last, ""
	c.prep(byForm, c.turnParams("done", "", false))
	_ = sys.Write(h.run(h.Sid+".goal"), h.Rid+"\n")
	c.later(Job{Kind: "goal", N: h.confSecs("codex_goal_check"), A: []string{h.Rid, rollout, itoa(off)}})
	h.adopt(c)
}

// stopWatch tells of a turn that was stopped (Esc), by the line that Codex' record has of it then. Codex has a hook event
// for it, Interrupt, but a hook more changes our plugin, and with that every session that is open at the update refuses
// all of its hooks until it is started again ("plugin contents changed", measured, 0.180.0). It reads as long as the turn
// goes on, and on through the turns that a /goal starts by itself, which have no prompt of their own.
func (h *Hook) stopWatch(j *Job) {
	const most = 16 << 20 // read at once
	off, _ := sys.Uint(j.A[1])
	mark, goal := h.run(h.Sid+".turn"), h.run(h.Sid+".goal")
	mine := func() bool {
		s, _ := sys.Head(mark, 65536)
		return sys.LineOf(s, 4) == "open" && sys.LineOf(s, 5) == h.Tid
	}
	turn, runs, stopped := h.Tid, true, false // the turn that goes on, or went last
	line := func(l string, _ int) bool {
		switch {
		case strings.Contains(l, "\"type\":\"task_started\""):
			if t := jsonx.Str(l, "turn_id"); t != "" {
				turn, runs = t, true
			}
		case !strings.Contains(l, "\"turn_id\":\""+turn+"\""):
		case strings.Contains(l, "\"type\":\"turn_aborted\""):
			stopped = true
		case strings.Contains(l, "\"type\":\"task_complete\""):
			runs = false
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
			h.agent().on(h)
		}
		// Its Stop, which came before, wrote whether a goal goes on.
		if stopped || (!runs && !sys.IsFile(goal)) {
			return
		}
	}
}

func (codex) work(h *Hook, j *Job) {
	switch j.Kind {
	case "stopped":
		h.stopWatch(j)
	case "plan":
		h.planWatch(j.A[0])
	case "goal":
		h.doneUnless(j, h.run(h.Sid+".goal"), 1, func() bool {
			// It started the goal's next turn.
			off, _ := sys.Uint(j.A[2])
			s, _ := sys.From(j.A[1], off, 16<<20)
			return strings.Contains(s, "\"type\":\"task_started\"")
		})
	}
}

func (codex) signals(*Hook) bool { return false }
