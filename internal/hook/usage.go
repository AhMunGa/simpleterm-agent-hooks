package hook

import (
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/AhMunGa/simpleterm-agent-hooks/internal/links"
	"github.com/AhMunGa/simpleterm-agent-hooks/internal/sys"
	"github.com/AhMunGa/simpleterm-agent-hooks/internal/usage"
	"github.com/AhMunGa/simpleterm-agent-hooks/internal/wire"
)

// usageLine is a report before it is written: the context, the windows and the plan.
type usageLine struct {
	ctx, win int64
	src      string // "" without a context
	est      bool
	baseline int64
	usage.Report
}

// context is the ctx object of if/usage-report#fields.
func (u *usageLine) context() string {
	js := "{\"used\":" + itoa(u.ctx)
	if u.win > 0 {
		js += ",\"win\":" + itoa(u.win)
	}
	if u.baseline > 0 {
		js += ",\"baseline\":" + itoa(u.baseline)
	}
	js += ",\"src\":\"" + u.src + "\""
	if u.est {
		js += ",\"est\":true"
	}
	return js + "}"
}

// text is the body of the OSC 9 line (v1; "" without a context) and the v1 fields of the
// usage event, with each window's src and at (if/usage-report#v2-fields).
func (u *usageLine) text(app string) (osc, js string) {
	hc := u.src != ""
	if hc {
		osc = "simpleterm:usage v=1 agent=" + app + " ctx=" + itoa(u.ctx)
		if u.win > 0 {
			osc += " win=" + itoa(u.win)
		}
		osc += " src=" + u.src
		if u.est {
			osc += " est=1"
		}
		js = ",\"ctx\":" + u.context()
	}
	var la []string
	for _, w := range u.Windows {
		e := "{\"id\":\"" + w.ID + "\",\"pct\":" + w.Pct + ",\"win_min\":" + itoa(w.Min)
		if w.Reset > 0 {
			e += ",\"resets_at\":" + itoa(w.Reset)
			if hc {
				osc += " lim=" + w.ID + ":" + w.Pct + ":" + itoa(w.Min) + ":" + itoa(w.Reset)
			}
		}
		e += ",\"src\":\"" + w.Src + "\""
		if w.At > 0 {
			e += ",\"at\":" + itoa(w.At)
		}
		la = append(la, e+"}")
	}
	if u.Reached {
		if hc {
			osc += " lim=reached"
		}
		la = append(la, "{\"id\":\"reached\"}")
	}
	// (As in v1, a report with a context always names its windows, [] too.)
	if hc || len(la) > 0 {
		js += ",\"lims\":[" + strings.Join(la, ",") + "]"
	}
	if u.Plan != "" {
		js += ",\"plan\":\"" + u.Plan + "\""
	}
	return osc, js
}

// claudeWindowSize is the context window of a Claude model: what Claude Code would use, from
// the environment it passed on, or a guess from the model's name (est).
func claudeWindowSize(model string) (win int64, est bool) {
	if n, ok := sys.Uint(strings.TrimLeft(os.Getenv("CLAUDE_CODE_MAX_CONTEXT_TOKENS"), "0")); ok && n >= 1000 {
		return n, false
	}
	switch os.Getenv("CLAUDE_CODE_DISABLE_1M_CONTEXT") {
	case "1", "true", "TRUE", "True":
		return 200000, false
	}
	m := strings.ToLower(model)
	if strings.Contains(m, "[1m]") {
		return 1000000, false
	}
	if strings.Contains(m, "claude-fable-") {
		return 1000000, true
	}
	// The first versions with a 1M window: the family's major and minor.
	for _, f := range [...]struct {
		name         string
		major, minor int
	}{{"claude-sonnet-", 5, 0}, {"claude-opus-", 4, 7}, {"claude-haiku-", 5, 5}} {
		k := strings.Index(m, f.name)
		if k < 0 {
			continue
		}
		part := strings.SplitN(m[k+len(f.name):], "-", 3)
		major, err := strconv.Atoi(strings.TrimRight(part[0], "[]@:."))
		minor := 0
		if len(part) > 1 && len(part[1]) < 3 {
			minor, _ = strconv.Atoi(part[1])
		}
		if err == nil && major < 100 && (major > f.major || (major == f.major && minor >= f.minor)) {
			return 1000000, true
		}
	}
	return 200000, true
}

// claudeWin sets the window of a Claude Code session. was is the session's window as last
// known, "<window|-> <est 0|1>" (run/<sid>.win): transcripts drop the [1m] of a 1M session
// (only SessionStart names it), so a guess from them alone would flip between 1M and 200K.
// sure: more than the model's name speaks for it.
func (u *usageLine) claudeWin(model, was string) (sure bool) {
	u.win, u.est = claudeWindowSize(model)
	w := strings.Fields(was + " - 1")
	known, sure := sys.Uint(w[0])
	if u.est && sure {
		u.win, u.est = known, w[1] != "0"
	}
	// A guess below the context in use is wrong: the window is 1M.
	if u.est && u.ctx > u.win {
		u.win, sure = 1000000, true
	}
	return sure
}

func (h *Hook) claudeUsage() *usageLine {
	in := &h.In
	u := &usageLine{src: "transcript"}
	model := in.Model
	if n, ok := sys.Uint(in.CtxTok); ok && n > 0 {
		// SessionStart (resume, fork) and PostModelSwitch say it themselves.
		u.ctx, u.src = n, "hook"
	} else if n, m, ok := usage.Claude(inputFile(h.TPath)); ok {
		u.ctx = n
		first(&model, m)
	} else {
		return nil
	}
	u.Reached = h.Event == "StopFailure" && in.Err == "rate_limit"
	f := h.run(h.Sid + ".win")
	line := sys.Line(f, 1)
	was := line
	// They name the model in use: what was known before no longer holds.
	if h.Event == "SessionStart" || h.Event == "PostModelSwitch" {
		was = ""
	}
	ok := u.claudeWin(model, was)
	now := "- 1"
	if !u.est {
		now = itoa(u.win) + " 0"
	} else if ok {
		now = itoa(u.win) + " 1"
	}
	if now != line {
		_ = sys.Write(f, now+"\n")
	}
	return u
}

// usageCompute is the session's context and the limits its agent's files name, and the cost
// of a Grok session.
func (h *Hook) usageCompute() (u *usageLine, cost string) {
	switch h.Agent {
	case "claude":
		return h.claudeUsage(), ""
	case "codex":
		c, r, ok, lims := usage.Codex(inputFile(h.TPath))
		if lims {
			usage.CacheIn(h.StDir).Seen(usage.AccountOf("codex"), r)
		}
		if ok {
			return &usageLine{ctx: c.Used, win: c.Win, src: "rollout", baseline: 12000, Report: r}, ""
		}
	case "copilot":
		a := usage.AccountOf("copilot")
		r := usage.CopilotEvents(inputFile(h.TPath))
		r.Merge(a.CopilotCache())
		if len(r.Windows) > 0 {
			usage.CacheIn(h.StDir).Seen(a, usage.Report{Windows: append([]usage.Window{}, r.Windows...)})
			return &usageLine{Report: r}, ""
		}
	case "grok":
		if wire.IsID(h.RawSid) {
			return nil, usage.GrokCost(usage.AccountOf("grok").Dir, h.RawSid)
		}
	}
	return nil, ""
}

// usageReport reports context, limits and cost when they changed: an OSC 9 for the terminal
// (Claude Code in SimpleTerm, UsageSeq; context and windows only) and a usage event for the
// tunnels. The relay gets none: every push is an alert. At a turn's end it may also ask the
// agent (usageAsk). It tells whether an event goes to a tunnel.
func (h *Hook) usageReport() bool {
	h.UsageSeq = ""
	if !h.usageOn() {
		return false
	}
	u, cost := h.usageCompute()
	osc, js := "", ""
	if u != nil {
		osc, js = u.text(h.App)
	}
	h.usageAsk()
	if js+cost == "" {
		return false
	}
	f, key := h.run(h.Sid+".usage"), osc+js+cost
	if sys.Line(f, 1) == key {
		return false
	}
	// Recorded as sent only once SimpleTerm has it: on Claude Code's terminal, or when a
	// tunnel took the event. Otherwise it goes again next time, though unchanged, in case the
	// app connects meanwhile.
	if osc != "" {
		h.UsageSeq = jEsc + "]9;" + osc + jBel
		if h.inTab() {
			_ = sys.Write(f, key+"\n")
		}
	}
	h.usageSend(js, cost, f, key)
	return h.hasTunnel()
}

func usageRid() string {
	if r := sys.TestEnv("URID"); r != "" {
		return r
	}
	return wire.RandHex(8)
}

// usageSend queues the usage event for the tunnels, with the common fields; with no report it
// tells their model alone (mdl, eff).
func (h *Hook) usageSend(v1, v2, file, text string) {
	if !h.hasTunnel() {
		return
	}
	c := h.fork()
	c.UsageV1, c.UsageV2, c.NoMsg = v1, v2, true
	c.prep(nil)
	c.send("usage", usageRid(), "tunnel", file, text)
	h.adopt(c)
}

// tunnelLive tells whether the app is connected: a tunnel whose last event got HTTP 200
// within 10 minutes. A file left behind by a closed connection does not count.
func (h *Hook) tunnelLive() bool {
	now := time.Now().Unix()
	for _, file := range h.Links {
		l, _ := links.Load(file, h.runDir())
		if l == nil || !l.Tunnel {
			continue
		}
		w := strings.Fields(sys.Line(links.LastFile(h.runDir(), l.ID), 1) + " - -")
		if t, ok := sys.Uint(w[0]); ok && w[1] == "200" && now-t <= 600 && t-now <= 60 {
			return true
		}
	}
	return false
}

// usageActive tells whether SimpleTerm looked at this host's usage within 24 hours
// (if/usage-cache#active).
func (h *Hook) usageActive() bool {
	a, ok := sys.Age(h.run("usage.active"))
	return ok && a < 24*time.Hour && a > -time.Minute
}
