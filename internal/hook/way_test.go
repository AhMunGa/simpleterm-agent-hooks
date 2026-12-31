package hook

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/AhMunGa/simpleterm-agent-hooks/internal/jsonx"
	"github.com/AhMunGa/simpleterm-agent-hooks/internal/sys"
	"github.com/AhMunGa/simpleterm-agent-hooks/internal/tabid"
	"github.com/AhMunGa/simpleterm-agent-hooks/internal/ways"
	"github.com/AhMunGa/simpleterm-agent-hooks/internal/wire"
)

// A pane with Copilot CLI in it, as its record and its screen tell of it (1.0.129), and what was typed there.
type copilotStand struct {
	t             *testing.T
	rec           string
	typed         []tabid.Key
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

// A server's tool: its title and what goes into it (1.0.129).
const copTool = `
 ! slow_read: (MCP: probe) · awaiting approval
╭──────────────────────────────────────────────╮
│ slow_read                                    │
│ ──────────────────────────────────────────── │
│ ╭──────────────────────────────────────────╮ │
│ │ {                                        │ │
│ │   "path": "a b",                         │ │
│ │   "seconds": 0                           │ │
│ │ }                                        │ │
│ ╰──────────────────────────────────────────╯ │
│                                              │
│ Do you want to use this tool?                │
│                                              │
│ ❯ 1. Yes                                     │
│   2. Yes, and don't ask again for tool       │
│   3. No, and tell Copilot what to do         │
╰──────────────────────────────────────────────╯
`

func TestCopilotShows(t *testing.T) {
	for _, c := range []struct {
		screen, what, args string
		want               bool
	}{
		{copScreen, copWhat, "", true},
		{copTool, "slow_read", `{"path":"a b","seconds":0}`, true},
		{copTool, "slow_read", `{"path":"a b","seconds":9}`, false},
		{copTool, "other_read", `{"path":"a b","seconds":0}`, false},
		{copScreen, "slow_read", "", false},
		// Nothing is left of these to look for: they are on no screen, whatever it asks.
		{copScreen, "", "", false},
		{copScreen, " \t\n", "", false},
		{copScreen, "│ ╰─╯", "", false},
		{copScreen, "\U0001F600 \U0001F680", "", false},
		{copTool, "\U0001F600", `{"path":"a b","seconds":0}`, false},
		// A Windows console keeps no character beyond U+FFFF.
		{strings.Replace(copScreen, "proj/allow", "proj/\uFFFDallow", 1), strings.Replace(copWhat, "proj/allow", "proj/\U0001F600allow", 1), "", true},
	} {
		if got := copilotShows(c.screen, c.what, c.args); got != c.want {
			t.Errorf("%q %q: %v", c.what, c.args, got)
		}
	}
}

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
	s := &copilotStand{t: t, rec: filepath.Join(t.TempDir(), "events.jsonl"), screen: copScreen, front: true}
	s.add(start("c1"), requested("r1", "c1"))
	was, wasTest := front, sys.Testing
	front, sys.Testing = func(int) bool { return s.front }, true
	t.Cleanup(func() { front, sys.Testing = was, wasTest })
	t.Setenv("SIMPLETERM_HOOK_TEST", "1")
	t.Setenv("SIMPLETERM_HOOK_TEST_PW_SHOWN", "0.1")
	return s, &keyWay{h: h, pid: 7,
		alone: func() bool { return readCopilotCalls(s.rec).alone("r1", "c1") },
		over: func() (bool, bool) {
			how := readCopilotCalls(s.rec).over["r1"]
			return strings.HasPrefix(how, "approved"), how != ""
		},
		asks: func(screen string) bool { return copilotShows(screen, copWhat, "") },
		keys: map[string]tabid.Key{"allow": tabid.KeyOne, "deny": tabid.KeyEsc},
		pane: s}
}

// Screen and Press: it is the pane too.
func (s *copilotStand) Screen() string {
	if s.onRead != nil {
		s.onRead()
	}
	return s.screen
}

func (s *copilotStand) Press(k tabid.Key) error {
	if s.typed = append(s.typed, k); s.onKey != nil {
		s.onKey()
	}
	return nil
}

func (s *copilotStand) keys() (all string) {
	for _, k := range s.typed {
		all += string(k)
	}
	return all
}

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

// A look that falls into the middle of a redraw is no answer: the next one has the request again.
func TestKeyBesideARedraw(t *testing.T) {
	s, k := newCopilotStand(t)
	looks := 0
	s.onRead = func() {
		if looks++; looks == 1 {
			s.screen = strings.SplitAfter(copScreen, "Do you want")[0]
		} else {
			s.screen = copScreen
		}
	}
	s.onKey = func() { s.add(settled("r1", "approved")) }
	if got := k.hand(choice{act: "allow"}); got != handedOver || s.keys() != "1" || looks != 2 {
		t.Errorf("%v, typed %q after %d looks", got, s.keys(), looks)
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

// A request is offered an answer only where it shows what the answer would let happen, in the words of who will do it.
func TestAnswerableShowsItself(t *testing.T) {
	grokOne := func(what string, kv ...string) []jsonx.Line {
		a := ways.GrokAsk{ID: "i1", Kind: ways.Permission, What: what, Fields: map[string]string{}}
		for k := 0; k < len(kv); k += 2 {
			a.Fields[kv[k]] = kv[k+1]
		}
		return grokFacts(a)
	}
	agyOne := func(s string) []jsonx.Line { return jsonx.Facts(s) }
	cop := func(req string) []jsonx.Line {
		return jsonx.Facts(`{"data":{"requestId":"r1","permissionRequest":` + req + `}}`)
	}
	for name, c := range map[string]struct {
		kind  string
		facts []jsonx.Line
		shows map[string]string // nil: no answer is offered
	}{
		"grok, a command of two lines": {"grok_notif", grokOne("shell", "command", "a\nb \"c\""), map[string]string{"req.win": "shell", "req.ask.cmd": `a\nb \"c\"`}},
		"grok, a change": {"grok_notif", grokOne("edit", "path", "/w/a", "before", "x\n", "after", "y\n"),
			map[string]string{"req.win": "edit", "req.ask.path": "/w/a", "req.ask.change.form": "replace", "req.ask.change.old": `x\n`, "req.ask.change.new": `y\n`}},
		"grok, a new file":                  {"grok_notif", grokOne("edit", "path", "/w/a", "after", "y"), map[string]string{"req.ask.change.form": "write", "req.ask.change.content": "y"}},
		"grok, a file to delete is no edit": {"grok_notif", grokOne("delete", "path", "/w/a"), map[string]string{"req.win": "other", "req.tool": "delete_file", "req.ask.text": "/w/a"}},
		"grok, an address":                  {"grok_notif", grokOne("fetch", "url", "https://e.test"), map[string]string{"req.win": "web", "req.ask.url": "https://e.test"}},
		"grok, a search":                    {"grok_notif", grokOne("search", "query", "go"), map[string]string{"req.tool": "web_search", "req.ask.text": "go"}},
		"grok, a server's tool": {"grok_notif", grokOne("mcp", "server", "db", "name", "put", "args", `{"k":"v"}`),
			map[string]string{"req.win": "mcp", "req.ask.server": "db", "req.ask.tool": "put", "req.ask.args": `{\"k\":\"v\"}`}},
		"grok, a server's tool without arguments":  {"grok_notif", grokOne("mcp", "server", "db", "name", "list"), map[string]string{"req.ask.tool": "list", "req.ask.args": "{}"}},
		"grok, a server's tool under another name": {"grok_notif", grokOne("other", "name", "db__put"), nil},
		"copilot, a server's tool": {"cop_notif", cop(`{"kind":"mcp","serverName":"db","toolName":"put","args":{"k":"v"}}`),
			map[string]string{"req.win": "mcp", "req.ask.server": "db", "req.ask.tool": "put", "req.ask.args": `{\"k\":\"v\"}`}},
		"copilot, a server's tool whose arguments are not told": {"cop_notif", cop(`{"kind":"mcp","serverName":"db","toolName":"put"}`), nil},
		"grok, a tool by its title":                             {"grok_notif", grokOne("other", "name", "Goal", "title", "Set a goal"), map[string]string{"req.tool": "Goal", "req.ask.text": "Set a goal"}},
		"grok, nothing but its sentence":                        {"grok_notif", append(jsonx.Facts(`{"message":"Tool permission requested"}`), grokOne("other")...), nil},
		"agy, a command outside its sandbox": {"agy_seen", agyOne(`{"toolCall":{"name":"run_command","args":{"CommandLine":"ls"}},"asks":{"action":"unsandboxed"}}`),
			map[string]string{"req.ask.cmd": "ls", "req.ask.desc": "unsandboxed"}},
		"agy, several edits": {"agy_seen", agyOne(`{"toolCall":{"name":"edit_file","args":{"Path":"/w/a","Edits":[{"Target":"a"},{"Target":"c","Replacement":"d"}]}}}`),
			map[string]string{"req.ask.path": "/w/a", "req.ask.change.old": `a\n…\nc`, "req.ask.change.new": `\n…\nd`}},
		"agy, a tool without a form here": {"agy_seen", agyOne(`{"toolCall":{"name":"schedule","args":{"Prompt":"check","CronExpression":"* * * * *","toolSummary":"x"}}}`),
			map[string]string{"req.tool": "schedule", "req.ask.text": `CronExpression: * * * * *\nPrompt: check`}},
		"agy, a call that says nothing": {"agy_seen", agyOne(`{"toolCall":{"name":"odd"}}`), nil},
		"copilot, a change": {"cop_notif", cop(`{"kind":"write","fileName":"/w/a","diff":"+x\n"}`),
			map[string]string{"req.win": "edit", "req.ask.path": "/w/a", "req.ask.change.text": `+x\n`}},
		"copilot, another kind": {"cop_notif", cop(`{"kind":"memory","toolCallId":"c","fact":"uses Go"}`), map[string]string{"req.ask.text": `fact: uses Go\nkind: memory`}},
		"copilot, no record":    {"cop_notif", jsonx.Facts(`{"message":"Copilot needs you"}`), nil},
	} {
		sp := wire.MakeSpec(c.facts, []wire.Param{{K: "rkind", V: c.kind}, {K: "rid", V: "0123456789abcdef"}, {K: "ntype", V: "permission_prompt"}, {K: "can", V: "allow deny"}})
		wait := "shared"
		if c.shows == nil {
			wait = "none"
		}
		if got := sp.S("req.wait"); got != wait || (sp.S("req.can.0") == "allow") != (c.shows != nil) {
			t.Errorf("%s: wait %s, can %q", name, got, sp.S("req.can.0"))
		}
		for k, v := range c.shows {
			if got := sp.S(k); got != v {
				t.Errorf("%s: %s is %q, want %q", name, k, got, v)
			}
		}
	}
}

// The turn of the session may end while a sub-agent's window stands: that ends no request of the sub-agent's.
func TestTurnEndsBesideASubAgent(t *testing.T) {
	h := &Hook{Agent: "copilot", StDir: t.TempDir(), Sid: "s"}
	if err := os.MkdirAll(h.runDir(), 0o700); err != nil {
		t.Fatal(err)
	}
	h.noteTurn()
	if !h.answeredLocally("", 0, "fp") {
		t.Error("the session's own request stands after its turn")
	}
	h.SubID = "sub-1"
	if h.answeredLocally("", 0, "fp") {
		t.Error("a sub-agent's request ended with its session's turn")
	}
}
