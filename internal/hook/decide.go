package hook

import (
	"context"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/AhMunGa/simpleterm-agent-hooks/internal/jsonx"
	"github.com/AhMunGa/simpleterm-agent-hooks/internal/links"
	"github.com/AhMunGa/simpleterm-agent-hooks/internal/sys"
	"github.com/AhMunGa/simpleterm-agent-hooks/internal/wire"
)

// The JSON escapes of ESC and BEL, for a terminal sequence inside JSON.
const (
	jEsc = "\\" + "u001b"
	jBel = "\\" + "u0007"
)

// print writes the hook's answer to the agent.
func (h *Hook) print(s string) { _, _ = os.Stdout.WriteString(s + "\n") }

// agyDefault: Antigravity gets an explicit answer from every run. PreToolUse:
// allow, which leaves the call to its permission policy; others {} (go on).
func (h *Hook) agyDefault() {
	if h.Agent != "agy" || !h.answer() {
		return
	}
	if h.Mode == "PreToolUse" {
		h.print("{\"decision\":\"allow\"}")
	} else {
		h.print("{}")
	}
}

// --- a link's decision --------------------------------------------------------------

// verdict is what a link's wait brought: allow, deny, invalid (the signature does not
// match) or none, and its extension: none, bad or ok with its plaintext. gone: a tunnel's
// connection ended (the app quit or its tab closed).
type verdict struct {
	r, x, p string
	gone    bool
}

var decisionKeys = []string{"status", "decision", "dmac", "dext.v", "dext.iv", "dext.ct", "dext.mac", "error"}

// pollPause waits d before the next poll; false when ctx ended first. A variable: tests do not
// wait.
var pollPause = func(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}

// The pauses before a poll again (pollBackoff): after no answer or a 5xx, and after the first
// 429; each further 429 in a row doubles it, up to pollBackoffMax.
const (
	pollAgain      = 2 * time.Second
	pollBackoffMax = 16 * time.Second
)

// poll long-polls one link for the decision on a request until the deadline. What
// /v1/decision answers (if/relay-http) and what the hook does:
//
//	200 pending              asks again (a second apart at least)
//	200 decided              the decision
//	400, 401, 403, 404,
//	405, 409, 410, 413       no decision comes there: the wait on this link ends (410 revoked
//	                         marks the link revoked)
//	429 rate-limited,
//	429 too-many-waiters     asks again 2 s later, then 4, 8 and 16 s while 429s go on
//	503 service-disabled     the wait on this link ends; the link gets nothing for relayPause
//	no answer                a tunnel's connection ended: the wait on it ends; a relay: again 2 s later
//	408, other 5xx           asks again 2 s later (a 408 comes from a proxy, never the relay)
//
// step is one long poll's seconds (pollWait), read by the caller before the poll goes beside it.
func (h *Hook) poll(ctx context.Context, l *links.Link, rid, nonce string, deadline time.Time, step int64) verdict {
	none := verdict{r: "none", x: "none"}
	pause := func(d time.Duration) bool {
		if left := time.Until(deadline); d > left {
			d = max(left, 0)
		}
		return pollPause(ctx, d)
	}
	limited := 0 // 429s in a row
	for ctx.Err() == nil {
		left := int64(time.Until(deadline) / time.Second)
		if !time.Now().Before(deadline) {
			break
		}
		w := max(1, min(step, left))
		began := time.Now()
		code, resp := l.Do(ctx, "GET", "/v1/decision?rid="+rid+"&wait="+itoa(w), "", time.Duration(w+10)*time.Second, 8192)
		if ctx.Err() != nil {
			break
		}
		if code != 429 {
			limited = 0
		}
		switch {
		case code == 200:
			g := jsonx.GetMap(resp, decisionKeys...)
			if g["status"] != "decided" {
				if d := time.Second - time.Since(began); d > 0 && !pause(d) {
					return none
				}
				continue
			}
			v := verdict{r: "invalid", x: "none"}
			if d := g["decision"]; (d == "allow" || d == "deny") && wire.DecisionOK(l.Mac, rid, d, nonce, g["dmac"]) {
				v.r = d
				if g["dext.v"]+g["dext.iv"]+g["dext.ct"]+g["dext.mac"] != "" {
					v.x = "bad"
					if p, ok := wire.OpenDext(l.Enc, l.Mac, g["dext.v"], g["dext.iv"], g["dext.ct"], g["dext.mac"]); ok {
						v.x, v.p = "ok", p
					}
				}
			}
			h.log("decision link="+l.Short(), "result="+v.r, "dext="+v.x)
			return v
		case code == 408:
			// A proxy's Request Timeout during a long poll: no answer, as a 5xx.
		case code == 429:
			// Too many polls of this link, or of the relay: ask again later, later each time.
			limited++
			d := min(pollAgain<<min(limited-1, 4), pollBackoffMax)
			h.log("decision link="+l.Short(), "http=429", "again-in="+strconv.FormatInt(d.Milliseconds()/1000, 10)+"s")
			if !pause(d) {
				return none
			}
			continue
		case code >= 400 && code < 500:
			h.log("decision link="+l.Short(), "http="+strconv.Itoa(code))
			if code == 410 && jsonx.GetMap(resp, "error")["error"] == "revoked" {
				_ = sys.Write(links.Revoked(h.runDir(), l.ID), "")
			}
			return none
		case code == 0:
			// The app's connection ended: nothing will answer there.
			if l.Tunnel {
				h.log("decision link="+l.Short(), "tunnel-gone")
				return verdict{r: "none", x: "none", gone: true}
			}
		case code == 503:
			// Relay pushes are off: no decision comes there, and a poll every 2 seconds until
			// the deadline would only be refused again.
			if !l.Tunnel && disabled(code, resp) {
				h.log("decision link="+l.Short(), "http=503 service-disabled")
				h.relayOff(l)
				return none
			}
		}
		if !pause(pollAgain) {
			break
		}
	}
	return none
}

// --- the agent and its terminal -------------------------------------------------------

func procs() sys.Procs {
	if d := sys.TestEnv("PROC"); d != "" {
		return sys.ProcFS{Dir: d}
	}
	return sys.Table()
}

// agentPid is the agent: the nearest ancestor that is not a shell (hooks run under
// sh -c, Codex's under $SHELL -lc), 0 when it cannot be read. shells are those between.
func agentPid() (agent int, shells []int) {
	t, pid := procs(), os.Getppid()
	for n := 0; n < 4 && pid > 1; n++ {
		p, ok := t.Get(pid)
		if !ok {
			return 0, shells
		}
		switch strings.ToLower(strings.TrimPrefix(sys.Base(p.Comm), "-")) {
		case "sh", "bash", "dash", "zsh", "ksh", "mksh", "ash", "fish", "busybox", "cmd", "powershell", "pwsh", "conhost":
			shells = append(shells, pid)
			pid = p.Ppid
		default:
			return pid, shells
		}
	}
	if pid > 1 {
		return pid, shells
	}
	return 0, shells
}

// resFile holds what the session did since: "<second> turn -" for a prompt or a turn's end,
// "<second> tool <fingerprint>" for a tool that ran, "<second> sub <id>" for a sub-agent's end.
func (h *Hook) resNotes() string {
	s, _ := sys.Read(h.run(h.Sid + ".res"))
	return s
}

// answeredLocally tells whether the agent moved on from a request (answered at the
// terminal). Notes already there when the wait began (base) do not count: the prompt
// that started this turn, or an earlier identical call, can carry the same second. The turn of
// the session goes on and ends beside what a sub-agent asks: that one's own end counts for it.
func (h *Hook) answeredLocally(base string, since int64, fp string) bool {
	done := false
	sys.Lines(strings.TrimPrefix(h.resNotes(), base), func(l string) {
		f := strings.Fields(l)
		if len(f) < 2 {
			return
		}
		t, ok := sys.Uint(f[0])
		switch {
		case !ok || t < since:
		case f[1] == "turn":
			done = done || h.AgentID == ""
		case len(f) > 2:
			done = done || (f[1] == "tool" && f[2] == fp) || (f[1] == "sub" && h.AgentID != "" && f[2] == h.AgentID)
		}
	})
	return done
}

// --- decisions in the agent's own format (if/event-decision#format) ---------------------

// A reason the user typed, wrapped as Claude Code reads a user's rejection: a bare
// reason is read as script output and ignored [measured].
const claudeDeny = "The user doesn't want to proceed with this tool use. The tool use was rejected (eg. if it was a file edit, the new_string was NOT written to the file). To tell you how to proceed, the user said:\\n"

// What an Antigravity Stop hook says to go on with an approved plan.
const agyPlanOK = "The user approved the plan in SimpleTerm. Implement it now."

// choice is a decision and what its extension added.
type choice struct {
	act                   string
	reason, mode, answers string
	orig                  int // the agent's own index of the chosen scope
}

// inTab: Claude Code passes terminal sequences on, and the session is in SimpleTerm. Not in
// Zellij: it sends an OSC 9 of any pane on (0.46.1, measured), as a notice the user reads, and
// the app would take it for the tab's own agent.
func (h *Hook) inTab() bool {
	return h.Agent == "claude" && os.Getenv("SIMPLETERM") == "1" && os.Getenv("ZELLIJ") == ""
}

func (h *Hook) stateJSON(st string) string {
	if !h.inTab() {
		return ""
	}
	return ",\"terminalSequence\":\"" + jEsc + "]9;simpleterm:state=" + st + jBel + "\""
}

// emit is the text that gives the agent a decision, "" when it has none for it.
func (h *Hook) emit(c choice) string {
	pr := func(decision string) string {
		return "{\"hookSpecificOutput\":{\"hookEventName\":\"PermissionRequest\",\"decision\":{" + decision + "}}" + h.stateJSON("running") + "}"
	}
	q := func(k, v string) string { return "\"" + k + "\":\"" + v + "\"" }
	const denied = "Denied from SimpleTerm"
	switch h.Agent + ":" + c.act {
	case "claude:allow", "codex:allow":
		return pr(q("behavior", "allow"))
	case "claude:deny", "codex:deny":
		return pr(q("behavior", "deny") + "," + q("message", denied))
	case "claude:allow_scope":
		if s := jsonx.RawSpan(h.input, "permission_suggestions."+strconv.Itoa(c.orig)); s != "" {
			return pr(q("behavior", "allow") + ",\"updatedPermissions\":[" + s + "]")
		}
	case "claude:deny_reason", "claude:plan_refine":
		return pr(q("behavior", "deny") + "," + q("message", claudeDeny+c.reason))
	case "claude:answer":
		if s := jsonx.RawSpan(h.input, "tool_input.questions"); s != "" && c.answers != "" {
			return pr(q("behavior", "allow") + ",\"updatedInput\":{\"questions\":" + s + ",\"answers\":" + c.answers + "}")
		}
	case "claude:plan_approve":
		if s := jsonx.RawSpan(h.input, "tool_input"); s != "" {
			if c.mode == "accept_edits" {
				s += ",\"updatedPermissions\":[{\"type\":\"setMode\",\"mode\":\"acceptEdits\",\"destination\":\"session\"}]"
			}
			return pr(q("behavior", "allow") + ",\"updatedInput\":" + s)
		}
	case "codex:deny_reason":
		return pr(q("behavior", "deny") + "," + q("message", c.reason))
	// Antigravity: auto_approve approves a call that would ask.
	case "agy:allow":
		return "{\"decision\":\"auto_approve\"}"
	case "agy:deny":
		return "{\"decision\":\"deny\"," + q("reason", denied) + "}"
	case "agy:deny_reason":
		return "{\"decision\":\"deny\"," + q("reason", c.reason) + "}"
	case "agy:plan_approve":
		return "{\"decision\":\"continue\"," + q("reason", agyPlanOK) + "}"
	// OpenCode: the plugin's bridge replies.
	case "opencode:allow", "opencode:deny":
		return "{" + q("decision", c.act) + "}"
	case "opencode:allow_scope":
		return "{\"decision\":\"allow\",\"scope\":\"always\"}"
	case "opencode:deny_reason":
		return "{\"decision\":\"deny\"," + q("message", c.reason) + "}"
	case "opencode:answer":
		if c.answers != "" {
			return "{\"decision\":\"answer\",\"answers\":" + c.answers + "}"
		}
	}
	return ""
}

// askFields are the names an agent's questions have in its event.
type askFields struct {
	path, q, label string
	free           bool // typed text is taken
	object         bool // {question: answer} (Claude Code), else a list per question
}

// answers puts an answer decision (ext: its extension) in the agent's form: a choice
// by its label, several as an array, typed text as it is, both joined with ", ". ""
// when it does not fit: every question must be answered,
// choices index the original list, typed text only where the question takes it.
func answers(facts, ext []jsonx.Line, f askFields, nq int) string {
	e, x := jsonx.Map(facts), jsonx.Map(ext)
	type one struct {
		q     int
		picks []string
		text  string
	}
	var got []one
	seen := map[int]bool{}
	for k := 0; k < 64; k++ {
		a := "answers." + strconv.Itoa(k)
		ql, ok := x[a+".q"]
		if !ok {
			break
		}
		qn, ok := sys.Uint(ql.V)
		if !ok || ql.T != 'r' || qn >= int64(nq) || seen[int(qn)] {
			return ""
		}
		o := one{q: int(qn)}
		seen[o.q] = true
		var labels []string
		for m := 0; m < 64; m++ {
			b := f.path + "." + strconv.Itoa(o.q) + ".options." + strconv.Itoa(m)
			l, ok := e[b+"."+f.label]
			if !ok {
				if l, ok = e[b]; !ok {
					break
				}
			}
			labels = append(labels, l.V)
		}
		for m := 0; m < 64; m++ {
			p, ok := x[a+".pick."+strconv.Itoa(m)]
			if !ok {
				break
			}
			v, ok := sys.Uint(p.V)
			if !ok || v >= int64(len(labels)) {
				return ""
			}
			o.picks = append(o.picks, labels[v])
		}
		if t := x[a+".text"]; t.T == 's' {
			o.text = t.V
		}
		if (o.text != "" && !f.free) || len(o.text) > 2400 || (len(o.picks) == 0 && o.text == "") {
			return ""
		}
		got = append(got, o)
	}
	if len(got) == 0 || len(got) != nq {
		return ""
	}
	list := func(v []string) string { return "[\"" + strings.Join(v, "\",\"") + "\"]" }
	parts := make([]string, nq)
	for k, o := range got {
		all := o.picks
		if o.text != "" {
			all = append(all[:len(all):len(all)], o.text)
		}
		if !f.object {
			parts[o.q] = list(all)
			continue
		}
		v := list(all)
		if o.text != "" || len(all) == 1 {
			v = "\"" + strings.Join(all, ", ") + "\""
		}
		parts[k] = "\"" + e[f.path+"."+strconv.Itoa(o.q)+"."+f.q].V + "\":" + v
	}
	if f.object {
		return "{" + strings.Join(parts, ",") + "}"
	}
	return "[" + strings.Join(parts, ",") + "]"
}

// openOthers lists the session's other requests that are open now: OpenCode's bridge
// keeps them in run/oc.<session>.pending.
func (h *Hook) openOthers(id string) (out []string) {
	s, _ := sys.Head(filepath.Join(h.runDir(), "oc."+h.Sid+".pending"), 16384)
	sys.Lines(s, func(l string) {
		if wire.IsID(l) && l != id {
			out = append(out, l)
		}
	})
	return out
}
