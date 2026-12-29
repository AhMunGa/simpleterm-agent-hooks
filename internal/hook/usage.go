package hook

import (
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
	compact  string // where the agent compacts by itself: tokens, "false": it does not, "": not known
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
	if u.compact != "" {
		js += ",\"compact\":" + u.compact
	}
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

// usageReport reports context, limits and cost when they changed: an OSC 9 for the terminal
// (Claude Code in SimpleTerm, UsageSeq; context and windows only) and a usage event for the
// tunnels. The relay gets none: every push is an alert. At a turn's end it may also ask the
// agent (usageAsk). It tells whether an event goes to a tunnel.
func (h *Hook) usageReport() bool {
	h.UsageSeq = ""
	if h.Worker || !h.usageOn() {
		return false
	}
	u, cost := h.agent().used(h)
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
	c.prep(noClaim, nil)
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
