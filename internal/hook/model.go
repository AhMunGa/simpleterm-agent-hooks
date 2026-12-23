package hook

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/AhMunGa/simpleterm-agent-hooks/internal/jsonx"
	"github.com/AhMunGa/simpleterm-agent-hooks/internal/sys"
	"github.com/AhMunGa/simpleterm-agent-hooks/internal/usage"
	"github.com/AhMunGa/simpleterm-agent-hooks/internal/wire"
)

// The model and effort the session uses as far as the plugin knows them: mdl and eff of
// SimpleTerm if/event-v2#fields and if/session-record#fields. The app shows them while the
// agent's own record names none yet (a session that has not answered); that record, once it
// does, is newer. Where each agent's come from: if/hook-events-identification#model.

// mdlOK tells whether v is a model as the field takes it: an id or the name an agent shows,
// 64 characters of [A-Za-z0-9 ._:/@+()[]-] at most, no space at either end.
func mdlOK(v string) bool {
	if v == "" || len(v) > 64 || v[0] == ' ' || v[len(v)-1] == ' ' || v == "null" {
		return false
	}
	for i := 0; i < len(v); i++ {
		c := v[i]
		if (c < '0' || c > '9') && (c < 'A' || c > 'Z') && (c < 'a' || c > 'z') && strings.IndexByte(" ._:/@+()[]-", c) < 0 {
			return false
		}
	}
	return true
}

// effOf is effort level v as the field takes it, in lower case, or "": 16 letters at most.
func effOf(v string) string {
	v = strings.ToLower(strings.TrimSpace(v))
	if v == "" || len(v) > 16 || v == "null" {
		return ""
	}
	for i := 0; i < len(v); i++ {
		if v[i] < 'a' || v[i] > 'z' {
			return ""
		}
	}
	return v
}

// pick keeps model m and effort e (JSON-escaped as read) where they are well formed.
func pick(model, eff *string, m, e string) {
	if m = jsonx.Decode(m); mdlOK(m) {
		*model = m
	}
	if e = effOf(jsonx.Decode(e)); e != "" {
		*eff = e
	}
}

// recTail is the end of the agent's own record of the session (tailMax bytes, without a
// partial first line), read once a run.
func (h *Hook) recTail() string {
	if !h.tailRead {
		h.tailRead = true
		if f := inputFile(h.TPath); f != "" {
			s, cut, _ := sys.Tail(f, tailMax)
			if cut {
				_, s, _ = strings.Cut(s, "\n")
			}
			h.tail = s
		}
	}
	return h.tail
}

// modelInfo fills Mdl and Eff, once a run.
func (h *Hook) modelInfo() {
	if h.mdlRead {
		return
	}
	h.mdlRead = true
	m, e := "", ""
	switch h.Agent {
	case "claude":
		pick(&m, &e, h.In.Model, h.In.Effort)
		before, since := h.claudeRecord()
		om, oe, _ := claudeModel(before)
		tm, te, set := claudeModel(since)
		if m == "" && tm == "" && om == "" {
			// No request and no /model in the record yet: what the session was last told to run.
			m, set = h.toldModel()
		}
		if m == "" {
			// No model in the input: the transcript's last word on it, and its effort.
			m = tm
			first(&e, te)
			first(&m, om)
		}
		// SessionStart and PostModelSwitch name the model just set: an effort set since this
		// process began goes on with it, else it has the one Claude Code starts it with, then
		// the transcript's, of the same model only (a session without a transcript is new).
		first(&e, set)
		if e == "" && m != "" {
			e = claudeEffort(m, h.DirV)
		}
		if sameModel(m, tm) {
			first(&e, te)
		}
		if sameModel(m, om) {
			first(&e, oe)
		}
		h.keepModel(m, e)
	case "codex":
		pick(&m, &e, h.In.Model, "")
		tm, te := codexModel(h.recTail())
		first(&m, tm)
		if e = te; e == "" {
			e = codexEffort()
		}
	case "copilot":
		m, e = copilotModel(h.recTail())
		if m == "" {
			// The start names the model chosen for the session; a long record has it only at its
			// head.
			if f := inputFile(h.TPath); f != "" {
				s, _ := sys.Head(f, 65536)
				hm, he := copilotModel(s)
				m = hm
				first(&e, he)
			}
		}
	case "grok":
		// Its summary.json is there before the first prompt and has the effort; the record names the
		// model of each prompt only.
		if wire.IsID(h.RawSid) {
			sm, se := usage.GrokModel(usage.AccountOf("grok").Dir, h.RawSid)
			pick(&m, &e, sm, se)
		}
		if m == "" {
			m = grokModel(h.recTail())
		}
	case "agy":
		// Every hook's input names it (1.6.1); before that only the record.
		if m, e = agyID(jsonx.Decode(h.In.Model)); m == "" {
			m, e = agyModel(h.recTail())
		}
	}
	h.Mdl, h.Eff = m, e
}

// A Claude Code session's <session>.mdl: line 1 the model it started on or was switched to, 2 its
// effort, 3 how long the transcript was when this process began. An /effort ends with its
// process, a resumed session starts on its model's own again [measured 2.1.354], so what the
// transcript says of the effort counts from there.
func (h *Hook) keepModel(m, e string) {
	f := h.run(h.Sid + ".mdl")
	from := sys.Line(f, 3)
	switch {
	case h.Event == "SessionStart" && h.Src != "compact":
		from = itoa(max(sys.Size(inputFile(h.TPath)), 0))
	case h.Event != "PostModelSwitch" || m == "":
		return
	}
	_ = sys.Write(f, m+"\n"+e+"\n"+from+"\n")
}

// claudeRecord is the end of the transcript, parted where this process began.
func (h *Hook) claudeRecord() (before, since string) {
	s := h.recTail()
	if h.Event == "SessionStart" && h.Src != "compact" {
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

// toldModel is the model the session was last told to run: its own mark, or, as it starts after a
// /clear, that of the session before. Claude Code goes on there in the same process with the same
// model and effort under a new id, and its SessionStart names none [measured 2.1.354].
func (h *Hook) toldModel() (model, eff string) {
	f := h.run(h.Sid + ".mdl")
	if h.Event == "SessionStart" && h.Src == "clear" {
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
	if h.Agent != "claude" || h.Reason != "clear" {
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

// claudeMain tells whether an api-request's querySource is the session's own thread: absent
// on older lines, repl_main_thread (with ":…" after it on 2.1.353), sdk for claude -p.
func claudeMain(q string) bool {
	return q == "" || q == "sdk" || q == "repl_main_thread" || strings.HasPrefix(q, "repl_main_thread:")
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

// codexModel is the model and effort of the last turn in rollout tail s: a turn_context, or
// the thread settings applied at a start and after /model (SimpleTerm if/transcript-codex).
func codexModel(s string) (model, eff string) {
	sys.Lines(s, func(l string) {
		switch {
		case strings.Contains(l, "\"type\":\"turn_context\""):
			g := jsonx.GetMap(l, "type", "payload.model", "payload.effort", "payload.collaboration_mode.settings.reasoning_effort")
			if g["type"] == "turn_context" {
				e := g["payload.effort"]
				first(&e, g["payload.collaboration_mode.settings.reasoning_effort"])
				pick(&model, &eff, g["payload.model"], e)
			}
		case strings.Contains(l, "\"thread_settings_applied\""):
			g := jsonx.GetMap(l, "payload.type", "payload.thread_settings.model", "payload.thread_settings.reasoning_effort")
			if g["payload.type"] == "thread_settings_applied" {
				pick(&model, &eff, g["payload.thread_settings.model"], g["payload.thread_settings.reasoning_effort"])
			}
		}
	})
	return model, eff
}

var reTomlEffort = regexp.MustCompile(`^model_reasoning_effort\s*=\s*"([A-Za-z]+)"`)

// codexEffort is the model_reasoning_effort of Codex's config.toml, before its first table:
// what a session starts with when nothing else set one.
func codexEffort() string {
	home := os.Getenv("CODEX_HOME")
	if home == "" {
		home = filepath.Join(sys.Home(), ".codex")
	}
	s, _ := sys.Head(filepath.Join(home, "config.toml"), 65536)
	for _, l := range strings.Split(s, "\n") {
		l = strings.TrimSpace(l)
		if strings.HasPrefix(l, "[") {
			break
		}
		if m := reTomlEffort.FindStringSubmatch(l); m != nil {
			return effOf(m[1])
		}
	}
	return ""
}

// copilotModel is the model and effort last named in events.jsonl text s by the session, not a
// sub-agent: its start or resume, a model change, an answer's model, a prompt's effort
// (SimpleTerm if/transcript-copilot#model).
func copilotModel(s string) (model, eff string) {
	sys.Lines(s, func(l string) {
		if strings.Contains(l, "\"agentId\"") {
			return
		}
		g := jsonx.GetMap(l, "type")
		switch g["type"] {
		case "session.start", "session.resume":
			g = jsonx.GetMap(l, "data.selectedModel", "data.reasoningEffort")
			pick(&model, &eff, g["data.selectedModel"], g["data.reasoningEffort"])
		case "session.model_change":
			g = jsonx.GetMap(l, "data.newModel", "data.reasoningEffort")
			pick(&model, &eff, g["data.newModel"], g["data.reasoningEffort"])
		case "assistant.message":
			pick(&model, &eff, jsonx.GetMap(l, "data.model")["data.model"], "")
		case "user.message":
			pick(&model, &eff, "", jsonx.GetMap(l, "data.responsesReasoning.effort")["data.responsesReasoning.effort"])
		}
	})
	return model, eff
}

// grokModel is the model of the last prompt in updates tail s (SimpleTerm
// if/transcript-grok#model). Grok's record names no effort.
func grokModel(s string) (model string) {
	sys.Lines(s, func(l string) {
		if strings.Contains(l, "\"modelId\"") {
			var e string
			pick(&model, &e, jsonx.GetMap(l, "params.update._meta.modelId")["params.update._meta.modelId"], "")
		}
	})
	return model
}

var (
	// An agy model id ends with its effort (gemini-4-neon-xhigh).
	reAgyID = regexp.MustCompile(`^(.+)-(none|low|medium|high|xhigh|max)$`)
	// A prompt's <USER_SETTINGS_CHANGE>: "… setting 'Model Selection' (in backquotes) from None
	// to Gemini 4 Neon (High). No need …", the name agy models gives it, its effort in brackets.
	reAgySet   = regexp.MustCompile("setting `Model Selection` from .*? to (.+?)\\.(?:\\s|$)")
	reAgyLabel = regexp.MustCompile(`(?i)^(.+?)\s*\((none|low|medium|high|xhigh|max)\)$`)
)

// agyID takes an agy model id apart: the model and the effort it ends with ("" without one).
func agyID(id string) (model, eff string) {
	if m := reAgyID.FindStringSubmatch(id); m != nil {
		pick(&model, &eff, m[1], m[2])
	} else {
		pick(&model, &eff, id, "")
	}
	return model, eff
}

// agyModel is the model and effort last named in transcript_full.jsonl tail s: a reply's model
// id, or the model a prompt switched to (SimpleTerm if/transcript-antigravity#model).
func agyModel(s string) (model, eff string) {
	sys.Lines(s, func(l string) {
		switch {
		case strings.Contains(l, "\"PLANNER_RESPONSE\""):
			g := jsonx.GetMap(l, "type", "model")
			if g["type"] != "PLANNER_RESPONSE" {
				return
			}
			if m, e := agyID(jsonx.Decode(g["model"])); m != "" {
				model = m
				first(&e, eff)
				eff = e
			}
		case strings.Contains(l, "Model Selection"):
			g := jsonx.GetMap(l, "type", "content")
			if g["type"] != "USER_INPUT" {
				return
			}
			m := reAgySet.FindStringSubmatch(jsonx.Decode(g["content"]))
			if m == nil || strings.TrimSpace(m[1]) == "None" {
				return
			}
			label := strings.TrimSpace(m[1])
			if b := reAgyLabel.FindStringSubmatch(label); b != nil {
				pick(&model, &eff, b[1], b[2])
			} else {
				pick(&model, &eff, label, "")
			}
		}
	})
	return model, eff
}
