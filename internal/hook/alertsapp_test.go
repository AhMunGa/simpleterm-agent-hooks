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
	set := func(agent, sid, mk, level string) []AlertSet {
		return []AlertSet{{Agent: agent, Sid: sid, Marker: mk, Level: level, At: 1793232000}}
	}
	picked := func(s []AlertSet, at int64) []AlertSet { s[0].Chosen = at; return s }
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
		{"a bell set later on another device stands", file("v=1", agent, "claude-code | s1 | tab 3 | none | 500 | 439"),
			AlertEdit{Set: picked(set("claude-code", "s1", "tab 3", "needs-reply"), 414)},
			file("v=1", agent, "claude-code | s1 | tab 3 | none | 500 | 439"), false, nil},
		{"also one set in the pane, before its session was known",
			file("v=1", agent, "claude-code | s1 | tab 1 | all | 400 | 400", "claude-code | - | tab 3 | none | 500 | 439"),
			AlertEdit{Set: picked(set("claude-code", "s1", "tab 3", "needs-reply"), 414)},
			file("v=1", agent, "claude-code | s1 | tab 1 | all | 400 | 400", "claude-code | - | tab 3 | none | 500 | 439"), false, nil},
		{"of two set at once the one written last stands", file("v=1", agent, "claude-code | s1 | tab 3 | all | 500 | 439"),
			AlertEdit{Set: picked(set("claude-code", "s1", "tab 3", "needs-reply"), 439)},
			file("v=1", agent, "claude-code | s1 | tab 3 | needs-reply | 1793232000 | 439"), true, nil},
		{"one that another conversation had in this pane stands over nothing",
			file("v=1", agent, "claude-code | s0 | tab 3 | none | 500 | 439"),
			AlertEdit{Set: picked(set("claude-code", "s1", "tmux %9", "needs-reply"), 414)},
			file("v=1", agent, "claude-code | s0 | tab 3 | none | 500 | 439", "claude-code | s1 | tmux %9 | needs-reply | 1793232000 | 414"), true, nil},
		{"several at once, with when they were picked",
			file("v=1", agent, "claude-code | s1 | tab 3 | needs-reply | 7 | 5", "claude-code | s2 | tab 4 | needs-reply | 8 | 6"),
			AlertEdit{Set: append(set("claude-code", "s1", "tab 3", "default"), append(picked(set("codex", "c1", "tab 5", "needs-reply"), 9),
				picked(set("claude-code", "s2", "tab 4", "all"), 6)...)...)},
			file("v=1", agent, "agent | codex | v=1", "codex | c1 | tab 5 | needs-reply | 1793232000 | 9",
				"claude-code | s2 | tab 4 | all | 1793232000 | 6"), true, nil},
		{"the same again: nothing", file("v=1", agent, "claude-code | s2 | tab 4 | all | 7 | 6"),
			AlertEdit{Set: picked(set("claude-code", "s2", "tab 4", "all"), 6)},
			file("v=1", agent, "claude-code | s2 | tab 4 | all | 7 | 6"), false, nil},
		{"picked again: a new time", file("v=1", agent, "claude-code | s2 | tab 4 | needs-reply | 7 | 6"),
			AlertEdit{Set: picked(set("claude-code", "s2", "tab 4", "needs-reply"), 9)},
			file("v=1", agent, "claude-code | s2 | tab 4 | needs-reply | 1793232000 | 9"), true, nil},
		{"another session in the pane of one that was turned off", file("v=1", agent, "claude-code | s1 | tab 4 | none | 7 | 6"),
			AlertEdit{Set: picked(set("claude-code", "s2", "tab 4", "needs-reply"), 9)},
			file("v=1", agent, "claude-code | s2 | tab 4 | needs-reply | 1793232000 | 9"), true, nil},
		{"its bell switched on again", file("v=1", agent, "claude-code | s2 | tab 4 | none | 7 | 6"),
			AlertEdit{Set: picked(set("claude-code", "s2", "tab 4", "needs-reply"), 9)},
			file("v=1", agent, "claude-code | s2 | tab 4 | needs-reply | 1793232000 | 9"), true, nil},
		{"a device that knows no pane leaves the one that is known", file("v=1", agent, "claude-code | s2 | tmux %3 | needs-reply | 7 | 6"),
			AlertEdit{Set: picked(set("claude-code", "s2", "-", "all"), 9)},
			file("v=1", agent, "claude-code | s2 | tmux %3 | all | 1793232000 | 9"), true, nil},
		{"and leaves that pane's other session alone",
			file("v=1", agent, "claude-code | s2 | tmux %3 | needs-reply | 7 | 6", "claude-code | s3 | tmux %3 | all | 8 | 7"),
			AlertEdit{Set: picked(set("claude-code", "s2", "-", "none"), 9)},
			file("v=1", agent, "claude-code | s3 | tmux %3 | all | 8 | 7", "claude-code | s2 | tmux %3 | none | 1793232000 | 9"), true, nil},
		{"when it was picked, on a server whose clock is two days behind", "", AlertEdit{Set: picked(set("claude-code", "s2", "tab 4", "all"), 1793232000+2*86400)},
			file("v=1", agent, "claude-code | s2 | tab 4 | all | 1793232000 | 1793404800"), true, nil},
		{"when it was picked, in milliseconds", "", AlertEdit{Set: picked(set("claude-code", "s2", "tab 4", "all"), 1793232000000)}, "", false, ErrAlertsChosen},
		{"more sessions than one edit takes", "", AlertEdit{Set: make([]AlertSet, maxAlertSets+1)}, "", false, ErrAlertsSet},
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
	got, changed, err := EditAlerts(strings.Join(ls, "\n")+"\n", AlertEdit{Set: []AlertSet{{Agent: "codex", Sid: "new", Marker: "tab x", Level: "none", At: 5}}})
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
