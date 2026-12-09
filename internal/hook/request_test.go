package hook

import (
	"context"
	"testing"
	"time"

	"github.com/AhMunGa/simpleterm-agent-hooks/internal/links"
	"github.com/AhMunGa/simpleterm-agent-hooks/internal/sys"
)

// A decision is there, and the agent moved on just before it is printed
// (if/event-decision#validation, check 6): nothing is printed.
func TestLoopTerminalFirst(t *testing.T) {
	d := t.TempDir()
	t.Setenv("HOME", d)
	t.Setenv("USERPROFILE", d)
	for _, moved := range []bool{false, true} {
		h := New("claude", "")
		h.Sid, h.Event = "race", "PermissionRequest"
		if err := sys.MkPrivate(h.StDir, h.runDir()); err != nil {
			t.Fatal(err)
		}
		// The note of the prompt that started this turn does not count.
		if err := sys.Append(h.run("race.res"), itoa(h.Start)+" turn -\n"); err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithCancel(context.Background())
		k := &reqLink{l: &links.Link{ID: "a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1"}, waiting: true}
		k.meta.Can = []string{"allow", "deny"}
		r := &request{h: h, base: h.resNotes(), ctx: ctx, got: make(chan gotVerdict, 1), w: &claudeWindow{h: h}, links: []*reqLink{k},
			deadline: time.Now().Add(20 * time.Second)}
		r.got <- gotVerdict{k, verdict{r: "allow", x: "none"}}
		if moved {
			if err := sys.Append(h.run("race.res"), itoa(h.Start)+" turn -\n"); err != nil {
				t.Fatal(err)
			}
		}
		c, from, out := r.loop()
		cancel()
		if moved && (c.act != "" || from != nil || out != "terminal") {
			t.Errorf("the agent moved on: %+v from %v, %s", c, from, out)
		}
		if !moved && (c.act != "allow" || from != k) {
			t.Errorf("a decision in time: %+v from %v, %s", c, from, out)
		}
	}
}
