package usage

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/AhMunGa/simpleterm-agent-hooks/internal/sys"
	"github.com/AhMunGa/simpleterm-agent-hooks/internal/wire"
)

// Account is an agent's account on this host, named by the agent's config folder.
type Account struct {
	Agent string
	Dir   string
	Var   string // the variable that names the folder, "" for the default one
}

var folders = map[string]struct{ env, dir string }{
	"claude":  {"CLAUDE_CONFIG_DIR", ".claude"},
	"codex":   {"CODEX_HOME", ".codex"},
	"copilot": {"COPILOT_HOME", ".copilot"},
	"grok":    {"GROK_HOME", ".grok"},
	"agy":     {"", ".gemini/antigravity-cli"},
}

// Agents are the agents that have an account of their own.
var Agents = []string{"claude", "codex", "agy", "copilot", "grok"}

// DefaultAccount is the account of the agent's default folder.
func DefaultAccount(agent string) Account {
	return Account{Agent: agent, Dir: filepath.Join(sys.Home(), filepath.FromSlash(folders[agent].dir))}
}

// AccountOf is the account this process's environment names.
func AccountOf(agent string) Account {
	f, a := folders[agent], DefaultAccount(agent)
	if f.env == "" {
		return a
	}
	if v := os.Getenv(f.env); v != "" {
		if v, err := filepath.Abs(v); err == nil && v != a.Dir {
			a.Dir, a.Var = v, f.env
		}
	}
	return a
}

// Hash is the account's name in file names (if/usage-cache#files).
func (a Account) Hash() string { return wire.Key(a.Dir) }

type cfg struct {
	Var  string `json:"var"`
	Path string `json:"path"`
}

type item struct {
	ID    string      `json:"id"`
	Pct   json.Number `json:"pct"`
	Min   int64       `json:"win_min"`
	Reset int64       `json:"resets_at,omitempty"`
	Src   string      `json:"src,omitempty"`
	At    int64       `json:"at,omitempty"`
}

// Entry is one file of the cache (if/usage-cache#entry). An item has a source and a time of
// its own where they differ from the entry's.
type Entry struct {
	V            int     `json:"v"`
	At           int64   `json:"at"`
	Src          string  `json:"src,omitempty"`
	Lims         []item  `json:"lims"`
	Plan         *string `json:"plan"`
	Err          *string `json:"err"`
	AgentVersion string  `json:"agentVersion,omitempty"`
	Cfg          *cfg    `json:"cfg,omitempty"`
}

// Cache is ~/.simpleterm/run/usage-cache.
type Cache struct{ Dir string }

// CacheIn is the cache below ~/.simpleterm.
func CacheIn(stDir string) Cache { return Cache{filepath.Join(stDir, "run", "usage-cache")} }

func (c Cache) file(a Account) string { return filepath.Join(c.Dir, a.Agent+"."+a.Hash()+".json") }

func load(file string) (e Entry, ok bool) {
	s, err := sys.Head(file, 65537)
	if err != nil || len(s) > 65536 || json.Unmarshal([]byte(s), &e) != nil || e.V != 1 {
		return Entry{}, false
	}
	return e, true
}

// Load is the account's entry.
func (c Cache) Load(a Account) (Entry, bool) { return load(c.file(a)) }

func marshal(v any) string {
	var b bytes.Buffer
	e := json.NewEncoder(&b)
	e.SetEscapeHTML(false)
	_ = e.Encode(v)
	return strings.TrimSuffix(b.String(), "\n")
}

// lockWait is how long a writer waits for the others of the same entry; each has it for
// milliseconds.
var lockWait = 2 * time.Second

// change edits the account's entry under a lock and replaces the file in one step when something
// changed. A writer that does not get the lock leaves its value out (sys.ErrBusy): written
// without it, it could take away a newer one, and usage is read again within minutes.
func (c Cache) change(a Account, fn func(*Entry)) (Entry, error) {
	if err := sys.MkPrivate(c.Dir); err != nil {
		return Entry{}, err
	}
	f := c.file(a)
	unlock, err := sys.Lock(f+".lk", lockWait)
	if err != nil {
		return Entry{}, err
	}
	defer unlock()
	e, ok := load(f)
	was := ""
	if ok {
		was = marshal(e)
	}
	e.V, e.Cfg = 1, nil
	if a.Var != "" {
		e.Cfg = &cfg{a.Var, a.Dir}
	}
	fn(&e)
	if e.Lims == nil {
		e.Lims = []item{}
	}
	now := marshal(e)
	if now == was {
		return e, nil
	}
	// Not flushed to the disk (Put): a cache, and the others wait meanwhile.
	return e, sys.Write(f, now+"\n")
}

func (e *Entry) windows() (out []Window) {
	for _, i := range e.Lims {
		w := Window{ID: i.ID, Pct: i.Pct.String(), Min: i.Min, Reset: i.Reset, Src: i.Src, At: i.At}
		if w.At == 0 {
			w.At = e.At
		}
		if w.Src == "" {
			w.Src = e.Src
		}
		out = append(out, w)
	}
	return out
}

func (e *Entry) set(ws []Window, at int64, src string) {
	for _, w := range ws {
		if w.At > at {
			at, src = w.At, w.Src
		}
	}
	e.At, e.Src, e.Lims = at, src, []item{}
	for _, w := range ws {
		if !reID.MatchString(w.ID) || !pctOK(w.Pct) || w.Min <= 0 || len(e.Lims) >= maxItems {
			continue
		}
		i := item{ID: w.ID, Pct: json.Number(w.Pct), Min: w.Min, Reset: w.Reset}
		if w.At != at && w.At > 0 {
			i.At = w.At
		}
		if w.Src != src {
			i.Src = w.Src
		}
		e.Lims = append(e.Lims, i)
	}
}

func text(v string) *string {
	if v == "" {
		return nil
	}
	return &v
}

// Answered keeps a whole answer of the agent or the vendor: it stands for all windows.
func (c Cache) Answered(a Account, r Report, src string, at int64, version string) (Entry, error) {
	return c.change(a, func(e *Entry) {
		e.set(r.Windows, at, src)
		if r.Plan != "" || src == "ask" {
			e.Plan = text(r.Plan)
		}
		e.Err = nil
		if version != "" && version != "unknown" {
			e.AgentVersion = version
		}
	})
}

// Failed keeps how a try failed; the values and their time stay. Without values there is no
// entry to keep it in (an entry's time is that of its values).
func (c Cache) Failed(a Account, fail string) (Entry, error) {
	if fail == "" {
		fail = "failed"
	}
	if _, ok := c.Load(a); !ok {
		return Entry{}, nil
	}
	return c.change(a, func(e *Entry) { e.Err = &fail })
}

// Seen brings in what an agent's own file says: per window the newer value counts.
func (c Cache) Seen(a Account, r Report) {
	n := 0
	for _, w := range r.Windows {
		if w.At > 0 {
			r.Windows[n] = w
			n++
		}
	}
	if r.Windows = r.Windows[:n]; n == 0 {
		return
	}
	_, _ = c.change(a, func(e *Entry) {
		have := Report{Windows: e.windows()}
		have.Merge(r)
		newer := r.Windows[0].At > e.At
		e.set(have.Windows, e.At, e.Src)
		if r.Plan != "" && (newer || e.Plan == nil) {
			e.Plan = text(r.Plan)
		}
	})
}

// live tells whether a window still says something at now: it has not started, or its reset
// is still to come.
func (i item) live(now int64) bool { return i.Reset == 0 || i.Reset > now }

// Stale tells whether an ask would mend what the account's entry shows (if/usage-ask#heal):
// there is none, a session that could not open the login keychain left login_locked, or every
// window it has is past its reset. An entry without windows (an answer that had none) is not.
func (c Cache) Stale(a Account, now int64) bool {
	e, ok := c.Load(a)
	if !ok || (e.Err != nil && *e.Err == Locked) {
		return true
	}
	for _, i := range e.Lims {
		if i.live(now) {
			return false
		}
	}
	return len(e.Lims) > 0
}

// Full is when the account's used up limits end, the last of them, as its own files and the last answer
// say: 0 where none is known to be used up. One of a single model or feature counts where no other is: which model
// the turn had is not asked.
func (c Cache) Full(a Account, now int64) (at int64) {
	if _, ok := folders[a.Agent]; !ok {
		return 0
	}
	c.Seen(a, a.files(now))
	e, _ := c.Load(a)
	var one int64
	for _, i := range e.Lims {
		if p, err := i.Pct.Float64(); err != nil || p < 100 || i.Reset <= now {
			continue
		}
		if strings.HasPrefix(i.ID, "seven_day.") || (a.Agent == "codex" && !strings.HasPrefix(i.ID, "codex.")) {
			one = max(one, i.Reset)
		} else {
			at = max(at, i.Reset)
		}
	}
	if at == 0 {
		return one
	}
	return at
}

// --- usage read -----------------------------------------------------------------------------------

// Row is an entry with its account's name, as usage read prints it.
type Row struct {
	Agent   string `json:"agent"`
	CfgHash string `json:"cfgHash"`
	Entry
}

const maxAnswer = 4096

// Read brings the cache up to date with the agents' own files and lists it, the newest
// entries first. No agent and no vendor is asked.
func (c Cache) Read(agent string, now int64) []Row {
	here := map[string]Account{}
	add := func(a Account) { here[a.Agent+"."+a.Hash()] = a }
	for _, n := range Agents {
		add(AccountOf(n))
		add(DefaultAccount(n))
	}
	names := func() (out []string) {
		es, _ := os.ReadDir(c.Dir)
		for _, f := range es {
			n, ok := strings.CutSuffix(f.Name(), ".json")
			a, h, two := strings.Cut(n, ".")
			if _, known := folders[a]; ok && two && known && wire.IsHex(h, 16) && len(out) < 64 {
				out = append(out, n)
			}
		}
		return out
	}
	for _, n := range names() {
		if e, ok := load(filepath.Join(c.Dir, n+".json")); ok && e.Cfg != nil {
			a, _, _ := strings.Cut(n, ".")
			if x := (Account{a, e.Cfg.Path, e.Cfg.Var}); filepath.IsAbs(x.Dir) && a+"."+x.Hash() == n {
				add(x)
			}
		}
	}
	for _, a := range here {
		if agent == "all" || agent == a.Agent {
			c.Seen(a, a.files(now))
		}
	}
	rows := []Row{}
	for _, n := range names() {
		a, h, _ := strings.Cut(n, ".")
		if e, ok := load(filepath.Join(c.Dir, n+".json")); ok && (agent == "all" || agent == a) {
			// A window whose reset has passed says nothing any more.
			live := []item{}
			for _, i := range e.Lims {
				if i.live(now) {
					live = append(live, i)
				}
			}
			e.Lims = live
			rows = append(rows, Row{a, h, e})
		}
	}
	sort.SliceStable(rows, func(i, j int) bool { return rows[i].At > rows[j].At })
	return rows[:min(len(rows), 32)]
}

// files is what the agent's own files in the account's folder say by now.
func (a Account) files(now int64) (r Report) {
	switch a.Agent {
	case "codex":
		for _, f := range newestFiles(days(filepath.Join(a.Dir, "sessions")), ".jsonl", 4) {
			_, o, _, ok := Codex(f)
			if ok && len(o.Windows) > 0 && (len(r.Windows) == 0 || o.Windows[0].At > r.Windows[0].At) {
				r = o
			}
		}
	case "copilot":
		var dirs []string
		es, _ := os.ReadDir(filepath.Join(a.Dir, "session-state"))
		for _, e := range es {
			dirs = append(dirs, filepath.Join(a.Dir, "session-state", e.Name()))
		}
		for _, f := range newestFiles(dirs, "events.jsonl", 2) {
			r.Merge(CopilotEvents(f))
		}
		r.Merge(a.CopilotCache())
	}
	return r
}

// days are the last two day folders below sessions/<year>/<month>/<day>.
func days(root string) (out []string) {
	down := func(d string) (ns []string) {
		es, _ := os.ReadDir(d)
		for k := len(es) - 1; k >= 0; k-- {
			if _, err := strconv.Atoi(es[k].Name()); err == nil {
				ns = append(ns, filepath.Join(d, es[k].Name()))
			}
		}
		return ns
	}
	for _, y := range down(root) {
		for _, m := range down(y) {
			for _, d := range down(m) {
				if out = append(out, d); len(out) == 2 {
					return out
				}
			}
		}
	}
	return out
}

func newestFiles(dirs []string, suffix string, n int) (out []string) {
	type f struct {
		p string
		t time.Time
	}
	var all []f
	for _, d := range dirs {
		es, _ := os.ReadDir(d)
		for _, e := range es {
			if i, err := e.Info(); err == nil && i.Mode().IsRegular() && strings.HasSuffix(e.Name(), suffix) {
				all = append(all, f{filepath.Join(d, e.Name()), i.ModTime()})
			}
		}
	}
	sort.Slice(all, func(i, j int) bool { return all[i].t.After(all[j].t) })
	for _, x := range all[:min(len(all), n)] {
		out = append(out, x.p)
	}
	return out
}

// Session is the context or the cost of one session, as usage read prints it.
type Session struct {
	Agent string          `json:"agent"`
	Sid   string          `json:"sid"`
	Ctx   json.RawMessage `json:"ctx,omitempty"`
	Cost  json.RawMessage `json:"cost,omitempty"`
	Cfg   *cfg            `json:"cfg,omitempty"`
}

// NewSession is a session of the account.
func NewSession(a Account, sid string) Session {
	s := Session{Agent: a.Agent, Sid: sid}
	if a.Var != "" {
		s.Cfg = &cfg{a.Var, a.Dir}
	}
	return s
}

// Answer is the one JSON object usage read --json prints, under 4 KB: first the oldest
// sessions are left out when it would be longer, then the oldest accounts.
func Answer(rows []Row, open []Session) string {
	for {
		s := marshal(struct {
			V        int       `json:"v"`
			Accounts []Row     `json:"accounts"`
			Sessions []Session `json:"sessions"`
		}{1, rows, open})
		switch {
		case len(s) < maxAnswer || len(rows)+len(open) <= 1:
			return s
		case len(open) > 0:
			open = open[:len(open)-1]
		default:
			rows = rows[:len(rows)-1]
		}
	}
}

// JSON is v as one line.
func JSON(v any) string { return marshal(v) }
