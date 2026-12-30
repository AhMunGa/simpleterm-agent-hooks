//go:build !windows

package hook

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/AhMunGa/simpleterm-agent-hooks/internal/jsonx"
	"github.com/AhMunGa/simpleterm-agent-hooks/internal/tabid"
)

// A pane with Copilot CLI in it, as its record and its screen tell of it (1.0.129), and what was typed there.
type copilotStand struct {
	t             *testing.T
	rec, typed    string
	screen        string
	front         bool
	onRead, onKey func()
}

const copScreen = `
 ! allow · awaiting approval
╭──────────────────────────────────────────────╮
│ allow                                        │
│ ╭──────────────────────────────────────────╮ │
│ │ cp /dev/null /private/tmp/stoa/rcz/ra/co │ │
│ │ pilot-zellij/proj/allow                  │ │
│ ╰──────────────────────────────────────────╯ │
│ Do you want to run this command?             │
│                                              │
│ ❯ 1. Yes                                     │
│   2. Yes, and don't ask again                │
│   3. No, and tell Copilot what to do         │
╰──────────────────────────────────────────────╯
`

const copWhat = "cp /dev/null /private/tmp/stoa/rcz/ra/copilot-zellij/proj/allow"

func (s *copilotStand) add(lines ...string) {
	f, err := os.OpenFile(s.rec, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		s.t.Fatal(err)
	}
	_, _ = f.WriteString(strings.Join(lines, "\n") + "\n")
	_ = f.Close()
}

func start(call string) string {
	return `{"type":"tool.execution_start","data":{"toolCallId":"` + call + `","toolName":"bash"}}`
}

func requested(req, call string) string {
	return `{"type":"permission.requested","data":{"requestId":"` + req + `","permissionRequest":{"kind":"shell","toolCallId":"` + call + `"}}}`
}

func settled(req, how string) string {
	return `{"type":"permission.completed","data":{"requestId":"` + req + `","result":{"kind":"` + how + `"}}}`
}

func newCopilotStand(t *testing.T) (*copilotStand, *keyWay) {
	h := &Hook{Agent: "copilot", StDir: t.TempDir()}
	s := &copilotStand{t: t, rec: filepath.Join(t.TempDir(), "events.jsonl"), typed: filepath.Join(t.TempDir(), "typed"), screen: copScreen, front: true}
	s.add(start("c1"), requested("r1", "c1"))
	was := front
	front = func(int) bool { return s.front }
	t.Cleanup(func() { front = was })
	return s, &keyWay{h: h, pid: 7,
		alone: func() bool { return readCopilotCalls(s.rec).alone("r1", "c1") },
		over: func() (bool, bool) {
			how := readCopilotCalls(s.rec).over["r1"]
			return strings.HasPrefix(how, "approved"), how != ""
		},
		asks: func(screen string) bool {
			if s.onRead != nil {
				s.onRead()
			}
			return copilotShows(screen, copWhat)
		},
		keys: map[string]tabid.Key{"allow": tabid.KeyOne, "deny": tabid.KeyEsc},
		pane: &tabid.Typing{Shows: []string{"true"}, Screen: func(string) string { return s.screen }, Press: func(k tabid.Key) []string {
			if s.onKey != nil {
				s.onKey()
			}
			return []string{"sh", "-c", `printf %s "$1" >>"$2"`, "sh", string(k), s.typed}
		}}}
}

func (s *copilotStand) keys() string { b, _ := os.ReadFile(s.typed); return string(b) }

func TestKeyGoesToItsRequest(t *testing.T) {
	for act, c := range map[string]struct{ how, key string }{"allow": {"approved", "1"}, "deny": {"cancelled", "\x1b"}} {
		s, k := newCopilotStand(t)
		s.onKey = func() { s.add(settled("r1", c.how)) }
		if got := k.hand(choice{act: act}); got != handedOver || s.keys() != c.key {
			t.Errorf("%s: %v, typed %q", act, got, s.keys())
		}
		if got := k.hand(choice{act: act}); got != handedLate || s.keys() != c.key {
			t.Errorf("%s again: %v, typed %q", act, got, s.keys())
		}
	}
}

// Whatever is not as the person saw it, no key goes: not one that would only be a letter somewhere.
func TestNoKey(t *testing.T) {
	for name, c := range map[string]struct {
		set  func(s *copilotStand)
		want handed
	}{
		"answered at the terminal":       {func(s *copilotStand) { s.add(settled("r1", "approved")) }, handedLate},
		"cancelled with Esc":             {func(s *copilotStand) { s.add(settled("r1", "cancelled")) }, handedLate},
		"the turn was stopped":           {func(s *copilotStand) { s.add(`{"type":"abort","data":{}}`, settled("r1", "cancelled")) }, handedLate},
		"a second call in the answer":    {func(s *copilotStand) { s.add(start("c2")) }, handedNot},
		"a second request is open":       {func(s *copilotStand) { s.add(start("c2"), requested("r2", "c2")) }, handedNot},
		"the record cannot be read":      {func(s *copilotStand) { _ = os.Remove(s.rec) }, handedNot},
		"a shell has the terminal":       {func(s *copilotStand) { s.front = false }, handedNot},
		"a shell's prompt on the screen": {func(s *copilotStand) { s.screen = "user@host ~ $ " }, handedNot},
		"another command on the screen":  {func(s *copilotStand) { s.screen = strings.Replace(copScreen, "cp /dev/null", "rm -rf /x/y", 1) }, handedNot},
		"words are being typed for No": {func(s *copilotStand) {
			s.screen = strings.Replace(strings.Replace(copScreen, "❯ 1.", "  1.", 1), "  3. No", "❯ 3. No", 1)
		}, handedNot},
		"1 allows more than this once": {func(s *copilotStand) {
			s.screen = strings.Replace(copScreen, "1. Yes  ", "1. Yes, always", 1)
		}, handedNot},
		"a list of the model's own words": {func(s *copilotStand) {
			s.screen = "cp /dev/null /private/tmp/stoa/rcz/ra/copilot-zellij/proj/allow\n 1. Yes\n 2. No\n❯ "
		}, handedNot},
		"it scrolled away": {func(s *copilotStand) { s.screen = strings.SplitAfter(copScreen, "Do you want")[0] }, handedNot},
		// While the pane was read:
		"answered meanwhile": {func(s *copilotStand) { s.onRead = func() { s.add(settled("r1", "approved")) } }, handedLate},
		"another request came meanwhile": {func(s *copilotStand) {
			s.onRead = func() { s.add(settled("r1", "approved"), start("c2"), requested("r2", "c2")) }
		}, handedLate},
		"the shell came to the front": {func(s *copilotStand) { s.onRead = func() { s.front = false } }, handedNot},
	} {
		s, k := newCopilotStand(t)
		c.set(s)
		if got := k.hand(choice{act: "allow"}); got != c.want || s.keys() != "" {
			t.Errorf("%s: %v, want %v, typed %q", name, got, c.want, s.keys())
		}
	}
	s, k := newCopilotStand(t)
	if got := k.hand(choice{act: "deny_reason"}); got != handedNot || s.keys() != "" {
		t.Errorf("a decision without a key: %v, typed %q", got, s.keys())
	}
	if got := strings.Join(k.takes(), " "); got != "allow deny" {
		t.Errorf("takes %q", got)
	}
}

// Somebody was quicker at the terminal, with the other answer: what we typed counts for nothing.
func TestKeyBeaten(t *testing.T) {
	s, k := newCopilotStand(t)
	s.onKey = func() { s.add(settled("r1", "cancelled")) }
	if got := k.hand(choice{act: "allow"}); got != handedLate {
		t.Error(got)
	}
}

// No key is Enter, or holds one.
func TestKeysAreNoEnter(t *testing.T) {
	for _, k := range []tabid.Key{tabid.KeyOne, tabid.KeyEsc} {
		if len(k) != 1 || strings.ContainsAny(string(k), "\r\n") {
			t.Errorf("%q", string(k))
		}
	}
}

// The answers of a decision come in the order of the questions, with the places of what was picked.
func TestWritten(t *testing.T) {
	ext := jsonx.Facts(`{"answers":[{"q":1,"pick":[2,0],"text":"a \"b\""},{"q":0,"pick":[1]}]}`)
	got := written(ext, 2)
	if len(got) != 2 || len(got[0].Picks) != 1 || got[0].Picks[0] != 1 || len(got[1].Picks) != 2 || got[1].Picks[0] != 2 || got[1].Text != `a "b"` {
		t.Errorf("%+v", got)
	}
	if written(ext, 1) != nil {
		t.Error("an answer to a question that was not asked")
	}
	c := choice{act: "deny_reason", reason: `no \"rm\"`}.asChoice()
	if c.Allow || c.Reason != `no "rm"` {
		t.Errorf("%+v", c)
	}
}

// A window that nobody can see any more ends no wait; one that closed does.
func TestBeside(t *testing.T) {
	saw := seeMine
	b := &beside{v: window{misses: 1, look: func(bool) see { return saw }}}
	for _, c := range []struct {
		s    see
		over bool
	}{{seeMine, false}, {seeLost, false}, {seeMaybe, false}, {seeNone, true}, {seeOther, true}} {
		if saw = c.s; (b.answered() != "") != c.over {
			t.Errorf("%v: over %v", c.s, !c.over)
		}
	}
}
