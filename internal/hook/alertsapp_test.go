package hook

import (
	"errors"
	"strings"
	"testing"
)

// The app's writes of session-alerts (if/session-alerts-file#writing-app). A line here is
// fields joined by " | " for TABs.
func TestEditAlerts(t *testing.T) {
	file := func(ls ...string) string {
		if len(ls) == 0 {
			return ""
		}
		return strings.ReplaceAll(strings.Join(ls, "\n")+"\n", " | ", "\t")
	}
	set := func(agent, sid, mk, level string) *AlertSet {
		return &AlertSet{Agent: agent, Sid: sid, Marker: mk, Level: level, At: 1793232000}
	}
	agent := "agent | claude-code | v=1"
	lv := func(v string) *string { return &v }
	for _, c := range []struct {
		name    string
		before  string
		e       AlertEdit
		after   string
		changed bool
		err     error
	}{
		{"no file: the header and the agent line", "", AlertEdit{Agents: []string{"claude-code"}}, file("v=1", agent), true, nil},
		{"the agent line is there", file("v=1", agent), AlertEdit{Agents: []string{"claude-code"}}, file("v=1", agent), false, nil},
		{"a level, its agent line with it", "", AlertEdit{Set: set("claude-code", "s1", "tab 3", "none")},
			file("v=1", agent, "claude-code | s1 | tab 3 | none | 1793232000"), true, nil},
		{"the pane's other lines go, whatever their sid; the sid's too",
			file("v=1", agent, "claude-code | s0 | tab 3 | all | 1", "claude-code | s1 | tmux %1 | all | 2", "codex | s1 | tab 3 | all | 3",
				"claude-code | - | tab 3 | needs-reply | 4", "claude-code | s9 | tab 4 | all | 5"),
			AlertEdit{Set: set("claude-code", "s1", "tab 3", "none")},
			file("v=1", agent, "codex | s1 | tab 3 | all | 3", "claude-code | s9 | tab 4 | all | 5", "claude-code | s1 | tab 3 | none | 1793232000"), true, nil},
		{"the line found has the level: nothing", file("v=1", agent, "claude-code | s1 | tab 3 | none | 7"),
			AlertEdit{Set: set("claude-code", "s1", "tab 3", "none")}, file("v=1", agent, "claude-code | s1 | tab 3 | none | 7"), false, nil},
		{"the level, but another line would go", file("v=1", agent, "claude-code | s1 | tab 3 | none | 7", "claude-code | s2 | tab 3 | all | 8"),
			AlertEdit{Set: set("claude-code", "s2", "tab 3", "none")},
			file("v=1", agent, "claude-code | s2 | tab 3 | none | 1793232000"), true, nil},
		{"unknown sid: by the marker", file("v=1", agent, "claude-code | s1 | tmux %2 | all | 7"),
			AlertEdit{Set: set("claude-code", "-", "tmux %2", "needs-reply")}, file("v=1", agent, "claude-code | - | tmux %2 | needs-reply | 1793232000"), true, nil},
		{"opencode: only the pane's lines without a sid go",
			file("v=1", "agent | opencode | v=1", "opencode | a | tab 1 | all | 1", "opencode | - | tab 1 | all | 2", "opencode | b | tab 1 | none | 3"),
			AlertEdit{Set: set("opencode", "b", "tab 1", "all")},
			file("v=1", "agent | opencode | v=1", "opencode | a | tab 1 | all | 1", "opencode | b | tab 1 | all | 1793232000"), true, nil},
		{"lines that are not read stay", file("v=1", "a later line | x", agent, "claude-code | s1 | tab 3 | some-level | 1"),
			AlertEdit{Set: set("claude-code", "s1", "tab 3", "all")},
			file("v=1", "a later line | x", agent, "claude-code | s1 | tab 3 | some-level | 1", "claude-code | s1 | tab 3 | all | 1793232000"), true, nil},
		{"a file of no format is replaced", "garbage\n", AlertEdit{Agents: []string{"codex"}}, file("v=1", "agent | codex | v=1"), true, nil},
		{"a later format is never written", "v=2\nx\n", AlertEdit{Agents: []string{"codex"}}, "v=2\nx\n", false, ErrAlertsLater},
		{"an agent of another form", "", AlertEdit{Agents: []string{"Claude"}}, "", false, ErrAlertsAgent},
		{"the word that starts an agent line", "", AlertEdit{Set: set("agent", "s", "tab 1", "all")}, "", false, ErrAlertsAgent},
		{"more agents than there are", "", AlertEdit{Agents: strings.Split(strings.Repeat("a,", 32)+"a", ",")}, "", false, ErrAlertsAgent},
		{"no sid and no marker", "", AlertEdit{Set: set("codex", "-", "-", "all")}, "", false, ErrAlertsSession},
		{"opencode without a sid", "", AlertEdit{Set: set("opencode", "-", "tab 1", "all")}, "", false, ErrAlertsSession},
		{"a sid of another form", "", AlertEdit{Set: set("codex", "a b", "tab 1", "all")}, "", false, ErrAlertsSession},
		{"a marker with a TAB", "", AlertEdit{Set: set("codex", "s", "tab\t1", "all")}, "", false, ErrAlertsMarker},
		{"a level of another name", "", AlertEdit{Set: set("codex", "s", "tab 1", "some")}, "", false, ErrAlertsLevel},
		// The default line: one, right after the header; the app's write replaces every line of its kind.
		{"a default: right after the header", file("v=1", agent), AlertEdit{Default: lv("none")}, file("v=1", "default | none", agent), true, nil},
		{"no file: the header and the default", "", AlertEdit{Default: lv("all")}, file("v=1", "default | all"), true, nil},
		{"the default it has: nothing", file("v=1", agent, "default | all"), AlertEdit{Default: lv("all")}, file("v=1", agent, "default | all"), false, nil},
		{"another default: replaced, first", file("v=1", agent, "default | all", "claude-code | s1 | tab 3 | none | 7"), AlertEdit{Default: lv("needs-reply")},
			file("v=1", "default | needs-reply", agent, "claude-code | s1 | tab 3 | none | 7"), true, nil},
		{"two default lines, or one not read: every one goes", file("v=1", "default | none", agent, "default | all", "default | loud"),
			AlertEdit{Default: lv("all")}, file("v=1", "default | all", agent), true, nil},
		{"null: the default line goes", file("v=1", "default | none", agent, "default | x | y"), AlertEdit{Default: lv("")}, file("v=1", agent), true, nil},
		{"null without a default line: nothing", file("v=1", agent), AlertEdit{Default: lv("")}, file("v=1", agent), false, nil},
		{"a default with a level and agents at once", file("v=1"), AlertEdit{Agents: []string{"codex"}, Set: set("claude-code", "s1", "tab 3", "all"), Default: lv("none")},
			file("v=1", "default | none", "agent | codex | v=1", agent, "claude-code | s1 | tab 3 | all | 1793232000"), true, nil},
		{"a default of another name", "", AlertEdit{Default: lv("loud")}, "", false, ErrAlertsDefault},
		{"a default in another case", "", AlertEdit{Default: lv("All")}, "", false, ErrAlertsDefault},
		{"the word that starts the default line is no agent", "", AlertEdit{Agents: []string{"default"}}, "", false, ErrAlertsAgent},
		{"a later format: no default written", "v=2\n", AlertEdit{Default: lv("none")}, "v=2\n", false, ErrAlertsLater},
	} {
		t.Run(c.name, func(t *testing.T) {
			got, changed, err := EditAlerts(c.before, c.e)
			if !errors.Is(err, c.err) || changed != c.changed || (err == nil && got != c.after) {
				t.Errorf("got %q %v %v\nwant %q %v %v", got, changed, err, c.after, c.changed, c.err)
			}
		})
	}
}

// The caps: 200 lines after the header; lines not read go first, then the oldest, never the
// line written, an agent line or the default line. 204 lines: the line not read, s0, s1 and s2 go.
func TestEditAlertsCaps(t *testing.T) {
	ls := []string{"v=1", "default\tnone", "agent\tcodex\tv=1", "not read"}
	for i := range 200 {
		ls = append(ls, "codex\ts"+itoa(int64(i))+"\ttab "+itoa(int64(i))+"\tall\t"+itoa(int64(1000+i)))
	}
	got, changed, err := EditAlerts(strings.Join(ls, "\n")+"\n", AlertEdit{Set: &AlertSet{Agent: "codex", Sid: "new", Marker: "tab x", Level: "none", At: 5}})
	if err != nil || !changed {
		t.Fatal(err, changed)
	}
	out := strings.Split(strings.TrimSuffix(got, "\n"), "\n")
	if len(out) != 201 || out[1] != "default\tnone" || out[2] != "agent\tcodex\tv=1" || out[3] != "codex\ts3\ttab 3\tall\t1003" ||
		out[200] != "codex\tnew\ttab x\tnone\t5" || strings.Contains(got, "not read") || strings.Contains(got, "\ts0\t") ||
		strings.Contains(got, "\ts1\t") || strings.Contains(got, "\ts2\t") {
		t.Errorf("%d lines: %q ... %q", len(out), out[:4], out[len(out)-1])
	}
}

// The hooks' own rewrites (a move, the cleanup, the caps) keep the default line, and it is read
// where it is: the last one that is read counts.
func TestAlertRunDefault(t *testing.T) {
	text := "v=1\nagent\tclaude-code\tv=1\ndefault\tnone\nclaude-code\t-\ttab 3\tall\t100\n"
	out := alertRun(alertIn{text: text, agent: "claude-code", sid: "s1", mk: "tab 3", now: 200, move: true})
	if out.def != "none" || out.level != "all" || !out.changed || !strings.Contains(out.text, "\ndefault\tnone\n") ||
		!strings.Contains(out.text, "claude-code\ts1\ttab 3\tall\t200\n") {
		t.Errorf("a move: %+v", out)
	}
	// The cleanup at a session start, past the caps: the default line stays, as an agent line does.
	ls := []string{"v=1", "default\tall", "agent\tcodex\tv=1"}
	for i := range 210 {
		ls = append(ls, "codex\ts"+itoa(int64(i))+"\ttab "+itoa(int64(i))+"\tall\t"+itoa(int64(1000+i)))
	}
	out = alertRun(alertIn{text: strings.Join(ls, "\n") + "\n", agent: "codex", sid: "s209", mk: "tab 209", now: 100000, refresh: true})
	if !out.changed || !strings.HasPrefix(out.text, "v=1\ndefault\tall\nagent\tcodex\tv=1\n") || strings.Count(out.text, "\n") != 201 {
		t.Errorf("the caps took the default line: %d lines, %q", strings.Count(out.text, "\n"), out.text[:min(len(out.text), 60)])
	}
	for _, c := range []struct {
		text string
		cut  bool
		want string
	}{
		{"v=1\ndefault\tnone\n", false, "none"},
		{"v=1\ndefault\tnone\ndefault\tall\n", false, "all"},
		{"v=1\ndefault\tall\ndefault\tnone", true, "all"}, // the last line, cut at 64 KiB, is not read
		{"v=1\ndefault\tall\ndefault\tnone", false, "none"},
		{"v=2\ndefault\tall\n", false, ""},
		{"default\tall\n", false, ""},
		{"", false, ""},
	} {
		if got := AlertsDefault(c.text, c.cut); got != c.want {
			t.Errorf("%q cut %v: %q, want %q", c.text, c.cut, got, c.want)
		}
	}
}
