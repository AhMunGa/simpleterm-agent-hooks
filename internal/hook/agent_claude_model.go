package hook

import (
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/AhMunGa/simpleterm-agent-hooks/internal/jsonx"
	"github.com/AhMunGa/simpleterm-agent-hooks/internal/sys"
	"github.com/AhMunGa/simpleterm-agent-hooks/internal/usage"
	"github.com/AhMunGa/simpleterm-agent-hooks/internal/wire"
)

// claudeRecord is the end of the transcript, parted where this process began.
func (h *Hook) claudeRecord() (before, since string) {
	s := h.recTail()
	if h.Ev == evStart && h.Src != "compact" {
		return s, ""
	}
	from, ok := sys.Uint(sys.Line(h.run(h.Sid+".mdl"), 3))
	// The tail ends with the file: what is longer than the part since then came before.
	if n := sys.Size(inputFile(h.TPath)) - from; ok && n >= 0 && n < int64(len(s)) {
		k := len(s) - int(n)
		return s[:k], s[k:]
	}
	return "", s
}

// A Claude Code session's <session>.mdl: line 1 the model it started on or was switched to, 2 its
// effort, 3 how long the transcript was when this process began. An /effort ends with its
// process, a resumed session starts on its model's own again [measured 2.1.354], so what the
// transcript says of the effort counts from there.
func (h *Hook) keepModel(m, e string) {
	f := h.run(h.Sid + ".mdl")
	from := sys.Line(f, 3)
	switch {
	case h.Ev == evStart && h.Src != "compact":
		from = itoa(max(sys.Size(inputFile(h.TPath)), 0))
	case h.Ev != evSwitch || m == "":
		return
	}
	_ = sys.Write(f, m+"\n"+e+"\n"+from+"\n")
}

// toldModel is the model the session was last told to run: its own mark, or, as it starts after a
// /clear, that of the session before. Claude Code goes on there in the same process with the same
// model and effort under a new id, and its SessionStart names none [measured 2.1.354].
func (h *Hook) toldModel() (model, eff string) {
	f := h.run(h.Sid + ".mdl")
	if h.Ev == evStart && h.Src == "clear" {
		// Named by the folder and taken within two minutes, as bgHandOut's.
		f = h.run("mdl." + wire.Key(h.Cwd))
		defer sys.Remove(f)
		if a, ok := sys.Age(f); !ok || a > 2*time.Minute {
			return "", ""
		}
	}
	if model = sys.Line(f, 1); !mdlOK(model) {
		return "", ""
	}
	return model, effOf(sys.Line(f, 2))
}

func (h *Hook) modelHandOut() {
	if h.Reason != "clear" {
		return
	}
	if h.modelInfo(); h.Mdl != "" {
		_ = sys.Write(h.run("mdl."+wire.Key(h.Cwd)), h.Mdl+"\n"+h.Eff+"\n")
	}
}

// claudeKey is a Claude model as its ids and its names have in common, [1m] and (1M context)
// aside: opus-5-6 of claude-opus-5-6 and of Opus 5.6. Transcripts drop the [1m], and the answer
// to a /model gives the name.
func claudeKey(v string) string {
	v, _, _ = strings.Cut(v, "[")
	v, _, _ = strings.Cut(v, " (")
	return strings.TrimPrefix(strings.NewReplacer(" ", "-", ".", "-").Replace(strings.ToLower(v)), "claude-")
}

// sameModel tells whether two Claude models, as ids or names, are the same.
func sameModel(a, b string) bool { return a != "" && claudeKey(a) == claudeKey(b) }

// claudeMain tells whether an api-request's querySource is the session's own thread:
// repl_main_thread (with ":…" after it on 2.1.353), sdk for claude -p.
func claudeMain(q string) bool {
	return q == "sdk" || q == "repl_main_thread" || strings.HasPrefix(q, "repl_main_thread:")
}

// What Claude Code answers a /model and an /effort in the transcript, colors and backquotes aside.
var (
	reANSI       = regexp.MustCompile("\x1b\\[[0-9;]*m")
	reSetModel   = regexp.MustCompile("^<local-command-stdout>(?:Set model to|Kept model as) (?:`([^`<\n]+)`|([^`<\n]+?)(?: and saved as your default[^<\n]*| for this session[^<\n]*)?(?:</local-command-stdout>|\n|$))")
	reSetEffort  = regexp.MustCompile("^<local-command-stdout>Set effort level to ([A-Za-z]+)\\b")
	reAutoEffort = regexp.MustCompile("^<local-command-stdout>(?:Effort (?:level )?set to auto|Cleared effort)\\b")
)

// claudeModel is the session's model and effort by the last word of transcript tail s on them: a
// request of its own thread, an answer, the model a prompt attached, or the answer to a /model or
// /effort (SimpleTerm if/transcript-claude#model). set is the effort an /effort set for the
// session: it goes on with every model switched to, while any other effort is its model's own
// [measured 2.1.354].
func claudeModel(s string) (model, eff, set string) {
	// say takes one line's word: a model with no effort named has the session's own, if any.
	say := func(m, e string) {
		was := model
		if pick(&model, &eff, m, ""); !sameModel(model, was) {
			eff = set
		}
		pick(&model, &eff, "", e)
	}
	sys.Lines(s, func(l string) {
		if strings.Contains(l, "\"isSidechain\":true") {
			return
		}
		switch {
		case strings.Contains(l, "\"type\":\"api-request\""):
			g := jsonx.GetMap(l, "type", "querySource", "params.model", "params.output_config.effort")
			if g["type"] == "api-request" && claudeMain(g["querySource"]) {
				say(g["params.model"], g["params.output_config.effort"])
			}
		case strings.Contains(l, "\"type\":\"assistant\""):
			g := jsonx.GetMap(l, "type", "message.model", "effort")
			if g["type"] == "assistant" {
				say(g["message.model"], g["effort"])
			}
		case strings.Contains(l, "\"type\":\"model\""):
			g := jsonx.GetMap(l, "type", "attachment.type", "attachment.identity.modelId")
			if g["type"] == "attachment" && g["attachment.type"] == "model" {
				say(g["attachment.identity.modelId"], "")
			}
		case strings.Contains(l, "local-command-stdout"):
			g := jsonx.GetMap(l, "type", "message.content")
			if g["type"] != "user" {
				return
			}
			t := reANSI.ReplaceAllString(jsonx.Decode(g["message.content"]), "")
			if m := reSetEffort.FindStringSubmatch(t); m != nil {
				set = effOf(m[1])
				eff = set
			} else if reAutoEffort.MatchString(t) {
				set, eff = "", ""
			} else if m := reSetModel.FindStringSubmatch(t); m != nil {
				say(m[1]+m[2], "")
			}
		}
	})
	return model, eff, set
}

// claudeEffort is the effort Claude Code starts model with: CLAUDE_CODE_EFFORT_LEVEL, else the
// first settings file that names one, local, project (in the working folder dir) then the
// user's, the model's own modelSettings.<model>.effortLevel before effortLevel.
func claudeEffort(model, dir string) string {
	if v := effOf(os.Getenv("CLAUDE_CODE_EFFORT_LEVEL")); v != "" {
		return v
	}
	home := os.Getenv("CLAUDE_CONFIG_DIR")
	if home == "" {
		home = filepath.Join(sys.Home(), ".claude")
	}
	files := []string{filepath.Join(home, "settings.json")}
	if dir = jsonx.Path(dir); filepath.IsAbs(dir) {
		files = append([]string{filepath.Join(dir, ".claude", "settings.local.json"), filepath.Join(dir, ".claude", "settings.json")}, files...)
	}
	base, _, _ := strings.Cut(model, "[")
	if strings.Contains(base, " ") {
		// The name the answer to a /model gives; settings go by id.
		base = "claude-" + claudeKey(base)
	}
	per := ""
	want := []string{"effortLevel"}
	if base != "" && !strings.Contains(base, ".") {
		per = "modelSettings." + base + ".effortLevel"
		want = append(want, per)
	}
	for _, f := range files {
		s, _ := sys.Head(f, 262144)
		if s == "" {
			continue
		}
		g := jsonx.GetMap(s, want...)
		if v := effOf(jsonx.Decode(g[per])); per != "" && v != "" {
			return v
		}
		if v := effOf(jsonx.Decode(g["effortLevel"])); v != "" {
			return v
		}
	}
	return ""
}

// --- its context window -------------------------------------------------------------------------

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
	model, win := in.Model, in.CtxWin
	if h.AgentID != "" {
		// They are the subagent's here; the context is the session's.
		model, win = "", ""
	}
	if n, ok := sys.Uint(in.CtxTok); ok && n > 0 {
		// SessionStart (resume, fork) and PostModelSwitch say it themselves.
		u.ctx, u.src = n, "hook"
	} else if n, m, ok := usage.Claude(inputFile(h.TPath)); ok {
		u.ctx = n
		first(&model, m)
	} else {
		return nil
	}
	u.Reached = h.Ev == evFail && in.Err == "rate_limit"
	f := h.run(h.Sid + ".win")
	line := sys.Line(f, 1)
	was := line
	// Another model, or another process: what was known before no longer holds. (After a compaction it does.)
	anew := h.Ev == evSwitch || (h.Ev == evStart && h.Src != "compact")
	if anew {
		was = ""
	}
	ok := u.claudeWin(model, was)
	if n, told := sys.Uint(win); told && n > 0 {
		// Claude Code says it with a tool's end and a turn's end [measured 2.1.358].
		u.win, u.est = n, false
	}
	now := "- 1"
	if !u.est {
		now = itoa(u.win) + " 0"
	} else if ok {
		now = itoa(u.win) + " 1"
	}
	if now != line {
		_ = sys.Write(f, now+"\n")
	}
	if !anew {
		u.compact = h.claudeCompact(h.Sid, u.win)
	}
	return u
}

// claudeCompact is where Claude Code compacts session sid by itself: in tokens, "false" where its user turned that
// off, "" where it is not known. No hook is told; our mod in Claude Code (plugins/claude/hooks/register.js) writes it
// with what fills the context, after each turn (SimpleTerm if/context-breakdown). What it wrote before the model was
// switched or the session resumed (keepModel), or for another window, says nothing of now.
func (h *Hook) claudeCompact(sid string, win int64) string {
	f := h.run("context.claude." + sid + ".json")
	if sys.Newer(h.run(sid+".mdl"), f) {
		return ""
	}
	// (The parts come after these.)
	s, _ := sys.Head(f, 1024)
	g := jsonx.GetMap(s, "v", "sid", "win", "compact")
	if g["v"] != "1" || g["sid"] != sid || g["win"] != itoa(win) {
		return ""
	}
	if n, ok := sys.Uint(g["compact"]); g["compact"] == "false" || (ok && n > 0 && n <= win) {
		return g["compact"]
	}
	return ""
}

// --- what goes on under a new session id --------------------------------------------------------

// Claude Code's /clear, /resume and /branch go on in the same process, on the same
// screen, under a new session id. A pause still on the screen goes to the new session,
// whose first turn then says bg_clear. The hand-over is named by the folder and taken
// within two minutes.
func (h *Hook) bgHandOut() {
	m := h.run(h.Sid + ".bgclr")
	if (h.Reason == "clear" || h.Reason == "resume") && sys.IsFile(m) {
		if sys.Write(h.run("bgclr."+wire.Key(h.Cwd)), "") == nil {
			_ = sys.Remove(m)
		}
	}
}

func (h *Hook) bgHandIn() {
	f := h.run("bgclr." + wire.Key(h.Cwd))
	a, ok := sys.Age(f)
	if !ok || (h.Src != "clear" && h.Src != "resume" && h.Src != "fork") {
		return
	}
	if a < 2*time.Minute {
		_ = sys.Write(h.run(h.Sid+".bgclr"), "")
	}
	_ = sys.Remove(f)
}
