package hook

import (
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/AhMunGa/simpleterm-agent-hooks/internal/jsonx"
	"github.com/AhMunGa/simpleterm-agent-hooks/internal/sys"
	"github.com/AhMunGa/simpleterm-agent-hooks/internal/usage"
	"github.com/AhMunGa/simpleterm-agent-hooks/internal/version"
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

var reAgyVersion = regexp.MustCompile("^([0-9]+)[.]([0-9]+)[.]([0-9]+)")

// agyAsks: 1.5.22 is the first agy with usage --json. A version that is not known is never
// started with it.
func agyAsks(v string) bool {
	m := reAgyVersion.FindStringSubmatch(v)
	if m == nil {
		return false
	}
	n := 0
	for _, p := range m[1:] {
		k, err := strconv.Atoi(p)
		if err != nil || k > 999 {
			return false
		}
		n = n*1000 + k
	}
	return n >= 1005022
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
		_ = os.Remove(f)
		return
	}
	n := h.askFails(agent, ver) + 1
	if sys.Replace(f, ver+" "+itoa(n)+"\n", 0o600) == nil && n >= 3 {
		h.askStop(agent, ver)
	}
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
	if p.exe = resolve(exe); p.exe == "" {
		return p, "no_command"
	}
	if p.ver = h.askVersion(agent, p.exe); p.ver == "" {
		measure(p.exe)
		if p.ver = h.askVersion(agent, p.exe); p.ver == "" {
			return p, "version_pending"
		}
	}
	if agent == "agy" && !agyAsks(p.ver) {
		return p, "unsupported"
	}
	if h.askStopped(agent, p.ver) || h.askFails(agent, p.ver) >= 3 {
		return p, "stopped"
	}
	p.slot = h.askSlot(p.acct)
	login := ""
	switch agent {
	case "claude":
		login = filepath.Join(p.acct.Dir, ".credentials.json")
	case "codex":
		login = filepath.Join(p.acct.Dir, "auth.json")
	}
	// After a failed sign-in, or an account without plan limits: not before the login changed.
	// agy on macOS has no file that could tell, so its mark ends after an hour.
	if mark := p.slot + ".auth"; sys.IsFile(mark) {
		again := login != "" && sys.Newer(login, mark)
		if agent == "agy" {
			a, _ := sys.Age(mark)
			again = a > time.Hour
			for _, f := range agyTokens() {
				again = again || sys.Newer(f, mark)
			}
		}
		if !again {
			return p, "signed_out"
		}
		_ = os.Remove(mark)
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
	lock := p.slot + ".lk"
	if a, ok := sys.Age(lock); ok && a > 5*time.Minute {
		_ = os.Remove(lock)
	}
	if !sys.Claim(lock, "") {
		return p, "recent"
	}
	defer os.Remove(lock)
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
func (h *Hook) usageAsk() {
	heal := false
	switch h.Agent + ":" + h.Event {
	case "claude:Stop", "claude:StopFailure", "codex:Stop", "agy:Stop":
	case "claude:SessionStart", "claude:UserPromptSubmit", "claude:PostToolUse", "claude:PostToolUseFailure",
		"claude:PostCompact", "claude:PostModelSwitch", "agy:PreInvocation":
		if heal = usage.CacheIn(h.StDir).Stale(usage.AccountOf(h.Agent), h.Now); !heal {
			return
		}
	default:
		return
	}
	if !h.usageOn() || !h.confOn("usage_ask") || (h.Agent == "codex" && !h.confOn("usage_ask_codex")) || !(h.tunnelLive() || h.usageActive()) {
		return
	}
	exe := sys.LookPath(h.Agent)
	if exe == "" {
		return
	}
	// A heal waits out the 5 minutes before it looks at the keychain, and a session the login
	// keychain is shut to (an SSH login on macOS) asks nothing: Claude Code would answer
	// not-subscriber there and stop the asks.
	if heal && (h.askRecent(h.askSlot(usage.AccountOf(h.Agent))) || h.keychainShut()) {
		return
	}
	p, why := h.askReady(h.Agent, exe, func(exe string) { h.measureVersion(h.Agent, exe) })
	if why != "" {
		return
	}
	// The report carries the common fields of this turn's end.
	h.common()
	h.later(Job{Kind: "ask", A: []string{p.exe, p.ver, p.slot}})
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
	e, _ := c.Answered(p.acct, r, "ask", at, p.ver)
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
	h.prep(nil)
	h.deliver(&Job{Ev: h.newEvent("usage", usageRid()), Scope: "tunnel"})
}

// askAgent runs the agent once and reads its answer. Now and TS are then the time it came.
func (h *Hook) askAgent(p askPlan) (r usage.Report, fail string) {
	limit := 60 * time.Second
	if n, ok := sys.Uint(sys.TestEnv("ASK_WAIT")); ok && n >= 1 && n <= 60 {
		limit = time.Duration(n) * time.Second
	}
	var c *exec.Cmd
	var err error
	t := &talk{limit: limit}
	switch p.acct.Agent {
	case "claude":
		c, err = probeCmd(h, p.exe, "-p", "--input-format", "stream-json", "--output-format", "stream-json", "--verbose", "--safe-mode",
			"--strict-mcp-config", "--no-session-persistence", "--include-hook-events")
		t.say = "{\"type\":\"control_request\",\"request_id\":\"1\",\"request\":{\"subtype\":\"get_usage\",\"skip_behaviors\":true}}\n"
		t.is = func(l string) bool { return strings.Contains(l, "\"type\":\"control_response\"") }
	case "codex":
		c, err = probeCmd(h, p.exe, "app-server")
		t.say = "{\"id\":1,\"method\":\"initialize\",\"params\":{\"clientInfo\":{\"name\":\"simpleterm\",\"version\":\"" + version.Version + "\"}}}\n"
		t.after = "\"id\":1,"
		t.then = "{\"method\":\"initialized\"}\n{\"id\":2,\"method\":\"account/rateLimits/read\"}\n"
		// A response, never a notification that nests an object with that id.
		t.is = func(l string) bool {
			return (strings.Contains(l, "\"id\":2,") || strings.Contains(l, "\"id\":2}")) && !strings.Contains(l, "\"method\":")
		}
	case "agy":
		if c, err = probeCmd(h, p.exe, "usage", "--json"); err == nil {
			err = h.agyEnv(c)
		}
	}
	if err != nil {
		return r, usage.Failed
	}
	ended := t.run(c)
	h.TS = testInt("TS", time.Now().Unix())
	h.Now = h.TS
	line := t.answer[:min(len(t.answer), 262144)]
	switch {
	case p.acct.Agent == "agy":
		if !ended {
			return r, usage.Timeout
		}
		out, errOut := string(t.out.b), string(t.err.b)
		return usage.AgyAnswer(out, errOut, !strings.Contains(out, "\"SUCCESS\"") && keychainLocked(), h.TS)
	case t.hookRan():
		// The guard against recursion did not hold, or the ask ran as a turn.
		return r, usage.Spent
	case line == "" && !ended:
		return r, usage.Timeout
	case line == "":
		return r, usage.Failed
	case p.acct.Agent == "claude":
		return usage.ClaudeAnswer(line, h.TS)
	}
	return usage.CodexAnswer(line, h.TS)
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

// keychainShut is keychainLocked for this session, looked at once per 5 minutes
// (run/<session>.kc: shut or open): a heal that askReady then turns down (a stopped
// version, a refresh due) comes again at every model call.
func (h *Hook) keychainShut() bool {
	f := h.run(h.Sid + ".kc")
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
var keychainLocked = func() bool {
	// Tests say which (macOS reads a test's own HOME as a shut keychain).
	if v := sys.TestEnv("KEYCHAIN"); v != "" {
		return v == "locked"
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

// talk is one conversation with an agent's program: say on its input, then once a line has
// after, until a line is the answer. The input stays open until then, so the program cannot
// end for want of it.
type talk struct {
	say, after, then string
	is               func(string) bool
	limit            time.Duration
	out, err         capped
	answer           string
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
			if t.after != "" && strings.Contains(l, t.after) {
				t.after = ""
				_, _ = in.Write([]byte(t.then))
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
