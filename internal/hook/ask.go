package hook

import (
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/AhMunGa/simpleterm-agent-hooks/internal/jsonx"
	"github.com/AhMunGa/simpleterm-agent-hooks/internal/sys"
	"github.com/AhMunGa/simpleterm-agent-hooks/internal/usage"
)

// Usage asks (if/usage-ask). At a turn's end the agent's own program is asked for the
// account's limits, in the background, without a model request: while the app is connected,
// and for 24 hours after it last looked at this host's usage. Measured with 0 model requests:
// Claude Code 2.1.316 and 2.1.317, Codex 0.165.0, Antigravity 1.5.27 (macOS). What guards the
// others: a version whose answer shows model use or a hook is never asked again, nor one that
// failed 3 times in a row (run/ask.<agent>.off).

// askPlan is an ask that may run.
type askPlan struct {
	acct     usage.Account
	exe, ver string
	slot     string // run/ask.<agent>.<hash>
}

// probe is how an agent is asked.
type probe struct {
	only     bool   // no one but the agent can ask with its login (UsageVendor)
	keychain bool   // reads the macOS login keychain; shut sessions must not ask or write .auth
	login    string // the file of its login in its folder, "": none that tells
	// at tells whether an event asks, and whether only to heal an entry (usageAsk).
	at func(e event) (ask, heal bool)
	// again tells whether the login changed since a sign-in failed (mark), nil: by its file.
	again func(mark string) bool
	// start is the program, and what is said to it; read is its answer.
	start func(h *Hook, exe string, t *talk) (*exec.Cmd, error)
	read  func(h *Hook, t *talk, ended bool) (usage.Report, string)
}

// resolve follows the links of an executable to the end.
func resolve(p string) string {
	for range 16 {
		t, err := os.Readlink(p)
		if err != nil {
			break
		}
		if !filepath.IsAbs(t) {
			t = filepath.Join(filepath.Dir(p), t)
		}
		p = t
	}
	if !sys.IsFile(p) || strings.ContainsAny(p, "\r\n") {
		return ""
	}
	return p
}

// askVersion is the version of the executable an ask runs: that of a native install's path
// (.../versions/<version>), else what run/ver.<agent> has for the same file ("unknown" when
// --version gave none). "" when it has to be measured first.
func (h *Hook) askVersion(agent, exe string) string {
	if d := filepath.Dir(exe); filepath.Base(d) == "versions" {
		if v := strings.TrimSuffix(filepath.Base(exe), ".exe"); verOK(v) {
			return v
		}
	}
	c := h.run("ver." + agent)
	if sys.Line(c, 1) != exe || sys.Newer(exe, c) {
		return ""
	}
	if v := sys.Line(c, 2); verOK(v) {
		return v
	}
	return "unknown"
}

func (h *Hook) askStopped(agent, ver string) bool {
	s, _ := sys.Head(h.run("ask."+agent+".off"), 4096)
	return has(strings.Split(s, "\n"), ver)
}

var reFails = regexp.MustCompile("^([0-9A-Za-z.+_-]+) ([1-9][0-9]{0,8})$")

// askFails is the failed asks in a row of a version (run/ask.<agent>.fail).
func (h *Hook) askFails(agent, ver string) int64 {
	s, _ := sys.Head(h.run("ask."+agent+".fail"), 4096)
	s, _, _ = strings.Cut(s, "\n")
	if m := reFails.FindStringSubmatch(s); m != nil && m[1] == ver {
		n, _ := sys.Uint(m[2])
		return n
	}
	return 0
}

func (h *Hook) askStop(agent, ver string) {
	if !h.askStopped(agent, ver) {
		_ = sys.Append(h.run("ask."+agent+".off"), ver+"\n")
	}
}

// askCount counts a failed ask; the third in a row stops the version. The count is written
// first: it stops the version too.
func (h *Hook) askCount(agent, ver string, failed bool) {
	f := h.run("ask." + agent + ".fail")
	if !failed {
		_ = sys.Remove(f)
		return
	}
	n := h.askFails(agent, ver) + 1
	if sys.Replace(f, ver+" "+itoa(n)+"\n", 0o600) == nil && n >= 3 {
		h.askStop(agent, ver)
	}
}

// askSlot is run/ask.<agent>.<hash>: the start of the account's last ask.
func (h *Hook) askSlot(a usage.Account) string { return h.run("ask." + a.Agent + "." + a.Hash()) }

// askRecent: the last ask started less than 5 minutes ago (a time more than 60 seconds ahead
// does not count).
func (h *Hook) askRecent(slot string) bool {
	t, ok := sys.Uint(sys.Line(slot, 1))
	return ok && h.Now-t < 300 && t-h.Now <= 60
}

// askReady checks the conditions of if/usage-ask#conditions from the executable on, in their
// order, and takes the 5-minute slot. why: the reason there is no ask. measure is called when
// the version has to be found first.
func (h *Hook) askReady(agent, exe string, measure func(exe string)) (p askPlan, why string) {
	p = askPlan{acct: usage.AccountOf(agent)}
	ask := agents[agent].probe()
	if ask == nil {
		return p, "unsupported"
	}
	if p.exe = resolve(exe); p.exe == "" {
		return p, "no_command"
	}
	if p.ver = h.askVersion(agent, p.exe); p.ver == "" {
		measure(p.exe)
		if p.ver = h.askVersion(agent, p.exe); p.ver == "" {
			return p, "version_pending"
		}
	}
	if h.askStopped(agent, p.ver) || h.askFails(agent, p.ver) >= 3 {
		return p, "stopped"
	}
	p.slot = h.askSlot(p.acct)
	login := ""
	if ask.login != "" {
		login = filepath.Join(p.acct.Dir, ask.login)
	}
	// After a failed sign-in, or an account without plan limits: not before the login changed.
	if mark := p.slot + ".auth"; sys.IsFile(mark) {
		again := login != "" && sys.Newer(login, mark)
		if ask.again != nil {
			again = ask.again(mark)
		}
		if !again {
			return p, "signed_out"
		}
		_ = sys.Remove(mark)
	}
	if h.askRecent(p.slot) {
		return p, "recent"
	}
	if login != "" {
		if d := usage.RefreshDue(agent, login, h.Now); d != "" {
			h.log("usage-ask", agent, "skipped:", d)
			return p, "refresh_due"
		}
	}
	// The slot is taken at once: turn ends of several sessions may come together.
	unlock, err := sys.Lock(p.slot+".lk", 0)
	if err != nil {
		return p, "recent"
	}
	defer unlock()
	if h.askRecent(p.slot) || sys.Write(p.slot, itoa(h.Now)+"\n") != nil {
		return p, "recent"
	}
	return p, ""
}

// usageAsk starts an ask at a turn's end. At the other hooks of a Claude Code or Antigravity
// session (Antigravity: before each model call) it heals an entry an ask would mend
// (usage.Stale: none, login_locked, every window past its reset), so a long turn does not show
// nothing until its end (AhMunGa/simple-term#1541). With nothing to heal that costs one read of
// the entry.
func (h *Hook) usageAsk() { h.usageAskAs(false) }

// usageAskAs runs usageAsk for this hook. When accountOnly is true (a subordinate or
// nested session whose own alerts and state are skipped by ours), it refreshes links and
// creates run/ lazily only when an ask is actually needed, and sends only account-level
// fields (no sid, dir, cwd, mux, or pane).
func (h *Hook) usageAskAs(accountOnly bool) {
	p := h.agent().probe()
	if p == nil {
		return
	}
	ask, heal := p.at(h.Ev)
	if !ask || (heal && !usage.CacheIn(h.StDir).Stale(usage.AccountOf(h.Agent), h.Now)) {
		return
	}
	if accountOnly {
		h.refreshLinks()
	}
	if !h.usageOn() || !h.confOn("usage_ask") || !(h.tunnelLive() || h.usageActive()) {
		return
	}
	exe := sys.LookPath(h.Agent)
	if exe == "" {
		return
	}
	if accountOnly {
		_ = sys.MkPrivate(h.StDir, h.runDir())
	}
	// Wait out the 5 minutes before looking at the keychain, and a session the login
	// keychain is shut to (an SSH login on macOS) asks nothing for keychain-backed
	// agents: Claude Code would answer not-subscriber and write a permanent .auth mark,
	// and agy would overwrite a healthy entry with login_locked.
	if (heal || p.keychain) && h.askRecent(h.askSlot(usage.AccountOf(h.Agent))) {
		return
	}
	if p.keychain && h.keychainShut() {
		return
	}
	plan, why := h.askReady(h.Agent, exe, func(exe string) { h.measureVersion(h.Agent, exe) })
	if why != "" {
		return
	}
	// The report carries the common fields of this turn's end, or account-only fields
	// when triggered by a subordinate/nested session.
	if accountOnly {
		h.accountCommon(plan.ver)
	} else {
		h.common()
	}
	h.later(Job{Kind: "ask", A: []string{plan.exe, plan.ver, plan.slot}})
}

// runAsk is the ask in the background. Its answer goes to the cache and, while the app is
// connected, to the tunnels; never to a relay.
func (h *Hook) runAsk(p askPlan) (usage.Entry, string) {
	agent := p.acct.Agent
	h.log("usage-ask", agent, p.ver)
	r, fail := h.askAgent(p)
	at := h.Now
	if fail == usage.Spent {
		h.askStop(agent, p.ver)
		fail = usage.Failed
	}
	switch fail {
	case "":
		h.askCount(agent, p.ver, false)
	case usage.Failed, usage.Timeout:
		h.askCount(agent, p.ver, true)
	case usage.Auth, usage.NotSubscriber:
		_ = sys.Write(p.slot+".auth", "")
	}
	res := fail
	first(&res, "ok")
	h.log("usage-ask", agent, res)
	c := usage.CacheIn(h.StDir)
	if fail != "" {
		e, _ := c.Failed(p.acct, fail)
		return e, fail
	}
	e, err := c.Answered(p.acct, r, "ask", at, p.ver)
	if err != nil {
		h.log("usage-ask", agent, "not-kept")
	}
	h.askReport = r
	return e, ""
}

// askJob is the ask that a turn's end started.
func (h *Hook) askJob(j *Job) {
	p := askPlan{acct: usage.AccountOf(h.Agent), exe: j.A[0], ver: j.A[1], slot: j.A[2]}
	_, fail := h.runAsk(p)
	h.refreshLinks()
	if !h.tunnelLive() {
		return
	}
	js, uq := "", ",\"uq\":{\"src\":\"ask\",\"at\":"+itoa(h.Now)+",\"ok\":true}"
	if fail == "" {
		_, js = (&usageLine{Report: h.askReport}).text(h.App)
	} else {
		uq = ",\"uq\":{\"src\":\"ask\",\"at\":" + itoa(h.Now) + ",\"ok\":false,\"err\":\"" + fail + "\"}"
	}
	h.UsageV1, h.UsageV2, h.NoMsg = js, uq, true
	h.prep(noClaim, nil)
	h.deliver(&Job{Ev: h.newEvent("usage", usageRid()), Scope: "tunnel"})
}

// askAgent runs the agent once and reads its answer. Now and TS are then the time it came.
func (h *Hook) askAgent(p askPlan) (r usage.Report, fail string) {
	limit := 60 * time.Second
	if n, ok := sys.Uint(sys.TestEnv("ASK_WAIT")); ok && n >= 1 && n <= 60 {
		limit = time.Duration(n) * time.Second
	}
	ask, t := agents[p.acct.Agent].probe(), &talk{limit: limit}
	c, err := ask.start(h, p.exe, t)
	if err != nil {
		return r, usage.Failed
	}
	ended := t.run(c)
	h.TS = testInt("TS", time.Now().Unix())
	h.Now = h.TS
	return ask.read(h, t, ended)
}

// line is the answer that came as a line, as the agent's own reader takes it.
func (t *talk) line(h *Hook, ended bool, read func(line string, at int64) (usage.Report, string)) (r usage.Report, fail string) {
	line := t.answer[:min(len(t.answer), 262144)]
	switch {
	case t.hookRan():
		// The guard against recursion did not hold, or the ask ran as a turn.
		return r, usage.Spent
	case line == "" && !ended:
		return r, usage.Timeout
	case line == "":
		return r, usage.Failed
	}
	return read(line, h.TS)
}

// hookRan: Claude Code's output names a hook that ran in the ask (--include-hook-events).
func (t *talk) hookRan() bool {
	for _, k := range [...]string{"hook_started", "hook_progress", "hook_response"} {
		if strings.Contains(string(t.out.b), "{\"type\":\"system\",\"subtype\":\""+k+"\"") {
			return true
		}
	}
	return false
}

// keychainShut is keychainLocked for this session, looked at once per 5 minutes
// (run/<session>.kc: shut or open): a heal that askReady then turns down (a stopped
// version, a refresh due) comes again at every model call.
func (h *Hook) keychainShut() bool {
	sid := h.Sid
	if sid == "" {
		sid = "usage"
	}
	f := h.run(sid + ".kc")
	if a, ok := sys.Age(f); ok && a < 5*time.Minute && a > -time.Minute {
		switch sys.Line(f, 1) {
		case "shut":
			return true
		case "open":
			return false
		}
	}
	shut := keychainLocked()
	v := "open"
	if shut {
		v = "shut"
	}
	_ = sys.Write(f, v+"\n")
	return shut
}

// keychainLocked: macOS does not open the login keychain to this session.
// In a test build (-tags hooktest / go test), SIMPLETERM_HOOK_TEST_KEYCHAIN ("open" or "locked")
// overrides the host check, also in a run without SIMPLETERM_HOOK_TEST=1: a test's temporary HOME
// has no macOS login keychain. Released builds have sys.Testing == false and ignore it.
var keychainLocked = func() bool {
	if sys.Testing {
		if v := os.Getenv("SIMPLETERM_HOOK_TEST_KEYCHAIN"); v != "" {
			return v == "locked"
		}
	}
	if runtime.GOOS != "darwin" {
		return false
	}
	_, err := sys.Output(2*time.Second, "/usr/bin/security", "show-keychain-info")
	return err != nil
}

// capped keeps the first bytes written to it and drops the rest.
type capped struct {
	mu   sync.Mutex
	b    []byte
	max  int
	line func(string)
	at   int
}

func (w *capped) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.b = append(w.b, p[:min(len(p), w.max-len(w.b))]...)
	w.lines(false)
	return len(p), nil
}

func (w *capped) lines(end bool) {
	for w.line != nil {
		k := strings.IndexByte(string(w.b[w.at:]), '\n')
		if k < 0 {
			if end && w.at < len(w.b) {
				w.line(string(w.b[w.at:]))
				w.at = len(w.b)
			}
			return
		}
		l := string(w.b[w.at : w.at+k])
		w.at += k + 1
		w.line(l)
	}
}

// talk is one conversation with an agent's program: say on its input, then each next once its line came,
// until a line is the answer. The input stays open until then, so the program cannot end for want of it.
type talk struct {
	say      string
	next     []turnOf
	is       func(string) bool
	limit    time.Duration
	out, err capped
	answer   string
}

// turnOf is what is said once a line for which after holds came; was is that line.
type turnOf struct {
	after func(string) bool
	say   string
	was   string
}

// run ends with everything the program started gone. false: it took longer than the limit.
func (t *talk) run(c *exec.Cmd) bool {
	t.out.max, t.err.max = 1<<20, 65536
	c.Stdout = &t.out
	c.WaitDelay = time.Second
	got, done := make(chan struct{}), make(chan struct{})
	if t.is == nil {
		c.Stderr = &t.err
	} else {
		in, err := c.StdinPipe()
		if err != nil {
			return true
		}
		defer in.Close()
		t.out.line = func(l string) {
			if k := slices.IndexFunc(t.next, func(n turnOf) bool { return n.was == "" }); k >= 0 && t.next[k].after(l) {
				t.next[k].was = l
				_, _ = in.Write([]byte(t.next[k].say))
			}
			if t.answer == "" && t.is(l) {
				t.answer = jsonx.Spaces(l)
				close(got)
			}
		}
		defer func() { t.out.line = nil }()
		if err = c.Start(); err != nil {
			return true
		}
		_, _ = in.Write([]byte(t.say))
		defer t.wait(c, done)
		go func() { _ = c.Wait(); close(done) }()
		select {
		case <-got:
		case <-done:
			t.out.mu.Lock()
			t.out.lines(true)
			t.out.mu.Unlock()
		case <-time.After(t.limit):
			_ = in.Close()
			return false
		}
		_ = in.Close()
		return true
	}
	if c.Start() != nil {
		return true
	}
	defer t.wait(c, done)
	go func() { _ = c.Wait(); close(done) }()
	select {
	case <-done:
		return true
	case <-time.After(t.limit):
		return false
	}
}

// wait gives the program 3 seconds to end and then ends what is left of its group.
func (t *talk) wait(c *exec.Cmd, done chan struct{}) {
	g := sys.GroupOf(c)
	select {
	case <-done:
	case <-time.After(3 * time.Second):
	}
	if g.Alive() {
		g.Kill()
	}
	<-done
	g.Close()
}
