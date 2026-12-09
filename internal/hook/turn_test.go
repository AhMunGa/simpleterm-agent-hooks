package hook

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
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
