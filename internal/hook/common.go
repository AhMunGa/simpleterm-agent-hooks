package hook

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/AhMunGa/simpleterm-agent-hooks/internal/jsonx"
	"github.com/AhMunGa/simpleterm-agent-hooks/internal/sys"
	"github.com/AhMunGa/simpleterm-agent-hooks/internal/tabid"
	"github.com/AhMunGa/simpleterm-agent-hooks/internal/version"
	"github.com/AhMunGa/simpleterm-agent-hooks/internal/wire"
)

const tailMax = 262144

// look is this run's look at other processes, opened once: the agent's origin and the tab
// read the same ancestors.
func (h *Hook) look() *tabid.Look {
	if h.procs == nil {
		h.procs = tabid.Open()
	}
	return h.procs
}

// tab is the tab of this event, looked up once a run.
func (h *Hook) tab() *tabid.Tab {
	if h.Tab == nil {
		t := h.look().Detect(tabid.Input{Agent: h.Agent, RawSID: h.RawSid, Script: h.App == "script", OC2: h.Agent == "opencode",
			Claims: h.OC.Claims, N: h.OC.N, Cl: h.OC.Cl, Pid: h.OC.Pid})
		h.Tab = &t
	}
	return h.Tab
}

// began is where this session began and what that says of its prompts (tabid.Look.Began), looked
// up once a run.
func (h *Hook) began() (string, tabid.Sign) {
	if !h.Began {
		h.Began = true
		h.BeganAt, h.BeganSign = h.look().Began(*h.tab())
		// The only screen of Codex's shared server is this session's as it takes a prompt; later that one
		// may have gone, and the only one be another's.
		if t := h.tab(); t.Daemon && !t.Tied && !h.starts() && h.Event != "UserPromptSubmit" {
			_, id := h.session()
			h.BeganAt = ""
			if w := strings.Fields(sys.Line(h.run(liveName(h.App, id, 0)), 1)); len(w) > 4 && w[4] != "-" {
				h.BeganAt = w[4]
			}
		}
	}
	return h.BeganAt, h.BeganSign
}

// inBackground: an OpenCode session in another tab of the TUI it is bound to
// (if/hook-tab-opencode#events).
func (h *Hook) inBackground() bool {
	return h.Agent == "opencode" && h.OC.Claims == "one" && h.OC.Bg
}

func verOK(v string) bool {
	for i := 0; i < len(v); i++ {
		c := v[i]
		if (c < '0' || c > '9') && (c < 'A' || c > 'Z') && (c < 'a' || c > 'z') && strings.IndexByte(".+_-", c) < 0 {
			return false
		}
	}
	return v != "" && len(v) <= 32
}

var (
	reCliVersion = regexp.MustCompile("\"cli_version\" *: *\"([^\"]*)\"")
	reDotted     = regexp.MustCompile("[0-9]+[.][0-9]+[0-9A-Za-z.+_-]*")
	reApproval   = regexp.MustCompile("\"approval_policy\":\"([A-Za-z0-9._-]*)\"")
	reSandbox    = regexp.MustCompile("\"sandbox_policy\":[{]\"type\":\"([A-Za-z0-9._-]*)\"")
)

// agentVersion fills AV and AVS: the agent's version and where it came from
// (if/hook-events-identification#identification).
func (h *Hook) agentVersion() {
	h.AV, h.AVS = "", ""
	switch h.Agent {
	case "claude":
		h.AVS = "transcript"
		h.AV = lastVersion(h.recTail(), false)
	case "codex":
		h.AVS = "rollout"
		if f := inputFile(h.TPath); f != "" {
			s, _ := sys.Head(f, 65536)
			if m := reCliVersion.FindStringSubmatch(s); m != nil {
				h.AV = m[1]
			}
		}
	case "copilot":
		h.AV, h.AVS = os.Getenv("COPILOT_CLI_BINARY_VERSION"), "env"
	case "opencode", "agy", "grok":
		h.AV, h.AVS = h.cachedVersion(h.Agent), "cache"
	}
	if !verOK(h.AV) {
		h.AV = ""
	}
}

// lastVersion is the top-level "version" of the last transcript line that has one,
// not one inside a tool result or message. cut: the first line is a partial one.
func lastVersion(s string, cut bool) string {
	ls := strings.Split(s, "\n")
	first := 0
	if cut {
		first = 1
	}
	for k := len(ls) - 1; k >= first; k-- {
		if !strings.Contains(ls[k], "\"version\"") {
			continue
		}
		if g := jsonx.Get(ls[k], "version"); len(g) > 0 && g[0].V != "" {
			return g[0].V
		}
	}
	return ""
}

// cachedVersion is the agent's version from run/ver.<agent>: its executable (links
// followed) and what its --version said. A background child runs
// it again when the executable moved or is newer than the cache.
func (h *Hook) cachedVersion(agent string) string {
	exe := sys.LookPath(agent)
	if exe == "" {
		return ""
	}
	if r, err := filepath.EvalSymlinks(exe); err == nil {
		exe = r
	}
	c := h.run("ver." + agent)
	v := ""
	if sys.Line(c, 1) == exe {
		v = sys.Line(c, 2)
		if !sys.Newer(exe, c) {
			return v
		}
	}
	h.measureVersion(agent, exe)
	return v
}

// measureVersion starts the child that measures an agent's version, one at a time.
func (h *Hook) measureVersion(agent, exe string) {
	if h.takeVersion(agent) {
		h.later(Job{Kind: "version", A: []string{agent, exe}})
	}
}

// takeVersion is true for the one run that measures an agent's version now (runVersion, which
// removes the mark). One left by a run that never ended holds a minute.
func (h *Hook) takeVersion(agent string) bool {
	return sys.Take(h.run("ver."+agent+".lock"), "", func(f string) bool {
		a, ok := sys.Age(f)
		return ok && a > time.Minute
	})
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

func modeOK(v string) bool {
	for i := 0; i < len(v); i++ {
		c := v[i]
		if (c < '0' || c > '9') && (c < 'A' || c > 'Z') && (c < 'a' || c > 'z') && strings.IndexByte("._:/-", c) < 0 {
			return false
		}
	}
	return v != "" && len(v) <= 48
}

// absEsc tells whether escaped path v is absolute.
func absEsc(v string) bool {
	return strings.HasPrefix(v, "/") ||
		(len(v) > 3 && (v[0]|0x20) >= 'a' && (v[0]|0x20) <= 'z' && v[1] == ':' && v[2] == '\\' && v[3] == '\\')
}

// configDir is the variable that moved the agent's own folder, and that folder.
func (h *Hook) configDir() (name, path string) {
	moved := func(v, def string) bool {
		p := os.Getenv(v)
		return p != "" && (def == "" || filepath.Clean(p) != filepath.Join(sys.Home(), def))
	}
	switch {
	case h.Agent == "claude" && moved("CLAUDE_CONFIG_DIR", ""):
		name = "CLAUDE_CONFIG_DIR"
	case h.Agent == "codex" && moved("CODEX_HOME", ".codex"):
		name = "CODEX_HOME"
	case h.Agent == "grok" && moved("GROK_HOME", ".grok"):
		name = "GROK_HOME"
	case h.Agent == "copilot" && moved("COPILOT_HOME", ""):
		name = "COPILOT_HOME"
	default:
		return "", ""
	}
	return name, os.Getenv(name)
}

// common fills AT with the common fields (if/event-v2#fields), once a run.
func (h *Hook) common() {
	if h.Common {
		return
	}
	h.Common = true
	a := at(h.AT, "pv", version.Version)
	h.agentVersion()
	if h.AV != "" {
		a = at(at(a, "av", h.AV), "avs", h.AVS)
	}
	sid := h.RawSid
	// An OpenCode subagent's request comes from its own (child) session.
	if wire.IsID(h.SubParSession) && wire.IsID(h.RawSid) {
		sid, h.SubID = h.SubParSession, h.RawSid
		if h.SubType == "" {
			h.SubType = "subagent"
		}
	}
	if wire.IsID(sid) {
		a = at(a, "sid", sid)
		h.Al.Sid = sid
	}
	if wire.IsID(h.Tid) {
		a = at(a, "tid", h.Tid)
	}
	if wire.IsID(h.SubID) {
		a = at(at(at(a, "sub.id", h.SubID), "sub.type", h.SubType), "sub.name", h.SubName)
		// parent: a sub-agent's sub-agent only (Copilot names the main session too).
		if wire.IsID(h.SubPar) && h.SubPar != sid {
			a = at(a, "sub.parent", h.SubPar)
		}
		a = at(a, "sub.bg", h.SubBg)
	}
	if absEsc(h.DirV) {
		a = at(a, "dir", h.DirV)
	}
	if v, p := h.configDir(); v != "" {
		a = at(at(a, "cfg.var", v), "cfg.path", jsonx.Text(p, 100000, 100000))
	}
	if h.Agent == "codex" {
		h.PMode = h.codexMode()
	}
	if modeOK(h.PMode) {
		a = at(a, "pm", h.PMode)
	}
	h.modelInfo()
	a = at(at(a, "mdl", h.Mdl), "eff", h.Eff)
	t := h.tab()
	a = at(at(at(at(a, "mux", t.Mux), "pane", t.Pane), "msess", t.MSess), "msock", t.MSock)
	if h.App != "script" {
		began, _ := h.began()
		a = at(a, "began", began)
	}
	if t.St != "" {
		a = at(at(at(a, "tab.st", t.St), "tab.tm", t.Tm), "tab.why", t.Why)
		// cl goes with n, empty or not (if/hook-tab-identity#tab-field).
		if t.N >= 0 {
			a = at(at(a, "tab.n", itoa(int64(t.N))), "tab.cl", strings.Join(t.Cl, ","))
		}
	}
	if h.inBackground() {
		a = at(a, "bg", "1")
		h.Al.Bg = true
	}
	h.AT = a
	// The session's alert line follows it before any level is read. A script's event (notify,
	// ask, the doctor's test) is of no agent session: no level applies to it
	// (if/session-alerts-hook#levels).
	if h.App != "script" {
		h.alertSync()
	}
}

// setWorkDir takes this process's working folder as the event's place: cwd, its last name, and
// the tunnels' dir (if/event-v2#common-fields), both at once. For the events of no agent input:
// simpleterm notify and ask, the doctor's test (if/event-v2#script).
func (h *Hook) setWorkDir() {
	wd, _ := os.Getwd()
	h.CwdF = jsonx.Text(filepath.Base(wd), 64, 256)
	h.DirV = jsonx.TextAll(wd)
}

func tms() string {
	if v := sys.TestEnv("TMS"); v != "" {
		return v
	}
	return itoa(time.Now().UnixMilli())
}

// prep makes the spec of an event: the common fields, the event's own (request kind,
// end of a turn, state, result) and its time.
func (h *Hook) prep(x []wire.Param) {
	h.common()
	h.X = x
	h.respec()
}

// facts are the values of the event, read once.
func (h *Hook) facts() []jsonx.Line {
	if h.Facts == nil && h.input != "" {
		h.Facts = jsonx.Facts(h.input)
	}
	return h.Facts
}

func (h *Hook) respec() {
	s := wire.MakeSpec(h.facts(), h.AT, h.X, []wire.Param{{K: "tms", V: tms()}})
	h.Spec = &s
}
