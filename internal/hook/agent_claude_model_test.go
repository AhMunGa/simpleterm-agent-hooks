package hook

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/AhMunGa/simpleterm-agent-hooks/internal/sys"
)

// The window of a Claude Code session is the one its hook input names, and where it compacts by itself what our mod
// in it wrote (plugins/claude/hooks/register.js).
func TestClaudeWindowTold(t *testing.T) {
	askHome(t)
	for _, v := range []string{"CLAUDE_CONFIG_DIR", "CLAUDE_CODE_MAX_CONTEXT_TOKENS", "CLAUDE_CODE_DISABLE_1M_CONTEXT"} {
		t.Setenv(v, "")
	}
	rec := filepath.Join(t.TempDir(), "rec.jsonl")
	line := `{"type":"assistant","message":{"model":"claude-opus-5-6","usage":{"input_tokens":10,"cache_read_input_tokens":5000,"cache_creation_input_tokens":0,"output_tokens":1}},"isSidechain":false}`
	if err := os.WriteFile(rec, []byte(line+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	const sid = "872e63d5-f55f-46fa-93db-a0062d1259fb"
	run := func(event, more string) string {
		t.Helper()
		h := New("claude", "")
		if err := sys.MkPrivate(h.StDir, h.runDir()); err != nil {
			t.Fatal(err)
		}
		h.input = `{"session_id":"` + sid + `","transcript_path":"` + strings.ReplaceAll(rec, "\\", "\\\\") + `","hook_event_name":"` + event + `"` + more + "}"
		h.parse()
		h.Ev = h.agent().event(h)
		u := h.claudeUsage()
		if u == nil {
			t.Fatalf("%s: no context", event)
		}
		h.modelInfo()
		return strings.TrimSuffix(strings.TrimPrefix(u.context(), `{"used":5010,"win":`), "}")
	}
	check := func(what, got, want string) {
		t.Helper()
		if got != want {
			t.Errorf("%s: %s, want %s", what, got, want)
		}
	}
	const src, est = `,"src":"transcript"`, `,"est":true`
	size := func(n string) string { return `,"context_window":{"context_window_size":` + n + "}" }
	mod := func(body string) {
		t.Helper()
		f := New("claude", "").run("context.claude." + sid + ".json")
		if err := os.WriteFile(f, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		at := time.Now().Add(time.Minute) // after the mark of the model, whatever the clock of the disk
		if err := os.Chtimes(f, at, at); err != nil {
			t.Fatal(err)
		}
	}
	said := func(win, compact string) string {
		return `{"v":1,"sid":"` + sid + `","at":1798500000000,"used":5010,"win":` + win + `,"compact":` + compact + `,"parts":[{"id":"system","tok":3}]}`
	}

	check("not told", run("UserPromptSubmit", ""), "1000000"+src+est)
	// A subagent's event names the subagent's model and window.
	check("a subagent's tool", run("PostToolUse", `,"agent_id":"a1","model":"claude-haiku-4-5"`+size("200000")), "1000000"+src+est)
	check("a turn's end", run("Stop", `,"model":"claude-opus-5-6"`+size("500000")), "500000"+src)
	check("a subagent's tool, once it is known", run("PostToolUse", `,"agent_id":"a1","model":"claude-haiku-4-5"`+size("200000")), "500000"+src)
	check("kept", run("PostCompact", ""), "500000"+src)
	check("kept as a compaction starts the session over", run("SessionStart", `,"source":"compact"`), "500000"+src)
	for _, bad := range []string{"0", "-5", `"x"`, "null", "1.5"} {
		check("no size: "+bad, run("Stop", size(bad)), "500000"+src)
	}

	mod(said("500000", "367000"))
	check("where it compacts", run("Stop", size("500000")), "500000"+src+`,"compact":367000`)
	check("after a compaction", run("SessionStart", `,"source":"compact"`), "500000"+src+`,"compact":367000`)
	h := New("claude", "")
	if u, _ := (claude{}).usedIn()(h, "", sid, rec); u == nil || u.context() != `{"used":5010,"win":500000`+src+`,"compact":367000}` {
		t.Errorf("usage read: %+v", u)
	}
	mod(said("500000", "false"))
	check("turned off", run("Stop", size("500000")), "500000"+src+`,"compact":false`)
	for what, body := range map[string]string{
		"of another window": said("200000", "167000"), "past the window": said("500000", "500001"), "none": said("500000", "0"), "a word": said("500000", `"true"`),
		"not known":             `{"v":1,"sid":"` + sid + `","at":1798500000000,"used":5010,"win":500000,"parts":[]}`,
		"of another session":    strings.Replace(said("500000", "367000"), sid, "0"+sid[1:], 1),
		"of another form":       strings.Replace(said("500000", "367000"), `"v":1`, `"v":2`, 1),
		"no JSON":               "{",
		"in the parts, no more": `{"v":1,"sid":"` + sid + `","at":1798500000000,"used":5010,"win":500000,"parts":[{"compact":367000}]}`,
	} {
		mod(body)
		check("compact "+what, run("Stop", size("500000")), "500000"+src)
	}

	// Another model, or a process of its own: measured anew at the turn's end.
	mod(said("1000000", "367000"))
	check("a switch", run("PostModelSwitch", `,"to_model":"claude-opus-5-5"`), "1000000"+src+est)
	old := time.Now().Add(-time.Hour)
	_ = os.Chtimes(h.run("context.claude."+sid+".json"), old, old)
	check("not measured since", run("UserPromptSubmit", ""), "1000000"+src+est)
	mod(said("1000000", "967000"))
	check("measured since", run("UserPromptSubmit", ""), "1000000"+src+`,"compact":967000`+est)
	check("resumed", run("SessionStart", `,"source":"resume","model":"claude-opus-5-6[1m]"`), "1000000"+src)
}

// The files of our mod in Claude Code go a day after they were written, what it left half made too.
func TestCleanupBreakdown(t *testing.T) {
	askHome(t)
	h := New("claude", "")
	if err := sys.MkPrivate(h.StDir, h.runDir()); err != nil {
		t.Fatal(err)
	}
	const sid = "context.claude.872e63d5-f55f-46fa-93db-a0062d1259fb.json"
	for name, age := range map[string]time.Duration{sid: 23 * time.Hour, sid + ".new-k3x9": 23 * time.Hour,
		"context.claude.old-session.json": 25 * time.Hour, "context.claude.old-session.json.new-k3x9": 25 * time.Hour} {
		at := time.Now().Add(-age)
		if err := os.WriteFile(h.run(name), []byte("{}"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(h.run(name), at, at); err != nil {
			t.Fatal(err)
		}
	}
	h.turnCleanup()
	left, _ := filepath.Glob(h.run("context.claude.*"))
	if len(left) != 2 || filepath.Base(left[0]) != sid || filepath.Base(left[1]) != sid+".new-k3x9" {
		t.Errorf("left %v", left)
	}
}
