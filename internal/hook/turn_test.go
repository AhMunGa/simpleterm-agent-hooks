package hook

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/AhMunGa/simpleterm-agent-hooks/internal/links"
	"github.com/AhMunGa/simpleterm-agent-hooks/internal/sys"
)

func TestGoalActive(t *testing.T) {
	const set, done, call = `{"type":"event_msg","payload":{"type":"thread_goal_updated","goal":{"status":"active"}}}`,
		`{"type":"event_msg","payload":{"type":"thread_goal_updated","goal":{"status":"complete"}}}`,
		`{"type":"response_item","payload":{"type":"function_call","name":"update_goal"}}`
	// Longer than what is kept of a line.
	big := `{"output":"` + strings.Repeat("x", 3<<20) + `"}`
	f := filepath.Join(t.TempDir(), "rollout.jsonl")
	for _, c := range []struct {
		lines []string
		want  bool
	}{
		{nil, false}, {[]string{big, set, big}, true}, {[]string{set, big, done}, false}, {[]string{set, call, big}, false}, {[]string{set, call, set}, true},
	} {
		if err := os.WriteFile(f, []byte(strings.Join(c.lines, "\n")), 0o600); err != nil {
			t.Fatal(err)
		}
		if got := goalActive(f); got != c.want {
			t.Errorf("%d lines: %v, want %v", len(c.lines), got, c.want)
		}
	}
	if goalActive(filepath.Join(t.TempDir(), "none")) {
		t.Error("no file: active")
	}
}

// A revoked link's mark stays while its link file is there, however old: without it the link
// would be used again and its relay answer 410 to every event. With the file gone it goes a
// day later, as the other run files.
func TestCleanupRevoked(t *testing.T) {
	askHome(t)
	h := New("claude", "")
	if err := sys.MkPrivate(h.StDir, h.runDir(), h.linkDir()); err != nil {
		t.Fatal(err)
	}
	live, gone, fresh := strings.Repeat("a1", 16), strings.Repeat("b2", 16), strings.Repeat("c3", 16)
	conf := linkFile(t, h.linkDir(), live, "https://relay.example", false)
	old := time.Now().Add(-48 * time.Hour)
	for _, f := range []string{links.Revoked(h.runDir(), live), links.Revoked(h.runDir(), gone), h.run("stale.x"),
		links.Revoked(h.runDir(), fresh)} {
		if err := os.WriteFile(f, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		if f != links.Revoked(h.runDir(), fresh) {
			if err := os.Chtimes(f, old, old); err != nil {
				t.Fatal(err)
			}
		}
	}
	h.turnCleanup()
	for f, want := range map[string]bool{links.Revoked(h.runDir(), live): true, links.Revoked(h.runDir(), gone): false,
		h.run("stale.x"): false, links.Revoked(h.runDir(), fresh): true} {
		if sys.IsFile(f) != want {
			t.Errorf("%s: kept %v, want %v", filepath.Base(f), !want, want)
		}
	}
	if l, _ := links.Load(conf, h.runDir()); l != nil || len(links.List(h.linkDir(), h.runDir())) != 0 {
		t.Error("the revoked link is used again")
	}
}
