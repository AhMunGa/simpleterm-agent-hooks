package hook

import (
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/AhMunGa/simpleterm-agent-hooks/internal/jsonx"
	"github.com/AhMunGa/simpleterm-agent-hooks/internal/sys"
	"github.com/AhMunGa/simpleterm-agent-hooks/internal/tabid"
	"github.com/AhMunGa/simpleterm-agent-hooks/internal/wire"
)

// Session records (if/session-record#files): every session with an id that can be resumed, wherever it
// was begun and whether the app is connected or not. What the app shows of a session comes from here
// as it connects.

// sessFile is the session's record without its extension, "" when the session has none and gets none:
// a run of one prompt (claude -p, codex exec) is no conversation, one whose prompts a program writes may be a
// script's, which would push the others out, and a sub-agent's is its session's.
// (A worker's run ends before: ours.)
func (h *Hook) sessFile() string {
	switch h.Agent {
	case "claude", "codex", "grok", "agy", "copilot":
	case "opencode":
		// Only with the tab claims, and only a root session (if/session-record#opencode2).
		if h.OC.Claims == "" || h.SubParSession != "" {
			return ""
		}
	default:
		return ""
	}
	if !wire.IsID(h.RawSid) {
		return ""
	}
	if o := origin(h); o.Headless || o.Driven {
		return ""
	}
	f := filepath.Join(h.StDir, "sessions", h.App, recName(h.RawSid))
	// These two have hooks that tell of a session without its start or a prompt (a title made in
	// passing, another session of the service): such a one makes no record.
	if (h.Agent == "codex" && h.Event != "SessionStart" || h.Agent == "opencode") && h.Event != "UserPromptSubmit" && !hasRecord(f) {
		return ""
	}
	return f
}

// origin is what the processes above the hook tell of its agent (a variable for the tests).
var origin = func(h *Hook) tabid.Origin { return h.look().Origin() }

// recorded is the agent's own record of session id of app, as the session's record names it, "" for none.
func (h *Hook) recorded(app, id string) string {
	rec, _ := sys.Head(filepath.Join(h.StDir, "sessions", app, recName(id)+".json"), 4096)
	return inputFile(jsonx.GetMap(rec, "tpath")["tpath"])
}

func hasRecord(f string) bool { return sys.IsFile(f+".json") || sys.IsFile(f+".beat") }

func (h *Hook) sessDir(f string) bool {
	return sys.MkPrivate(filepath.Join(h.StDir, "sessions"), filepath.Dir(f)) == nil
}

// sessBeat is the session's last hook event: the modification time of <name>.beat,
// set when it is 30 seconds old, or always with force.
func (h *Hook) sessBeat(force bool) {
	f := h.sessFile()
	if f == "" {
		return
	}
	beat := f + ".beat"
	if a, ok := sys.Age(beat); ok && !force && a >= 0 && a <= 30*time.Second {
		return
	}
	if !h.sessDir(f) {
		return
	}
	now := time.Now()
	if os.Chtimes(beat, now, now) != nil {
		_ = sys.Write(beat, "")
	}
}

// sessTitle is the session's title as the agent made it, JSON-escaped
// (if/hook-events-turn#session-fields).
func (h *Hook) sessTitle() string {
	f := inputFile(h.TPath)
	last := func(file, has, key string) (t string) {
		if file == "" {
			return ""
		}
		s, _, _ := sys.Tail(file, tailMax)
		sys.Lines(s, func(l string) {
			if strings.Contains(l, has) {
				if v := jsonx.Str(l, key); v != "" {
					t = v
				}
			}
		})
		return t
	}
	switch h.Agent {
	case "claude":
		return last(f, "\"type\":\"ai-title\"", "aiTitle")
	case "codex":
		home := os.Getenv("CODEX_HOME")
		if home == "" {
			home = filepath.Join(sys.Home(), ".codex")
		}
		return last(filepath.Join(home, "session_index.jsonl"), "\"id\":\""+h.RawSid+"\"", "thread_name")
	case "grok":
		if f != "" {
			s, _ := sys.Head(filepath.Join(filepath.Dir(f), "summary.json"), 65536)
			return jsonx.GetMap(s, "generated_title")["generated_title"]
		}
	case "copilot":
		// The session's name: a model-made title (interactive), else the first prompt.
		if f == "" {
			return ""
		}
		s, _ := sys.Head(filepath.Join(filepath.Dir(f), "workspace.yaml"), 65536)
		for _, l := range strings.Split(s, "\n") {
			if v, ok := strings.CutPrefix(l, "name:"); ok {
				v = strings.Trim(v, " \r")
				if v != "" && (v[0] == '"' || v[0] == '\'') {
					v = v[1:]
				}
				if n := len(v); n > 0 && (v[n-1] == '"' || v[n-1] == '\'') {
					v = v[:n-1]
				}
				return jsonx.Text(v, 120, 400)
			}
		}
	case "opencode":
		return h.OCTitle
	}
	return ""
}

// sessWrite writes the session's record (state running or idle, "" for the one it had, with its
// time: no turn; prompt JSON-escaped), 4096 bytes at most. It keeps started_at, the last prompt, a title
// and the model it cannot find again from the record before.
func (h *Hook) sessWrite(state, prompt string) {
	f := h.sessFile()
	if f == "" || !h.sessDir(f) {
		return
	}
	h.common()
	old, _ := sys.Head(f+".json", 4096)
	was := jsonx.GetMap(old, "started_at", "last_at", "last_prompt", "last_words", "title", "title_src", "mux", "mdl", "eff", "state")
	words := was["last_words"]
	if prompt != "" {
		// The user spoke after them.
		words = ""
	}
	if state == "idle" {
		if w := h.lastWords(); w != "" {
			words = w
		}
	}
	at := itoa(h.Now)
	if _, ok := sys.Uint(was["last_at"]); ok && state == "" {
		at = was["last_at"] // nothing was said
	}
	if state == "" && (was["state"] == "running" || was["state"] == "idle") {
		state = was["state"]
	}
	started := was["started_at"]
	if _, ok := sys.Uint(started); !ok {
		started = itoa(h.Now)
	}
	last := jsonx.Trim(prompt, 200, 800)
	if last == "" {
		last = was["last_prompt"]
	}
	title, src := jsonx.Trim(h.sessTitle(), 120, 400), "ai"
	if title == "" {
		title, src = was["title"], was["title_src"]
	}
	if title == "" && last != "" {
		title, src = jsonx.Trim(last, 120, 400), "prompt"
	}
	if src != "ai" && src != "user" && src != "prompt" {
		title = ""
	}
	var b strings.Builder
	str := func(k, v string) {
		if v != "" {
			b.WriteString(",\"" + k + "\":\"" + v + "\"")
		}
	}
	b.WriteString("{\"v\":1,\"app\":\"" + h.App + "\"")
	str("av", h.AV)
	str("sid", h.RawSid)
	if absEsc(h.DirV) {
		str("dir", jsonx.Trim(h.DirV, 100000, 1024))
	}
	if title != "" {
		str("title", title)
		str("title_src", src)
	}
	str("last_prompt", last)
	b.WriteString(",\"last_at\":" + at + ",\"started_at\":" + started)
	if p := inputFile(h.TPath); filepath.IsAbs(p) {
		str("tpath", jsonx.Text(p, 100000, 1024))
	}
	if modeOK(h.PMode) {
		str("pm", h.PMode)
	}
	mdl, eff := h.sessModelOf(was["mdl"], was["eff"])
	str("mdl", mdl)
	str("eff", eff)
	if v, p := h.configDir(); v != "" {
		b.WriteString(",\"cfg\":{\"var\":\"" + v + "\",\"path\":\"" + jsonx.Text(p, 100000, 1024) + "\"}")
	}
	str("state", state)
	// No pane: a resumed session runs in another one.
	t := h.tab()
	mux := t.Mux
	if t.Daemon {
		// The hook's variables are another TUI's: the multiplexer of the session's TUI,
		// the one tied by its arguments or, for a new record, the only TUI. Otherwise
		// the one the record had.
		mux = tabid.MuxName(was["mux"])
		if t.Judged && (t.Tied || old == "") {
			mux = t.BMux
		} else if old == "" {
			// No TUI to look at: not known, which is not "none".
			mux = "unknown"
		}
	}
	if h.Agent == "opencode" {
		// That of the TUI the session is bound to when the record is made (unknown for
		// many); afterwards only an event bound to one TUI without bg changes it.
		switch {
		case h.OC.Claims == "one" && (!h.OC.Bg || old == ""):
			mux = tabid.MuxName(t.Mux)
		case old == "":
			mux = "unknown"
		default:
			mux = tabid.MuxName(was["mux"])
		}
	}
	str("mux", mux)
	// The words last, and only where they fit: a record is read without them too.
	if words != "" && b.Len()+len(words)+len(",\"last_words\":\"\"}\n") <= 4096 {
		str("last_words", words)
	}
	b.WriteString("}")
	if b.Len() > 4096 {
		return
	}
	_ = sys.Replace(f+".json", b.String()+"\n", 0o600)
	h.sessKeep()
}

// lastWords are the last words of the turn that ends, JSON-escaped: the beginning of the agent's
// last message, for the app's list of sessions (if/session-record#fields). OpenCode's plugin gives
// the session's title in that place.
func (h *Hook) lastWords() string {
	if h.Agent == "opencode" {
		return ""
	}
	w := h.TLast
	first(&w, h.Last)
	return jsonx.Trim(w, 200, 800)
}

// sessModelOf is the model and effort a record keeps: those known now, else the ones it had.
// An effort known for another model does not stay with a new one.
func (h *Hook) sessModelOf(wasMdl, wasEff string) (mdl, eff string) {
	mdl, eff = h.Mdl, h.Eff
	if !mdlOK(wasMdl) {
		wasMdl = ""
	}
	if eff == "" && (mdl == "" || mdl == wasMdl) {
		eff = effOf(wasEff)
	}
	first(&mdl, wasMdl)
	return mdl, eff
}

// sessModel writes the model a session starts, resumes or switched to into the record it
// already has, when that names another (Claude Code SessionStart and PostModelSwitch, Codex
// SessionStart, Copilot sessionStart). The state stays.
func (h *Hook) sessModel() {
	f := h.sessFile()
	if f == "" || !sys.IsFile(f+".json") {
		return
	}
	h.common()
	if h.Mdl == "" && h.Eff == "" {
		return
	}
	old, _ := sys.Head(f+".json", 4096)
	was := jsonx.GetMap(old, "mdl", "eff")
	if m, e := h.sessModelOf(was["mdl"], was["eff"]); m == was["mdl"] && e == was["eff"] {
		return
	}
	h.sessWrite("", "")
}

// sessStart: a session starts or is resumed, so it is not ended any more.
func (h *Hook) sessStart() {
	if f := h.sessFile(); f != "" {
		h.sessBeat(true)
		_ = sys.Remove(f + ".ended")
	}
}

// sessEnd marks the session ended, unless it has no record (Codex quit before any
// prompt) or its .beat is newer than this event: it was resumed meanwhile.
func (h *Hook) sessEnd() {
	f := h.sessFile()
	if f == "" || !hasRecord(f) {
		return
	}
	if st, err := sys.Stat(f + ".beat"); err == nil && st.ModTime().After(h.T0) {
		return
	}
	if h.sessDir(f) {
		_ = sys.Write(f+".ended", "")
	}
}

// sessKeep keeps records whose last activity is within 30 days, 200 at most;
// once in ten minutes at most.
func (h *Hook) sessKeep() {
	mark := h.run("sessions.keep")
	if t, ok := sys.Uint(sys.Line(mark, 1)); ok && t <= h.Now && h.Now-t < 600 {
		return
	}
	_ = sys.Write(mark, itoa(h.Now)+"\n")
	last := map[string]time.Time{}
	for _, ext := range [...]string{".json", ".beat"} {
		fs, _ := filepath.Glob(filepath.Join(h.StDir, "sessions", "*", "*"+ext))
		for _, f := range fs {
			if st, err := sys.Stat(f); err == nil {
				if b := strings.TrimSuffix(f, ext); st.ModTime().After(last[b]) {
					last[b] = st.ModTime()
				}
			}
		}
	}
	names := make([]string, 0, len(last))
	for b := range last {
		names = append(names, b)
	}
	sort.Slice(names, func(i, j int) bool { return last[names[i]].After(last[names[j]]) })
	for k, b := range names {
		if k >= 200 || time.Since(last[b]) > 31*24*time.Hour {
			for _, ext := range [...]string{".json", ".beat", ".ended"} {
				_ = sys.Remove(b + ext)
			}
		}
	}
}
