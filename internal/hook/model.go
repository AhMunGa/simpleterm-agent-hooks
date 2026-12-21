package hook

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/AhMunGa/simpleterm-agent-hooks/internal/jsonx"
	"github.com/AhMunGa/simpleterm-agent-hooks/internal/sys"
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
		tm, te := claudeModel(h.recTail())
		if m == "" {
			// No model in the input: the transcript's last request says it, and its effort.
			m = tm
			first(&e, te)
		}
		// SessionStart and PostModelSwitch name the model just set: its effort is the one
		// Claude Code starts it with, then the transcript's (a session without one is new).
		if e == "" {
			e = claudeEffort(m, h.DirV)
		}
		// The transcript's effort only for its own model, not for one just switched to.
		if sameModel(m, tm) {
			first(&e, te)
		}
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
		m = grokModel(h.recTail())
	case "agy":
		m, e = agyModel(h.recTail())
	}
	h.Mdl, h.Eff = m, e
}

// sameModel tells whether two Claude model ids name the same model, [1m] aside: transcripts
// drop it.
func sameModel(a, b string) bool {
	a, _, _ = strings.Cut(a, "[")
	b, _, _ = strings.Cut(b, "[")
	return a != "" && a == b
}

// claudeMain tells whether an api-request's querySource is the session's own thread: absent
// on older lines, repl_main_thread (with ":…" after it on 2.1.353), sdk for claude -p.
func claudeMain(q string) bool {
	return q == "" || q == "sdk" || q == "repl_main_thread" || strings.HasPrefix(q, "repl_main_thread:")
}

// claudeModel is the model and effort of the session's last request in transcript tail s:
// an api-request of its own thread, an answer, or the model a prompt attached
// (SimpleTerm if/transcript-claude#model).
func claudeModel(s string) (model, eff string) {
	sys.Lines(s, func(l string) {
		if strings.Contains(l, "\"isSidechain\":true") {
			return
		}
		switch {
		case strings.Contains(l, "\"type\":\"api-request\""):
			g := jsonx.GetMap(l, "type", "querySource", "params.model", "params.output_config.effort")
			if g["type"] == "api-request" && claudeMain(g["querySource"]) {
				pick(&model, &eff, g["params.model"], g["params.output_config.effort"])
			}
		case strings.Contains(l, "\"type\":\"assistant\""):
			g := jsonx.GetMap(l, "type", "message.model", "effort")
			if g["type"] == "assistant" {
				pick(&model, &eff, g["message.model"], g["effort"])
			}
		case strings.Contains(l, "\"type\":\"model\""):
			g := jsonx.GetMap(l, "type", "attachment.type", "attachment.identity.modelId")
			if g["type"] == "attachment" && g["attachment.type"] == "model" {
				pick(&model, &eff, g["attachment.identity.modelId"], "")
			}
		}
	})
	return model, eff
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
			id := jsonx.Decode(g["model"])
			if m := reAgyID.FindStringSubmatch(id); m != nil {
				pick(&model, &eff, m[1], m[2])
			} else {
				pick(&model, &eff, id, "")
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
