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
	once := func(s *AlertSet) *AlertSet { s.Once = true; return s }
	agent := "agent | claude-code | v=1"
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
		{"default: the session's lines go, and none comes",
			file("v=1", agent, "claude-code | s0 | tab 3 | none | 1", "claude-code | s1 | tmux %1 | all | 2", "claude-code | s9 | tab 4 | none | 5"),
			AlertEdit{Set: set("claude-code", "s1", "tab 3", "default")}, file("v=1", agent, "claude-code | s9 | tab 4 | none | 5"), true, nil},
		{"default without a line: nothing", file("v=1"), AlertEdit{Set: set("claude-code", "s1", "tab 3", "default")}, file("v=1"), false, nil},
		{"once: the level stays in its line", file("v=1", agent, "claude-code | s1 | tab 3 | none | 7"),
			AlertEdit{Set: once(set("claude-code", "s1", "tab 3", "default"))},
			file("v=1", agent, "claude-code | s1 | tab 3 | none | 1793232000 | once"), true, nil},
		{"once without a level before", file("v=1", agent),
			AlertEdit{Set: once(set("claude-code", "s1", "tab 3", "default"))},
			file("v=1", agent, "claude-code | s1 | tab 3 | default | 1793232000 | once"), true, nil},
		{"once again: from now on", file("v=1", agent, "claude-code | s1 | tab 3 | none | 7 | once"),
			AlertEdit{Set: once(set("claude-code", "s1", "tab 3", "default"))},
			file("v=1", agent, "claude-code | s1 | tab 3 | none | 1793232000 | once"), true, nil},
		{"a level takes once back", file("v=1", agent, "claude-code | s1 | tab 3 | none | 7 | once"),
			AlertEdit{Set: set("claude-code", "s1", "tab 3", "none")}, file("v=1", agent, "claude-code | s1 | tab 3 | none | 1793232000"), true, nil},
		{"default takes once back", file("v=1", agent, "claude-code | s1 | tab 3 | default | 7 | once"),
			AlertEdit{Set: set("claude-code", "s1", "tab 3", "default")}, file("v=1", agent), true, nil},
		{"once with a level", "", AlertEdit{Set: once(set("codex", "s", "tab 1", "all"))}, "", false, ErrAlertsLevel},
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
// line written or an agent line. 203 lines: the line not read, s0 and s1 go.
func TestEditAlertsCaps(t *testing.T) {
	ls := []string{"v=1", "agent\tcodex\tv=1", "not read"}
	for i := range 200 {
		ls = append(ls, "codex\ts"+itoa(int64(i))+"\ttab "+itoa(int64(i))+"\tall\t"+itoa(int64(1000+i)))
	}
	got, changed, err := EditAlerts(strings.Join(ls, "\n")+"\n", AlertEdit{Set: &AlertSet{Agent: "codex", Sid: "new", Marker: "tab x", Level: "none", At: 5}})
	if err != nil || !changed {
		t.Fatal(err, changed)
	}
	out := strings.Split(strings.TrimSuffix(got, "\n"), "\n")
	if len(out) != 201 || out[1] != "agent\tcodex\tv=1" || out[2] != "codex\ts2\ttab 2\tall\t1002" ||
		out[200] != "codex\tnew\ttab x\tnone\t5" || strings.Contains(got, "not read") || strings.Contains(got, "\ts0\t") ||
		strings.Contains(got, "\ts1\t") {
		t.Errorf("%d lines: %q ... %q", len(out), out[:4], out[len(out)-1])
	}
}
