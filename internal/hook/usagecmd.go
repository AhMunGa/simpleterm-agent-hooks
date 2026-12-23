package hook

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/AhMunGa/simpleterm-agent-hooks/internal/jsonx"
	"github.com/AhMunGa/simpleterm-agent-hooks/internal/sys"
	"github.com/AhMunGa/simpleterm-agent-hooks/internal/usage"
	"github.com/AhMunGa/simpleterm-agent-hooks/internal/wire"
)

// The commands simpleterm-hook usage read, ask and vendor.

// FindAgent finds an agent's command in PATH, else where its installer puts it: a command
// over SSH often runs without the login shell's PATH.
func FindAgent(name string) string {
	if p := sys.LookPath(name); p != "" {
		return p
	}
	ext := ""
	if sys.Windows {
		ext = ".exe"
	}
	home := sys.Home()
	dirs := []string{
		filepath.Join(home, ".local", "bin"), filepath.Join(home, ".gemini", "antigravity-cli", "bin"), filepath.Join(home, ".grok", "bin"),
		filepath.Join(home, ".opencode", "bin"),
	}
	// (A test build looks in no folder of the whole host where its suite says so: the agents there are the
	// developer's. A released program never reads it.)
	if !sys.Testing || os.Getenv("SIMPLETERM_HOOK_TEST_ALONE") != "1" {
		dirs = append(dirs, "/opt/homebrew/bin", "/usr/local/bin", "/home/linuxbrew/.linuxbrew/bin")
	}
	for _, d := range dirs {
		if p := filepath.Join(d, name+ext); filepath.IsAbs(p) && sys.IsFile(p) {
			return p
		}
	}
	return ""
}

// UsageRead is usage read: the cache after the agents' own files were looked at. It asks no
// agent and no vendor, and it tells the hooks that SimpleTerm looks at this host's usage.
func UsageRead(agent string, asJSON bool) int {
	h := New("notify", "")
	if h == nil || sys.MkPrivate(h.StDir, h.runDir()) != nil {
		if asJSON {
			fmt.Println(usage.Answer([]usage.Row{}, []usage.Session{}))
			return 0
		}
		return 1
	}
	_ = sys.Write(h.run("usage.active"), itoa(time.Now().Unix())+"\n")
	rows := []usage.Row{}
	if h.usageOn() {
		rows = usage.CacheIn(h.StDir).Read(agent, h.Now)
	}
	if asJSON {
		open := []usage.Session{}
		if h.usageOn() {
			open = h.openSessions(agent)
		}
		fmt.Println(usage.Answer(rows, open))
		return 0
	}
	if len(rows) == 0 {
		fmt.Println("No usage known yet. It is learned when a turn of an agent ends.")
	}
	for _, r := range rows {
		printEntry(r.Agent, r.Entry, h.Now)
	}
	return 0
}

// openSessions are the sessions with an event in the last 24 hours that have not ended, the
// newest first, with what their agent's file says of them now (if/usage-cache#read): the
// context of Claude Code and Codex, the cost of Grok Build. The session records name the files.
func (h *Hook) openSessions(agent string) []usage.Session {
	type rec struct {
		agent, file string
		at          time.Time
	}
	var all []rec
	for app, n := range map[string]string{"claude-code": "claude", "codex": "codex", "grok-build": "grok"} {
		if agent != "all" && agent != n {
			continue
		}
		dir := filepath.Join(h.StDir, "sessions", app)
		es, _ := os.ReadDir(dir)
		for _, e := range es {
			b, ok := strings.CutSuffix(e.Name(), ".json")
			if !ok {
				continue
			}
			r := rec{agent: n, file: filepath.Join(dir, b)}
			for _, x := range [...]string{".json", ".beat"} {
				if st, err := sys.Stat(r.file + x); err == nil && st.ModTime().After(r.at) {
					r.at = st.ModTime()
				}
			}
			if !sys.IsFile(r.file+".ended") && time.Since(r.at) < 24*time.Hour {
				all = append(all, r)
			}
		}
	}
	sort.Slice(all, func(i, j int) bool { return all[i].at.After(all[j].at) })
	out := []usage.Session{}
	for _, r := range all[:min(len(all), 64)] {
		s, _ := sys.Head(r.file+".json", 4096)
		g := jsonx.GetMap(s, "sid", "tpath", "cfg.var", "cfg.path")
		if !wire.IsID(g["sid"]) {
			continue
		}
		a := usage.DefaultAccount(r.agent)
		if p := jsonx.Path(g["cfg.path"]); g["cfg.var"] != "" && filepath.IsAbs(p) && filepath.Clean(p) != a.Dir {
			a.Dir, a.Var = filepath.Clean(p), g["cfg.var"]
		}
		e := usage.NewSession(a, g["sid"])
		u := (*usageLine)(nil)
		switch f := inputFile(g["tpath"]); r.agent {
		case "claude":
			if n, model, ok := usage.Claude(f); ok {
				u = &usageLine{ctx: n, src: "transcript"}
				u.claudeWin(model, sys.Line(h.run(sidKey(g["sid"])+".win"), 1))
			}
		case "codex":
			if c, _, ok, _ := usage.Codex(f); ok {
				u = &usageLine{ctx: c.Used, win: c.Win, src: "rollout", baseline: 12000}
			}
		case "grok":
			e.Cost = []byte(strings.TrimPrefix(usage.GrokCost(a.Dir, g["sid"]), ",\"cost\":"))
		}
		if u != nil {
			e.Ctx = []byte(u.context())
		}
		if len(e.Ctx)+len(e.Cost) > 0 {
			out = append(out, e)
		}
	}
	return out
}

func printEntry(agent string, e usage.Entry, now int64) {
	head := agent
	if e.Plan != nil {
		head += " (" + *e.Plan + ")"
	}
	if e.Cfg != nil {
		head += " " + e.Cfg.Path
	}
	if e.At > 0 {
		head += ", " + ago(now-e.At) + " ago"
	}
	if e.Err != nil {
		head += ", last try: " + *e.Err
	}
	fmt.Println(head)
	for _, w := range e.Lims {
		reset := "not started"
		if w.Reset > 0 {
			reset = "resets in " + ago(w.Reset-now)
		}
		fmt.Printf("  %-28s %6s%%  %s\n", w.ID, w.Pct, reset)
	}
}

func ago(s int64) string {
	switch {
	case s < 60:
		return strconv.FormatInt(max(s, 0), 10) + " s"
	case s < 3600:
		return strconv.FormatInt(s/60, 10) + " min"
	case s < 172800:
		return strconv.FormatInt(s/3600, 10) + " h"
	}
	return strconv.FormatInt(s/86400, 10) + " days"
}

// tried is what usage ask and usage vendor print.
type tried struct {
	V       int          `json:"v"`
	Agent   string       `json:"agent"`
	CfgHash string       `json:"cfgHash"`
	Asked   bool         `json:"asked"`
	Err     *string      `json:"err"`
	Retry   int64        `json:"retry,omitempty"`
	Entry   *usage.Entry `json:"entry"`
}

func (h *Hook) tell(a usage.Account, t tried, asJSON bool) int {
	t.V, t.Agent, t.CfgHash = 1, a.Agent, a.Hash()
	if e, ok := usage.CacheIn(h.StDir).Load(a); ok {
		t.Entry = &e
	}
	if asJSON {
		fmt.Println(usage.JSON(t))
		return 0
	}
	if t.Entry != nil {
		printEntry(a.Agent, *t.Entry, h.Now)
	}
	if t.Err != nil {
		_, _ = fmt.Fprintln(os.Stderr, "simpleterm-hook: "+a.Agent+": "+*t.Err)
		return 1
	}
	return 0
}

// UsageAsk is usage ask: the same ask a turn's end starts, now, under the same stops and the
// same 5 minutes.
func UsageAsk(agent string, asJSON bool) int {
	h := New(agent, "")
	if h == nil || sys.MkPrivate(h.StDir, h.runDir()) != nil {
		return 1
	}
	t := tried{}
	p, why := askPlan{acct: usage.AccountOf(agent)}, "off"
	if h.usageOn() && h.confOn("usage_ask") {
		if exe := FindAgent(agent); exe == "" {
			why = "no_command"
		} else {
			p, why = h.askReady(agent, exe, func(exe string) {
				if h.takeVersion(agent) {
					h.runVersion(agent, exe)
				}
			})
		}
	}
	if why == "" {
		t.Asked = true
		_, why = h.runAsk(p)
	} else if why == "recent" {
		if at, ok := sys.Uint(sys.Line(p.slot, 1)); ok {
			t.Retry = max(at+300-h.Now, 1)
		}
	}
	if why != "" {
		t.Err = &why
	}
	h.trimLog()
	return h.tell(p.acct, t, asJSON)
}

// UsageVendor is usage vendor: the vendor's usage address with the login on this host, for
// what the cache does not have. Antigravity's login cannot be used from outside agy, so agy
// answers itself. Gates: a value younger than 5 minutes is not asked for again, nor is one
// within 5 minutes of the last try or the time the vendor said to wait, and a login the
// vendor refused is not sent again (run/vendor.<agent>.<hash>: "<not before> <refused|->").
func UsageVendor(agent string, asJSON bool) int {
	if agent == "agy" {
		return UsageAsk(agent, asJSON)
	}
	h := New(agent, "")
	if h == nil || sys.MkPrivate(h.StDir, h.runDir()) != nil {
		return 1
	}
	a, c := usage.AccountOf(agent), usage.CacheIn(h.StDir)
	t, why := tried{}, ""
	gate := h.run("vendor." + agent + "." + a.Hash())
	w := strings.Fields(sys.Line(gate, 1) + " 0 -")
	next, _ := sys.Uint(w[0])
	e, ok := c.Load(a)
	switch {
	case !h.usageOn():
		why = "off"
	case ok && e.Err == nil && h.Now-e.At < 300 && e.At-h.Now <= 60:
	case next > h.Now && next-h.Now <= 86400:
		why, t.Retry = "recent", next-h.Now
	default:
		t.Asked = true
		_ = sys.Write(gate, itoa(h.Now+300)+" "+w[1]+"\n")
		ans := usage.AskVendor(a, w[1])
		why, t.Retry = ans.Fail, ans.Retry
		// Nothing was sent without a login.
		t.Asked = why != usage.NoLogin && why != usage.Expired && why != usage.Locked
		refused := "-"
		if ans.Login != "" {
			refused = ans.Login
		}
		_ = sys.Write(gate, itoa(h.Now+max(300, ans.Retry))+" "+refused+"\n")
		res := why
		first(&res, "ok")
		h.log("usage-vendor", agent, res)
		if why == "" {
			if _, err := c.Answered(a, ans.Report, "vendor", time.Now().Unix(), ""); err != nil {
				h.log("usage-vendor", agent, "not-kept")
			}
		} else {
			// The cache has the words of if/usage-ask#run.
			_, _ = c.Failed(a, map[string]string{usage.Locked: usage.Locked, usage.NoLogin: usage.Auth, usage.Expired: usage.Auth,
				"http_401": usage.Auth, "http_403": usage.Auth}[why])
		}
	}
	if why != "" {
		t.Err = &why
	}
	h.trimLog()
	return h.tell(a, t, asJSON)
}
