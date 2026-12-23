package hook

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// mdl and eff of each agent (SimpleTerm if/hook-events-identification#model): from the hook
// input, the end of the agent's own record and, before either names one, its settings. Line
// shapes are the agents' own: Claude Code 2.1.353, Codex 0.177.4, Copilot CLI 1.0.125 (its
// event schema), Grok Build 1.0.104, Antigravity CLI 1.6.1.
func TestModelInfo(t *testing.T) {
	d := askHome(t)
	for _, v := range []string{"CLAUDE_CONFIG_DIR", "CLAUDE_CODE_EFFORT_LEVEL", "CODEX_HOME"} {
		t.Setenv(v, "")
	}
	write := func(f, s string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(f), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(f, []byte(s), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	rec := filepath.Join(t.TempDir(), "rec.jsonl")
	// Paths go into JSON input escaped (a Windows path has backslashes).
	js := strings.NewReplacer("\\", "\\\\").Replace
	jrec := js(rec)
	run := func(agent, mode, input string, lines ...string) (string, string) {
		t.Helper()
		_ = os.Remove(rec)
		if lines != nil {
			write(rec, strings.Join(lines, "\n")+"\n")
		}
		h := New(agent, mode)
		h.input = input
		h.parse()
		if h.TPath == "" {
			h.TPath = rec
		}
		h.modelInfo()
		if err := os.MkdirAll(h.runDir(), 0o700); err != nil {
			t.Fatal(err)
		}
		h.modelHandOut()
		return h.Mdl, h.Eff
	}
	check := func(name string, m, e, wm, we string) {
		t.Helper()
		if m != wm || e != we {
			t.Errorf("%s: %q %q, want %q %q", name, m, e, wm, we)
		}
	}

	// Claude Code: SessionStart names the model; its effort is the one the settings give it.
	write(filepath.Join(d, ".claude", "settings.json"),
		`{"model":"claude-fable-5-2","effortLevel":"high","modelSettings":{"claude-opus-5-5":{"effortLevel":"xhigh"}}}`)
	start := `{"session_id":"s1","transcript_path":"` + jrec + `","cwd":"/w/p","hook_event_name":"SessionStart","source":"startup","model":"claude-opus-5-5[1m]"}`
	m, e := run("claude", "", start)
	check("claude start", m, e, "claude-opus-5-5[1m]", "xhigh")
	t.Setenv("CLAUDE_CODE_EFFORT_LEVEL", "MAX")
	m, e = run("claude", "", start)
	check("claude start, effort from the environment", m, e, "claude-opus-5-5[1m]", "max")
	t.Setenv("CLAUDE_CODE_EFFORT_LEVEL", "")
	write(filepath.Join(d, "proj", ".claude", "settings.local.json"), `{"effortLevel":"medium"}`)
	m, e = run("claude", "", strings.Replace(start, "/w/p", js(filepath.Join(d, "proj")), 1))
	check("claude start, the project's local settings first", m, e, "claude-opus-5-5[1m]", "medium")
	// PostModelSwitch: to_model, wherever model stands.
	m, e = run("claude", "", `{"session_id":"s1","to_model":"claude-fable-5-2","hook_event_name":"PostModelSwitch","model":"claude-opus-5-5","from_model":"claude-opus-5-5"}`)
	check("claude switch", m, e, "claude-fable-5-2", "high")
	// Any other event: the last request of the session's own thread, not a side request.
	prompt := `{"session_id":"s1","transcript_path":"` + jrec + `","hook_event_name":"UserPromptSubmit","prompt":"hi"}`
	lines := []string{
		`{"type":"assistant","message":{"model":"claude-sonnet-5-5","content":[]},"effort":"high","isSidechain":false}`,
		`{"type":"attachment","attachment":{"type":"model","identity":{"modelId":"claude-opus-5-5","marketingName":"Opus 5.5"}},"isSidechain":false}`,
		`{"type":"api-request","querySource":"repl_main_thread:outputStyle:custom","params":{"model":"claude-opus-5-5","output_config":{"effort":"xhigh"}}}`,
		`{"type":"api-request","querySource":"agent:builtin:general-purpose","params":{"model":"claude-haiku-5-5","output_config":{"effort":"low"}}}`,
		`{"type":"assistant","message":{"model":"<synthetic>","content":[]},"isSidechain":false}`,
		`{"type":"assistant","message":{"model":"claude-haiku-5-5"},"effort":"low","isSidechain":true}`,
	}
	m, e = run("claude", "", prompt, lines...)
	check("claude transcript", m, e, "claude-opus-5-5", "xhigh")
	// A first prompt: the model attached, the effort of the settings.
	m, e = run("claude", "", prompt, lines[1])
	check("claude first prompt", m, e, "claude-opus-5-5", "xhigh")
	// Without settings: the transcript's effort for its own model only.
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	m, e = run("claude", "", strings.Replace(start, "startup", "resume", 1), lines...)
	check("claude resume, no settings", m, e, "claude-opus-5-5[1m]", "xhigh")
	m, e = run("claude", "", `{"session_id":"s1","transcript_path":"`+jrec+`","to_model":"claude-fable-5-2","hook_event_name":"PostModelSwitch"}`, lines...)
	check("claude switch, no settings", m, e, "claude-fable-5-2", "")
	t.Setenv("CLAUDE_CONFIG_DIR", "")
	// The answers to a /model and an /effort are the last word (2.1.354): the name for the model; an effort
	// set in the session goes on with the next model, one of the settings is its model's own.
	local := func(s string) string {
		return `{"type":"user","message":{"role":"user","content":"<local-command-stdout>` + s + `</local-command-stdout>"},"rowSource":"local","isSidechain":false}`
	}
	setModel := local("Set model to `Fable 5.2` and saved as your default for new sessions")
	setEffort := local("Set effort level to low (saved as your default for new sessions): Quick, straightforward implementation")
	m, e = run("claude", "", prompt, append(lines, setModel)...)
	check("claude prompt after a /model", m, e, "Fable 5.2", "high")
	m, e = run("claude", "", prompt, append(lines, setEffort, setModel)...)
	check("claude prompt after an /effort and a /model", m, e, "Fable 5.2", "low")
	m, e = run("claude", "", prompt, append(lines, setEffort, local("Effort level set to auto"))...)
	check("claude effort back to auto", m, e, "claude-opus-5-5", "xhigh")
	m, e = run("claude", "", `{"session_id":"s1","transcript_path":"`+jrec+`","to_model":"claude-opus-5-5","hook_event_name":"PostModelSwitch"}`, setEffort)
	check("claude switch after an /effort", m, e, "claude-opus-5-5", "low")
	// An /effort ends with its process: a resumed session is on its model's own again, until one is set there.
	resume := `{"session_id":"s1","transcript_path":"` + jrec + `","hook_event_name":"SessionStart","source":"resume"}`
	maxed := append(lines[:len(lines):len(lines)], local("Set effort level to max (this session only): Maximum capability"))
	m, e = run("claude", "", resume, maxed...)
	check("claude resumed after an /effort", m, e, "claude-opus-5-5", "xhigh")
	m, e = run("claude", "", prompt, maxed...)
	check("claude resumed, its first prompt", m, e, "claude-opus-5-5", "xhigh")
	m, e = run("claude", "", prompt, append(maxed[:len(maxed):len(maxed)], setEffort)...)
	check("claude resumed, a new /effort", m, e, "claude-opus-5-5", "low")
	// A session without a word of its model in the record: what it started on.
	fresh := `{"session_id":"s3","transcript_path":"/none","cwd":"/w/c","hook_event_name":"%"}`
	m, e = run("claude", "", strings.Replace(fresh, `"%"`, `"SessionStart","source":"startup","model":"claude-opus-5-5"`, 1))
	check("claude fresh", m, e, "claude-opus-5-5", "xhigh")
	m, e = run("claude", "", strings.Replace(fresh, "%", "UserPromptSubmit", 1))
	check("claude fresh, its first prompt", m, e, "claude-opus-5-5", "xhigh")
	m, e = run("claude", "", strings.Replace(fresh, `"%"`, `"SessionEnd","reason":"clear"`, 1))
	check("claude fresh, /clear", m, e, "claude-opus-5-5", "xhigh")
	_ = os.Remove(filepath.Join(d, ".simpleterm", "run", "s1.mdl"))
	// /clear: the new session's SessionStart names no model; it is the one the session before had.
	m, e = run("claude", "", `{"session_id":"s1","transcript_path":"`+jrec+`","cwd":"/w/c","hook_event_name":"SessionEnd","reason":"clear"}`, lines...)
	check("claude /clear, the session before", m, e, "claude-opus-5-5", "xhigh")
	cleared := `{"session_id":"s2","transcript_path":"/none","cwd":"/w/c","hook_event_name":"SessionStart","source":"clear"}`
	m, e = run("claude", "", cleared)
	check("claude /clear, the new session", m, e, "claude-opus-5-5", "xhigh")
	m, e = run("claude", "", cleared)
	check("claude /clear, taken once", m, e, "", "")

	// Codex: every hook names the model; the effort is the rollout's, else config.toml's.
	cinput := `{"session_id":"019a1b55","turn_id":"t1","transcript_path":"` + jrec + `","cwd":"/w","hook_event_name":"UserPromptSubmit","model":"gpt-6-luna","permission_mode":"default","prompt":"hi"}`
	m, e = run("codex", "", cinput,
		`{"timestamp":"2026-12-21T03:00:32.100Z","type":"session_meta","payload":{"cli_version":"0.177.4"}}`,
		`{"timestamp":"2026-12-21T03:00:32.200Z","type":"event_msg","payload":{"type":"thread_settings_applied","thread_settings":{"model":"gpt-6-luna","reasoning_effort":"high"}}}`)
	check("codex rollout", m, e, "gpt-6-luna", "high")
	m, e = run("codex", "", cinput,
		`{"type":"turn_context","payload":{"model":"gpt-6-luna","effort":"medium","approval_policy":"on-request"}}`)
	check("codex turn", m, e, "gpt-6-luna", "medium")
	write(filepath.Join(d, ".codex", "config.toml"), "model = \"gpt-6.3-astra\"\nmodel_reasoning_effort = \"xhigh\"\n\n[profiles.fast]\nmodel_reasoning_effort = \"low\"\n")
	m, e = run("codex", "", strings.Replace(cinput, "UserPromptSubmit", "SessionStart", 1))
	check("codex start", m, e, "gpt-6-luna", "xhigh")

	// Copilot CLI: the start, then a change; a sub-agent's line is not the session's.
	pinput := `{"sessionId":"5f080ab9","transcriptPath":"` + jrec + `","cwd":"/w"}`
	m, e = run("copilot", "userPromptSubmitted", pinput,
		`{"type":"session.start","data":{"sessionId":"5f080ab9","copilotVersion":"1.0.125","selectedModel":"claude-sonnet-5.5","reasoningEffort":"high"},"id":"e1"}`,
		`{"type":"assistant.message","data":{"model":"gpt-5.1-codex","content":"x"},"agentId":"a1","id":"e2"}`)
	check("copilot start", m, e, "claude-sonnet-5.5", "high")
	m, e = run("copilot", "userPromptSubmitted", pinput,
		`{"type":"session.start","data":{"selectedModel":"claude-sonnet-5.5","reasoningEffort":"high"},"id":"e1"}`,
		`{"type":"session.model_change","data":{"newModel":"gpt-6-luna","reasoningEffort":null},"id":"e3"}`,
		`{"type":"user.message","data":{"content":"hi","responsesReasoning":{"effort":"medium"}},"id":"e4"}`)
	check("copilot change", m, e, "gpt-6-luna", "medium")

	// Grok Build: the prompt's model; no effort.
	m, e = run("grok", "", `{"hook_event_name":"UserPromptSubmit","sessionId":"33333333","transcriptPath":"`+jrec+`"}`,
		`{"timestamp":1793523600500,"method":"session/update","params":{"sessionId":"33333333","update":{"sessionUpdate":"user_message_chunk","content":{"type":"text","text":"hi"},"_meta":{"modelId":"grok-4.7","promptIndex":0}}}}`)
	check("grok", m, e, "grok-4.7", "")
	// Its summary.json has both from the session's start (1.0.104).
	t.Setenv("GROK_HOME", filepath.Join(d, "grok"))
	write(filepath.Join(d, "grok", "sessions", "%2Fw", "33333333", "summary.json"),
		`{"info":{"id":"33333333","cwd":"/w"},"num_messages":0,"current_model_id":"grok-4.6","reasoning_effort":"high"}`)
	m, e = run("grok", "", `{"hook_event_name":"SessionStart","sessionId":"33333333","cwd":"/w","source":"new"}`)
	check("grok start", m, e, "grok-4.6", "high")
	// 2.x has a file of its own for them, and goes on there with a session that 1.x began (2.0.25).
	own := filepath.Join(d, "grok", "agent-host", "sessions", "33333333")
	for text, want := range map[string][2]string{"other\nhigh": {"other", "high"}, "grok-5\n": {"grok-5", ""}, "grok-5\n\"x": {"grok-5", ""}, "": {"grok-4.6", "high"}} {
		write(filepath.Join(own, "grok-session-effort"), text)
		m, e = run("grok", "", `{"hook_event_name":"UserPromptSubmit","sessionId":"33333333","cwd":"/w"}`)
		check("grok 2.x", m, e, want[0], want[1])
	}
	// 1.x goes on with it, and 2.x again: each writes its own file anew.
	write(filepath.Join(own, "grok-session-effort"), "grok-5\nhigh")
	old := filepath.Join(d, "grok", "sessions", "%2Fw", "33333333", "summary.json")
	for k, want := range []string{"grok-4.6", "grok-5"} {
		at := time.Now().Add(time.Duration(k+1) * time.Minute)
		if err := os.Chtimes([]string{old, filepath.Join(own, "grok-session-effort")}[k], at, at); err != nil {
			t.Fatal(err)
		}
		m, e = run("grok", "", `{"hook_event_name":"UserPromptSubmit","sessionId":"33333333","cwd":"/w"}`)
		check("grok, the version that went on with it last", m, e, want, "high")
	}

	// Antigravity CLI: the first prompt's settings change, then a reply's id.
	set := `{"step_index":0,"source":"USER_EXPLICIT","type":"USER_INPUT","status":"DONE","content":"\u003cUSER_REQUEST\u003e\nhi\n\u003c/USER_REQUEST\u003e\n\u003cUSER_SETTINGS_CHANGE\u003e\nThe user changed setting ` + "`Model Selection`" + ` from None to Gemini 4 Neon (High). No need to comment on this change.\n\u003c/USER_SETTINGS_CHANGE\u003e"}`
	ainput := `{"conversationId":"fd3ab101","transcriptPath":"` + jrec + `","invocationNum":0,"initialNumSteps":1,"lastUserInput":"hi"}`
	m, e = run("agy", "PreInvocation", ainput, set)
	check("agy settings", m, e, "Gemini 4 Neon", "high")
	m, e = run("agy", "Stop", ainput, set,
		`{"step_index":1,"source":"MODEL","type":"PLANNER_RESPONSE","status":"DONE","content":"ok","model":"gemini-4-neon-xhigh"}`)
	check("agy reply", m, e, "gemini-4-neon", "xhigh")
	m, e = run("agy", "PreInvocation", ainput, strings.Replace(set, "Gemini 4 Neon (High)", "Orchestrator (Neon)", 1))
	check("agy label without effort", m, e, "Orchestrator (Neon)", "")
	m, e = run("agy", "PreInvocation", strings.Replace(ainput, `"invocationNum"`, `"modelName":"gemini-4-carbon-low","invocationNum"`, 1), set)
	check("agy modelName", m, e, "gemini-4-carbon", "low")

	// OpenCode: its plugin gives none (the app asks the service).
	m, e = run("opencode", "", `{"hook_event_name":"UserPromptSubmit","session_id":"ses_1"}`)
	check("opencode", m, e, "", "")
}

func TestModelFormat(t *testing.T) {
	for v, want := range map[string]bool{
		"claude-opus-5-5[1m]": true, "anthropic/claude-sonnet-5-5": true, "Gemini 4 Neon": true,
		"Orchestrator (Neon)": true, "gpt-5.1-codex": true, "": false, "null": false, " gpt": false, "gpt ": false,
		"<synthetic>": false, `a"b`: false, `a\b`: false, "a\nb": false, strings.Repeat("m", 65): false,
	} {
		if mdlOK(v) != want {
			t.Errorf("mdlOK(%q) = %v", v, !want)
		}
	}
	for v, want := range map[string]string{"xhigh": "xhigh", "High": "high", " max ": "max", "null": "", "x-high": "", "": "",
		strings.Repeat("e", 17): ""} {
		if got := effOf(v); got != want {
			t.Errorf("effOf(%q) = %q, want %q", v, got, want)
		}
	}
}

// A record keeps the model it had while none is known, and drops an effort known for another
// model (SimpleTerm if/session-record#fields).
func TestSessModelOf(t *testing.T) {
	for _, c := range []struct{ mdl, eff, wasM, wasE, wm, we string }{
		{"", "", "claude-opus-5-5", "xhigh", "claude-opus-5-5", "xhigh"},
		{"claude-fable-5-2", "", "claude-opus-5-5", "xhigh", "claude-fable-5-2", ""},
		{"claude-opus-5-5", "", "claude-opus-5-5", "xhigh", "claude-opus-5-5", "xhigh"},
		{"claude-opus-5-5", "max", "claude-opus-5-5", "xhigh", "claude-opus-5-5", "max"},
		{"", "", `bad"model`, "X1", "", ""},
	} {
		h := &Hook{Mdl: c.mdl, Eff: c.eff}
		if m, e := h.sessModelOf(c.wasM, c.wasE); m != c.wm || e != c.we {
			t.Errorf("%+v: %q %q", c, m, e)
		}
	}
}

// The title Grok made for a session: 1.x beside its record, 2.x in a folder of its own, also of a session that
// 1.x began (2.0.25).
func TestGrokTitle(t *testing.T) {
	d := askHome(t)
	home := filepath.Join(d, "grok")
	t.Setenv("GROK_HOME", home)
	write := func(s string, at ...string) {
		t.Helper()
		f := filepath.Join(append([]string{home}, at...)...)
		if err := os.MkdirAll(filepath.Dir(f), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(f, []byte(s), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	h := New("grok", "")
	h.input = `{"hook_event_name":"Stop","sessionId":"33333333","cwd":"/w"}`
	h.parse()
	h.TPath = strings.ReplaceAll(filepath.Join(home, "sessions", "w", "33333333", "updates.jsonl"), "\\", "\\\\")
	is := func(want string) {
		t.Helper()
		if got := h.agent().title(h); got != want {
			t.Errorf("title %q, want %q", got, want)
		}
	}
	is("")
	write("", "sessions", "w", "33333333", "updates.jsonl")
	write(`{"generated_title":"By 1.x"}`, "sessions", "w", "33333333", "summary.json")
	is("By 1.x")
	write(`{"sessionId":"33333333","createdAtMs":1}`, "agent-host", "sessions", "33333333", "meta.json")
	is("By 1.x")
	write(`{"sessionId":"33333333","title":"By \"2.x\"","isArchived":false}`, "agent-host", "sessions", "33333333", "meta.json")
	is(`By \"2.x\"`)
}
