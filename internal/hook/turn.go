package hook

import (
	"bytes"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/AhMunGa/simpleterm-agent-hooks/internal/jsonx"
	"github.com/AhMunGa/simpleterm-agent-hooks/internal/sys"
	"github.com/AhMunGa/simpleterm-agent-hooks/internal/wire"
)

// bgTask is work an agent left running when its turn ended, one that counts: not the
// agent's own housekeeping, which never wakes it.
type bgTask struct {
	K                   int // its place in the event's list
	ID, Type, Desc, Cmd string
	Finite              bool // it ends and reports back (a subagent, a workflow)
	Svc                 bool // a shell whose command is a service: nothing the agent waits for
}

type cronList struct {
	N         int
	Sched     string // the first one's
	IDs, Sums []string
	Next      map[int]int64 // the next run, where it is known for sure
}

// copilotTurn is what Copilot's record says of the turn (COPILOT_TX).
type copilotTurn struct {
	Src, Rep string
	Det      []string
}

// fork is a copy of the run for a job whose message differs; adopt takes its jobs.
func (h *Hook) fork() *Hook {
	c := *h
	c.jobs = nil
	return &c
}
func (h *Hook) adopt(c *Hook) { h.jobs = append(h.jobs, c.jobs...) }

// --- the screen (Claude Code only, SimpleTerm sessions only) ----------------------------

// printState writes the session's state for the terminal. Claude Code passes
// terminalSequence on only when every sequence in it is OSC 0, 1, 2, 9, 99, 777 or BEL
// and the whole is 4096 bytes at most: OSC 9 alone is written
// here. BgVal is a background pause's value, written after the state; a written
// bg_clear takes the screen's mark away.
func (h *Hook) printState(st, msg string) {
	if !h.inTab() {
		return
	}
	seq := func(v string) string { return jEsc + "]9;simpleterm:state=" + v + jBel }
	if msg != "" {
		msg = " " + jsonx.Trim(msg, 80, 320)
	}
	s := seq(st + msg)
	switch h.BgVal {
	case "":
	case "bg_clear":
		s += seq("bg_clear")
		_ = os.Remove(h.run(h.Sid + ".bgclr"))
		h.BgVal = ""
	default:
		s += seq(h.BgVal + msg)
	}
	h.print("{\"terminalSequence\":\"" + s + h.UsageSeq + "\"}")
}

func (h *Hook) printUsage() {
	if h.inTab() && h.UsageSeq != "" {
		h.print("{\"terminalSequence\":\"" + h.UsageSeq + "\"}")
	}
}

// printRunning is the state of a running turn: while a paused session's background
// subagents run tools, the pause's own.
func (h *Hook) printRunning() {
	s, err := sys.Head(h.run(h.Sid+".bg"), 4096)
	switch {
	case err != nil:
		h.printState("running", "")
	case sys.LineOf(s, 4) == "ask":
		h.printState("waiting", sys.LineOf(s, 1))
	default:
		h.printState("background", sys.LineOf(s, 1))
	}
}

// --- notes -------------------------------------------------------------------------------

// noteTool and noteTurn let a waiting permission hook see that the agent moved on. A
// new turn starts the file over and ends a background pause. While the screen still
// shows a pause (<session>.bgclr) the turn's output says bg_clear after its state.
func (h *Hook) noteTool() {
	_ = sys.Append(h.run(h.Sid+".res"), itoa(time.Now().Unix())+" tool "+h.FP+"\n")
}

func (h *Hook) noteTurn() {
	_ = sys.Restart(h.run(h.Sid+".res"), itoa(time.Now().Unix())+" turn -\n")
	for _, e := range [...]string{".goal", ".bg"} {
		_ = os.Remove(h.run(h.Sid + e))
	}
	if sys.IsFile(h.run(h.Sid + ".bgclr")) {
		h.BgVal = "bg_clear"
	}
}

func (h *Hook) paused() bool { return sys.IsFile(h.run(h.Sid + ".bg")) }

// turnCleanup removes run files nobody needs a day later. Kept: the holds of an ask
// (until the credentials change), the stopped versions, the failure counts and the sign-ins a
// vendor refused; the mark of a revoked link while its link file is there (without it the
// link would be used again, and its relay answer 410 to every event); for 8 days that a session
// ended (placeLeft); and for 30 days the mark of a pause still on the screen. Folders (usage-cache) stay.
func (h *Hook) turnCleanup() {
	h.ensureCLI()
	es, _ := os.ReadDir(h.runDir())
	for _, e := range es {
		n := e.Name()
		if !e.Type().IsRegular() || strings.HasPrefix(n, "vendor.") || (strings.HasPrefix(n, "ask.") &&
			(strings.HasSuffix(n, ".auth") || strings.HasSuffix(n, ".off") || strings.HasSuffix(n, ".fail"))) {
			continue
		}
		if id, ok := strings.CutSuffix(n, ".revoked"); ok && sys.IsFile(filepath.Join(h.linkDir(), id+".conf")) {
			continue
		}
		keep := 24 * time.Hour
		if strings.HasSuffix(n, ".bgclr") {
			keep *= 30
		} else if strings.HasPrefix(n, "over.") {
			// (Longer than the line of a session without a record stays: 7 days.)
			keep *= 8
		}
		if st, err := e.Info(); err == nil && time.Since(st.ModTime()) > keep {
			_ = os.Remove(h.run(n))
		}
	}
}

// Claude Code's /clear, /resume and /branch go on in the same process, on the same
// screen, under a new session id. A pause still on the screen goes to the new session,
// whose first turn then says bg_clear. The hand-over is named by the folder and taken
// within two minutes.
func (h *Hook) bgHandOut() {
	m := h.run(h.Sid + ".bgclr")
	if h.Agent == "claude" && (h.Reason == "clear" || h.Reason == "resume") && sys.IsFile(m) {
		if sys.Write(h.run("bgclr."+wire.Key(h.Cwd)), "") == nil {
			_ = os.Remove(m)
		}
	}
}

func (h *Hook) bgHandIn() {
	f := h.run("bgclr." + wire.Key(h.Cwd))
	a, ok := sys.Age(f)
	if h.Agent != "claude" || !ok || (h.Src != "clear" && h.Src != "resume" && h.Src != "fork") {
		return
	}
	if a < 2*time.Minute {
		_ = sys.Write(h.run(h.Sid+".bgclr"), "")
	}
	_ = os.Remove(f)
}

// --- who started a turn ----------------------------------------------------------------------

func (h *Hook) listed(ext, v string) bool {
	s, _ := sys.Head(h.run(h.Sid+ext), 65536)
	return v != "" && has(strings.Fields(s), v)
}

func between(s, a, b string) string {
	_, r, ok := strings.Cut(s, a)
	if !ok {
		return ""
	}
	r, _, _ = strings.Cut(r, b)
	return r
}

func hasAny(s string, pre ...string) bool {
	for _, p := range pre {
		if strings.HasPrefix(s, p) {
			return true
		}
	}
	return false
}

// promptOrigin tells who started the turn: user (or we cannot tell), task (background
// work reporting back), schedule, agent. Claude Code names it in source; where that is
// missing (2.1.316) the prompt itself, or the prompt of a wake-up listed at the last
// Stop, says so. Grok Build: the prompt id of a turn it starts itself begins with a
// fixed word (static, 1.0.70). Copilot: a scheduled prompt starts with [Scheduled
// prompt #<id>] (measured 1.0.109).
func (h *Hook) promptOrigin() {
	const notif = "<task-notification>"
	h.PromptBy, h.PromptSched, h.PromptReport = "user", "", false
	report := ""
	switch h.Agent {
	case "grok":
		id := h.PromptID
		switch {
		case hasAny(id, "task-completed-", "subagent-completed-"):
			h.PromptBy, h.PromptReport = "task", true
			_, report, _ = strings.Cut(id, "-completed-")
		case hasAny(id, "bash-completed-", "monitor-completed-", "workflow-completed-"):
			h.PromptBy = "task"
		case hasAny(id, "scheduler-fired-"):
			h.PromptBy = "schedule"
		case hasAny(id, "parent-agent-message-", "parent-message-", "notifications-", "goal-summary-", "goal-classifier-nudge-", "plan-resume-"):
			h.PromptBy = "agent"
		}
		// Grok 1.0.77 runs each scheduled run as a background subagent: the turn its
		// result opens says how to drop the schedule, scheduler_delete("<id>") (the quotes
		// may still be escaped). Its Stop decides.
		if hasAny(id, "subagent-completed-") {
			if _, r, ok := strings.Cut(h.Prompt, "scheduler_delete("); ok {
				if r, ok = strings.CutPrefix(strings.TrimPrefix(r, "\\"), "\""); ok {
					if k := strings.IndexAny(r, "\"\\"); k >= 0 {
						r = r[:k]
					}
					if wire.IsID(r) && !strings.Contains(r, ":") {
						h.PromptSched = r
					}
				}
			}
		}
	case "copilot":
		if hasAny(h.Prompt, "<system_notification>") {
			h.PromptBy = "task"
		} else if hasAny(h.Prompt, "[Scheduled prompt #") {
			h.PromptBy = "schedule"
		}
	default:
		h.PromptReport = hasAny(h.Prompt, notif)
		switch h.Src {
		case "user", "sdk":
		case "loop_wakeup", "schedule_wakeup":
			h.PromptBy = "schedule"
		case "poll_event":
			h.PromptBy = "task"
		case "":
			switch {
			case h.PromptReport:
				h.PromptBy = "task"
			case hasAny(h.Prompt, "<agent-message "):
				h.PromptBy = "agent"
			case hasAny(h.Prompt, "<<autonomous-loop"), h.Prompt != "" && h.listed(".crons", promptSum(h.Prompt)):
				h.PromptBy = "schedule"
			}
		default:
			h.PromptBy = "agent"
		}
		if h.PromptReport {
			report = between(h.Prompt, "<task-id>", "</task-id>")
		}
	}
	// A report on work a scheduled turn started is the schedule's turn too
	// (if/hook-events-background#background).
	if (h.PromptBy == "task" || h.PromptBy == "agent") && wire.IsID(report) && h.listed(".schedtasks", report) {
		h.PromptBy = "schedule"
	}
}

// turnMark writes <session>.turn: line 1 who started this turn, 2 the ids of the
// background tasks that already ran, 3 the schedule the prompt names, 4 open until the
// turn ends, 5 the id of the prompt that started it. A report prompt that comes while
// the turn is open does not start one. Claude Code only: a report
// with another prompt_id does, because the open turn ended without a hook (Esc runs
// none [measured]).
func (h *Hook) turnMark() {
	f, id := h.run(h.Sid+".turn"), ""
	if wire.IsID(h.Tid) {
		id = h.Tid
	}
	if h.PromptReport && (h.Agent == "claude" || h.Agent == "grok") && sys.Line(f, 4) == "open" {
		if was := sys.Line(f, 5); h.Agent == "grok" || id == "" || was == "" || id == was {
			return
		}
	}
	_ = sys.Write(f, h.PromptBy+"\n"+sys.Line(h.run(h.Sid+".stopids"), 1)+"\n"+h.PromptSched+"\nopen\n"+id+"\n")
}

// turnClose: the turn is over; the mark loses its open line and keeps the turn's id.
func (h *Hook) turnClose() {
	f := h.run(h.Sid + ".turn")
	if s, err := sys.Head(f, 65536); err == nil {
		_ = sys.Write(f, sys.LineOf(s, 1)+"\n"+sys.LineOf(s, 2)+"\n"+sys.LineOf(s, 3)+"\n\n"+sys.LineOf(s, 5)+"\n")
	}
}

func (h *Hook) turnBy() string {
	b := h.TurnBy
	if b == "" {
		b = sys.Line(h.run(h.Sid+".turn"), 1)
	}
	switch b {
	case "user", "task", "schedule", "agent":
		return b
	}
	return "unknown"
}

// --- the end of a turn (if/event-v2-turn#turn) ---------------------------------------------------

func (h *Hook) turnParams(end, asks string, late bool) []wire.Param {
	ps := []wire.Param{{K: "turn", V: "1"}, {K: "end", V: end}, {K: "by", V: h.turnBy()}}
	if f := h.Fault; end != "error" {
		_ = os.Remove(h.run(h.Sid + ".fault"))
	} else if f.Kind != "" {
		ps = at(ps, "ekind", f.Kind)
		if h.again() {
			ps = at(ps, "eagain", "true")
		}
		if f.Status > 0 {
			ps = at(ps, "ehttp", strconv.Itoa(f.Status))
		}
		if f.Reset > 0 {
			ps = at(ps, "ereset", itoa(f.Reset))
		}
	}
	ps = at(ps, "asks", asks)
	// OpenCode's Last is the session's title, not the last message.
	if h.Agent != "opencode" {
		last := h.TLast
		if last == "" {
			last = h.Last
		}
		ps = at(ps, "last", last)
	}
	if late {
		ps = at(ps, "late", "true")
	}
	if h.StopAct {
		ps = at(ps, "hook", "true")
	}
	bg, cron := "background_tasks", "session_crons"
	if h.Agent == "grok" {
		bg, cron = "backgroundTasks", "sessionCrons"
	}
	var svc []string
	for _, t := range h.BG {
		if t.Svc {
			svc = append(svc, strconv.Itoa(t.K))
		}
	}
	ps = at(at(at(at(ps, "bgp", bg), "cronp", cron), "prev", strings.Join(h.PrevIDs, " ")), "svc", strings.Join(svc, " "))
	if h.Crons.N > 0 {
		for k, n := range h.Crons.Next {
			ps = at(ps, "next."+strconv.Itoa(k), itoa(n))
		}
		name, off := zone()
		ps = at(at(ps, "tz", name), "tzoff", strconv.Itoa(off))
	}
	return at(ps, "goal", h.TGoal)
}

// zone is the server's time zone: its IANA name ("" when it cannot be read) and its
// offset from UTC now in minutes. A schedule's fields are the server's local time.
func zone() (string, int) {
	_, sec := time.Now().Zone()
	ok := func(v string) bool {
		for i := 0; i < len(v); i++ {
			c := v[i]
			if (c < '0' || c > '9') && (c < 'A' || c > 'Z') && (c < 'a' || c > 'z') && strings.IndexByte("_+-/", c) < 0 {
				return false
			}
		}
		return v != "" && len(v) <= 64 && v[0] != '/'
	}
	if v, set := os.LookupEnv("TZ"); set {
		if v = strings.TrimPrefix(v, ":"); ok(v) {
			return v, sec / 60
		}
		return "", sec / 60
	}
	if t, err := filepath.EvalSymlinks("/etc/localtime"); err == nil {
		if _, v, found := strings.Cut(t, "zoneinfo/"); found && ok(v) {
			return v, sec / 60
		}
	}
	if v := strings.TrimSpace(sys.Line("/etc/timezone", 1)); ok(v) {
		return v, sec / 60
	}
	return "", sec / 60
}

// bgSummary is the first counted task (or, with only schedules, the first one) as a
// short line. Services are left out of the name and the number while other work runs
// (AhMunGa/simple-term#381).
func (h *Hook) bgSummary() string {
	if len(h.BG) == 0 {
		s := h.Crons.Sched
		if s == "" {
			s = "wake-up"
		}
		s = "scheduled: " + s
		if h.Crons.N > 1 {
			s += " (+" + strconv.Itoa(h.Crons.N-1) + " more)"
		}
		return jsonx.Trim(s, 80, 320)
	}
	var work []bgTask
	for _, t := range h.BG {
		if !t.Svc {
			work = append(work, t)
		}
	}
	if len(work) == 0 {
		work = h.BG
	}
	s := work[0].Desc
	if s == "" {
		s = work[0].Cmd
	}
	if s == "" {
		s = "task"
	}
	if work[0].Type != "" {
		s = work[0].Type + ": " + s
	}
	if n := len(work) - 1; n > 0 {
		s += " (+" + strconv.Itoa(n)
		// The event's first ten tasks are read.
		if len(h.BG) >= 10 {
			s += " or"
		}
		s += " more)"
	}
	return jsonx.Trim(s, 80, 320)
}

// speaks7501: Claude Code 2.1.295+ reports itself through OSC 7501, and SimpleTerm then
// follows that. It drops a hook's OSC 7501, so the hook writes a pause as one more OSC 9
// value after the state (if/terminal-signals-bg). A guess from the environment and the
// transcript's version.
func (h *Hook) speaks7501() bool {
	if os.Getenv("TMUX") != "" || os.Getenv("STY") != "" {
		return false
	}
	switch strings.ToLower(os.Getenv("CLAUDE_CODE_DISABLE_TERMINAL_TITLE")) {
	case "", "0", "false":
	default:
		return false
	}
	f := inputFile(h.TPath)
	if f == "" {
		return false
	}
	s, cut, _ := sys.Tail(f, 65536)
	v := strings.Split(lastVersion(s, cut), ".")
	if len(v) < 3 {
		return false
	}
	var n [3]int
	for k := range n {
		var err error
		if n[k], err = strconv.Atoi(v[k]); err != nil {
			return false
		}
	}
	return n[0] > 2 || (n[0] == 2 && (n[1] > 1 || (n[1] == 1 && n[2] >= 295)))
}

// bgPause: the turn ended and the agent waits for background work or a schedule. Not
// done: the state says background (or scheduled), unless the last message asks the user
// something: then the user is told, as question. <session>.bg holds meanwhile: line 1
// the state's message, 2 screen when the screen value went out, 3 the pause's token, 4
// ask.
func (h *Hook) bgPause(ask bool) {
	sum := h.bgSummary()
	msg, flag, mark := sum, "", ""
	if ask {
		msg, mark = jsonx.Trim(h.Last, 80, 320), "ask"
	}
	if h.inTab() && h.speaks7501() {
		flag, h.BgVal = "screen", "bg_working"
		if ask {
			h.BgVal = "bg_question"
		}
	}
	_ = sys.Write(h.run(h.Sid+".bg"), msg+"\n"+flag+"\n"+h.Rid+"\n"+mark+"\n")
	if flag != "" {
		_ = sys.Write(h.run(h.Sid+".bgclr"), "")
	}
	if ask {
		h.MsgF = h.Last
		h.prep(h.turnParams("background", "true", false))
		h.send("question", h.Rid, "all", "", "")
		h.turnEnded()
		h.printState("waiting", h.Last)
		return
	}
	end := "background"
	if len(h.BG) == 0 && h.Crons.N > 0 {
		end = "scheduled"
	}
	token := h.Rid
	h.printState("background", sum)
	h.sendState(end, h.turnParams(end, h.Asks, false))
	finite := false
	for _, t := range h.BG {
		finite = finite || t.Finite
	}
	if len(h.BG) > 0 && !finite {
		h.bgLater(token, sum)
	}
}

// bgLater: only work that may run for good is left: it may never wake the agent. After
// bg_done_after seconds of the same pause, done goes once, saying what still runs.
func (h *Hook) bgLater(token, what string) {
	w := h.confSecs("bg_done_after")
	if len(h.Links) == 0 || w <= 0 {
		return
	}
	c := h.fork()
	c.MsgF, c.NoMsg = c.doneMsg(what), false
	c.prep(c.turnParams("done", c.Asks, true))
	c.later(Job{Kind: "bgdone", N: w, A: []string{token}})
	h.adopt(c)
}

// doneMsg is the last message and what still runs: the suffix is kept whole and the
// message gives way (200 characters, 800 bytes in all).
func (h *Hook) doneMsg(what string) string {
	s := jsonx.Trim("(still running in the background: "+what+")", 120, 480)
	if left := 200 - len(s) - 1; h.Last != "" && left > 20 {
		return jsonx.Trim(h.Last, left, 800-len(s)-1) + " " + s
	}
	return s
}

// doneLater sends done done_delay seconds from now unless something of the session
// happens first: another Stop hook may have kept the agent going, and then its next
// event comes within moments.
func (h *Hook) doneLater() {
	if len(h.Links) == 0 {
		return
	}
	w := h.doneDelay()
	if w <= 0 || sys.Write(h.run(h.Sid+".pend"), h.Rid+"\n") != nil {
		h.send("done", h.Rid, "all", "", "")
		return
	}
	h.later(Job{Kind: "done", N: w, A: []string{h.Rid}})
}

// lateDone is the child's side of doneLater, bgLater and goalLater: the event is made
// then (a link refuses events more than 5 minutes old).
func (h *Hook) lateDone(j *Job) {
	f, line := h.run(h.Sid+".pend"), 1
	switch j.Kind {
	case "bgdone":
		f, line = h.run(h.Sid+".bg"), 3
	case "goal":
		f = h.run(h.Sid + ".goal")
	}
	mine := func() bool { return sys.Line(f, line) == j.A[0] }
	// A wait of minutes ends early when it is over.
	if !sys.Sleep(time.Duration(j.N)*time.Second, 15*time.Second, mine) {
		return
	}
	if j.Kind == "goal" {
		// Codex started the goal's next turn.
		off, _ := sys.Uint(j.A[2])
		if s, _ := sys.From(j.A[1], off, 16<<20); strings.Contains(s, "\"type\":\"task_started\"") {
			return
		}
	}
	if os.Remove(f) == nil {
		h.sendAgain("done", "all")
	}
}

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
	if len(h.Links) == 0 || off < 0 {
		return
	}
	c := h.fork()
	c.MsgF, c.TGoal = c.Last, ""
	c.prep(c.turnParams("done", "", false))
	_ = sys.Write(h.run(h.Sid+".goal"), h.Rid+"\n")
	c.later(Job{Kind: "goal", N: h.confSecs("codex_goal_check"), A: []string{h.Rid, rollout, itoa(off)}})
	h.adopt(c)
}

// stopDone is the done of the turn that just ended (what: what still runs, if anything).
func (h *Hook) stopDone(what string) {
	h.MsgF = h.Last
	if what != "" {
		h.MsgF = h.doneMsg(what)
	}
	if h.StopAct {
		h.XFlags = ",\"stop_hook_active\":true"
	}
	h.prep(h.turnParams("done", h.Asks, false))
	st := "done"
	if h.turnBy() == "schedule" && h.Asks != "true" {
		// The last turn a schedule started, not one that ended asking: no alert anywhere
		// (if/hook-events-scheduled#scheduled-end). The tunnels only, at once, and the screen says it was
		// a scheduled turn so that the agent's own 7501 done stays quiet too.
		st = "done_scheduled"
		h.send("done", h.Rid, "tunnel", "", "")
	} else {
		h.doneLater()
	}
	h.turnEnded()
	h.usageReport()
	h.printState(st, "")
	h.turnCleanup()
}

const schedMax = 32

// schedTasks keeps <session>.schedtasks: the ids of the background work that a scheduled
// turn started, so that the turn its report starts is the schedule's too. A Stop with no
// schedule left removes it.
func (h *Hook) schedTasks(ids []string) {
	f := h.run(h.Sid + ".schedtasks")
	if h.Crons.N == 0 {
		_ = os.Remove(f)
		return
	}
	var keep []string
	for _, v := range strings.Fields(sys.Line(f, 1)) {
		if wire.IsID(v) {
			keep = append(keep, v)
		}
	}
	if h.TurnBy == "schedule" {
		for _, v := range append(ids[:len(ids):len(ids)], h.Cop.Det...) {
			if wire.IsID(v) && !has(h.PrevIDs, v) && !has(keep, v) {
				keep = append(keep, v)
			}
		}
	}
	keep = keep[max(len(keep)-schedMax, 0):]
	writeOrRemove(f, strings.Join(keep, " "))
}

func writeOrRemove(f, s string) {
	if s == "" {
		_ = os.Remove(f)
	} else {
		_ = sys.Write(f, s+"\n")
	}
}

// stopFlow decides whether a Stop is done, or not yet. Not done while the agent waits
// for work it started or for a schedule, unless a person typed this turn and only work
// that ran before it is left, only services are left, or the last message asks the user
// something. A turn a schedule started while a schedule is still set stays quiet; the
// Stop that finds the schedule gone is the done (if/hook-events-background#background).
func (h *Hook) stopFlow() {
	mark, _ := sys.Head(h.run(h.Sid+".turn"), 65536)
	h.TurnBy, h.PrevIDs = sys.LineOf(mark, 1), strings.Fields(sys.LineOf(mark, 2))
	sched := sys.LineOf(mark, 3)
	h.turnClose()
	// Who started it, as only the turn's end can tell (if/hook-events-scheduled#by-schedule).
	// Grok: the result of a scheduled run names one of the session's schedules.
	if h.TurnBy == "task" && sched != "" && (has(h.Crons.IDs, sched) || h.listed(".cronids", sched)) {
		h.TurnBy = "schedule"
	}
	user := h.TurnBy == "" || h.TurnBy == "user"
	writeOrRemove(h.run(h.Sid+".cronids"), strings.Join(h.Crons.IDs, " "))
	if h.Agent == "copilot" {
		// A prompt that starts like a scheduled one is a person's when the session's last
		// user.message has no schedule-<id> source.
		if r, ok := strings.CutPrefix(strings.TrimPrefix(h.Cop.Src, ":"), "schedule-"); h.TurnBy == "schedule" && h.Cop.Src != "" &&
			(!ok || r == "" || !jsonx.IsDigits(r[:1])) {
			h.TurnBy, user = "user", true
		}
		// The work a notification reports on may be a scheduled turn's.
		if h.TurnBy == "task" && h.listed(".schedtasks", h.Cop.Rep) {
			h.TurnBy = "schedule"
		}
	}
	var ids []string
	old, services := len(h.BG) > 0, true
	for _, t := range h.BG {
		if t.ID != "" {
			ids = append(ids, t.ID)
		}
		old = old && t.ID != "" && has(h.PrevIDs, t.ID)
		services = services && t.Svc
	}
	_ = sys.Write(h.run(h.Sid+".stopids"), strings.Join(ids, " ")+"\n")
	sums := ""
	if h.Crons.N > 0 {
		sums = strings.Join(h.Crons.Sums, " ")
	}
	writeOrRemove(h.run(h.Sid+".crons"), sums)
	h.schedTasks(ids)
	h.Asks = ""
	if h.Agent != "opencode" {
		h.Asks = strconv.FormatBool(asksUser(h.Last))
	}
	n, what := len(h.BG), ""
	if n > 0 {
		what = h.bgSummary()
	}
	switch {
	case n == 0 && h.Crons.N == 0,
		user && (n == 0 || old),
		// Only a turn a schedule started waits for the schedule.
		n == 0 && h.TurnBy != "schedule",
		n > 0 && services && (h.Crons.N == 0 || h.TurnBy != "schedule"):
		h.stopDone(what)
		return
	}
	h.usageReport()
	h.bgPause(h.Asks == "true")
	h.turnCleanup()
}

// titleReply: the Stop of a hidden turn that names the thread (Codex) is no turn end. For
// Claude Code there is no evidence that one comes, but its Stop is checked too.
func (h *Hook) titleReply() bool {
	r := strings.TrimLeft(h.Last, " ")
	return h.Event == "Stop" && (h.Agent == "codex" || h.Agent == "claude") && (strings.HasPrefix(r, "{\\\"title\\\":") || strings.HasPrefix(r, "{\"title\":"))
}

// turnOther is true when the event names a turn other than the one the mark has: the
// report of a cancelled turn that came after the next turn had started (Grok Build
// 1.0.77 documents that it can).
func (h *Hook) turnOther() bool {
	if !wire.IsID(h.Tid) {
		return false
	}
	t := sys.Line(h.run(h.Sid+".turn"), 5)
	return t != "" && t != h.Tid
}
