package hook

import (
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/AhMunGa/simpleterm-agent-hooks/internal/sys"
)

// --- agent-hook.conf (SimpleTerm if/hook-conf-file) ----------------------------------------
//
// The hooks read the file's first confWindow bytes, a UTF-8 BOM at the start dropped, split at
// LF. A line's key is what is before its first =, the blanks (space, tab) around it taken away,
// compared case-sensitively; a line without =, with an empty key or one that starts with # (a
// comment, # default=540) has none. A key's first line in the window decides. Its value is what
// follows the =, without any CR, from the first # on (a # inside quotes too) and the blanks
// around it, and without one pair of the same quotes around all of it. The file is bytes: a
// comment in another code page is never decoded.
//
// Only the app changes the file, through conf set (EditConf): the line of each key it sets,
// every other byte kept.

// confWindow is how much of agent-hook.conf the hooks read.
const confWindow = 4096

const bom = "\xef\xbb\xbf"

// How a key's value is taken.
const (
	kSecs   = iota // seconds: an integer, [0-9]{1,12} read as decimal (0090 is 90), else the default
	kFlag          // usage: such an integer, 0 is off; anything else is on
	kWord          // usage_ask, usage_ask_codex: off, 0, no or false in any case is off, anything else on
	kAnswer        // auto_update, the app's alone: on or off in any case; anything else is not asked yet
)

// confKey is a key of agent-hook.conf: how the hooks take its value and what conf set writes.
type confKey struct {
	name string
	kind int
	def  string // the canonical default, written by a reset that cannot remove the line; "" none
	hi   int64  // the most seconds conf set writes (the app's range is 0 to hi)
	cap  bool   // the hooks take a larger value as hi
}

// day is the most seconds conf set writes for a key the hooks do not bound (a typo of
// milliseconds is refused).
const day = 86400

// confKeys are the keys of the file (if/hook-conf-file#keys, and relay_cooldown), in the order
// conf set changes them. poll_wait is none since 0.19.0: a long poll is pollStep, and a line of it
// is kept as any line the hooks do not read.
var confKeys = [...]confKey{
	{name: "usage", kind: kFlag, def: "1"},
	{name: "usage_ask", kind: kWord, def: "on"},
	{name: "usage_ask_codex", kind: kWord, def: "on"},
	{name: "claude_wait", def: "540", hi: 540, cap: true},
	{name: "codex_wait", def: "60", hi: 540, cap: true},
	{name: "opencode_wait", def: "540", hi: 540, cap: true},
	{name: "agy_wait", def: "0", hi: 110, cap: true}, // its hook's timeout is 120 s
	{name: "bg_done_after", def: "600", hi: day},
	{name: "codex_goal_check", def: "5", hi: day},
	{name: "done_delay", hi: day}, // 3 on Claude Code and Grok Build, 0 on the others (doneDelay)
	{name: "ask_delay", def: "2", hi: day},
	{name: "relay_cooldown", def: "45", hi: day},
	{name: "auto_update", kind: kAnswer},
}

func keyOf(name string) *confKey {
	for k := range confKeys {
		if confKeys[k].name == name {
			return &confKeys[k]
		}
	}
	return nil
}

// secs is the seconds the hooks take from v, the value as read, def without one.
func (k *confKey) secs(v string, def int64) int64 {
	n, ok := sys.Uint(v)
	switch {
	case !ok:
		return def
	case k.cap && n > k.hi:
		return k.hi
	}
	return n
}

// canonical tells whether conf set writes v for the key: a word, or seconds in the app's range
// written without leading zeros.
func (k *confKey) canonical(v string) bool {
	switch k.kind {
	case kFlag:
		return v == "0" || v == "1"
	case kWord, kAnswer:
		return v == "on" || v == "off"
	}
	n, ok := sys.Uint(v)
	return ok && (v == "0" || v[0] != '0') && n <= k.hi
}

// --- reading ---------------------------------------------------------------------------------

// confLine is a line of the file that starts in the window: from start to end, its LF or the
// end of the file.
type confLine struct{ start, end int }

// confLines are the lines of text that start in the window, after a BOM at the very start.
func confLines(text string) []confLine {
	var out []confLine
	start := bodyStart(text)
	for start < len(text) && start < confWindow {
		end := strings.IndexByte(text[start:], '\n')
		if end < 0 {
			end = len(text)
		} else {
			end += start
		}
		out = append(out, confLine{start, end})
		start = end + 1
	}
	return out
}

// bodyStart is where the lines start: after a BOM at the very start, which the window counts.
func bodyStart(text string) int {
	if strings.HasPrefix(text, bom) {
		return len(bom)
	}
	return 0
}

// kv is the key and the value of line l, read as far as the window goes (a line cut at its
// edge is read cut); ok is false for a line without a key.
func (l confLine) kv(text string) (key, val string, ok bool) {
	k, v, has := strings.Cut(text[l.start:min(l.end, confWindow)], "=")
	k = strings.Trim(k, " \t")
	if !has || k == "" || k[0] == '#' {
		return "", "", false
	}
	v, _, _ = strings.Cut(strings.ReplaceAll(v, "\r", ""), "#")
	v = strings.Trim(v, " \t")
	if n := len(v); n >= 2 && (v[0] == '"' || v[0] == '\'') && v[n-1] == v[0] {
		v = v[1 : n-1]
	}
	return k, v, true
}

// confVal is the value of key in text, "" for none (the default).
func confVal(text, key string) string {
	for _, l := range confLines(text) {
		if k, v, ok := l.kv(text); ok && k == key {
			return v
		}
	}
	return ""
}

// confFirst is the value of every key in the window, from its first line.
func confFirst(text string) map[string]string {
	out := map[string]string{}
	for _, l := range confLines(text) {
		if k, v, ok := l.kv(text); ok {
			if _, seen := out[k]; !seen {
				out[k] = v
			}
		}
	}
	return out
}

// ConfValues are the values as read of the keys of the file that have a line in the window of
// text (the file's bytes); "" is an empty value (state, conf set).
func ConfValues(text string) map[string]string {
	first, out := confFirst(text), map[string]string{}
	for _, k := range confKeys {
		if v, ok := first[k.name]; ok {
			out[k.name] = v
		}
	}
	return out
}

func (h *Hook) confVal(key string) string {
	if h.conf == nil {
		s, _ := sys.Head(filepath.Join(h.StDir, "agent-hook.conf"), confWindow)
		h.conf = &s
	}
	return confVal(*h.conf, key)
}

// confSecs is the seconds of a seconds key.
func (h *Hook) confSecs(name string) int64 {
	if name == "done_delay" {
		return h.doneDelay()
	}
	k := keyOf(name)
	def, _ := sys.Uint(k.def)
	return k.secs(h.confVal(name), def)
}

// waitCap is how long a request of the agent waits for a device (<agent>_wait, 540 seconds at
// most; agy 110).
func (h *Hook) waitCap(agent string) int64 {
	switch agent {
	case "codex", "agy", "opencode":
		return h.confSecs(agent + "_wait")
	}
	return h.confSecs("claude_wait")
}

// pollStep is one long poll's seconds: the most a tunnel or the relay holds a poll before it
// answers pending (if/ssh-tunnel-http#decision), so a decision comes at once and a wait costs the
// fewest requests.
const pollStep = 25

// pollWait is one long poll's seconds: pollStep. A test build (-tags hooktest) takes 1 to 25 from
// SIMPLETERM_HOOK_TEST_POLL_WAIT, also in a run without SIMPLETERM_HOOK_TEST=1: the suite's mock
// relays answer a poll the hook gave up only when it is over, and are waited for at every case's
// end (tests/run_tests.py). A released program never reads it.
func (h *Hook) pollWait() int64 {
	if n, ok := sys.Uint(os.Getenv("SIMPLETERM_HOOK_TEST_POLL_WAIT")); sys.Testing && ok && n >= 1 && n <= pollStep {
		return n
	}
	return pollStep
}

// doneDelay is the seconds a done waits: 3 where a newer event of the session may come within
// moments.
func (h *Hook) doneDelay() int64 {
	def := int64(3)
	switch h.Agent {
	case "codex", "opencode", "copilot", "agy":
		def = 0
	}
	return keyOf("done_delay").secs(h.confVal("done_delay"), def)
}

// usageOn: usage=0 reports no context and limits.
func (h *Hook) usageOn() bool {
	n, ok := sys.Uint(h.confVal("usage"))
	return !ok || n != 0
}

// confOn is a word key (usage_ask, usage_ask_codex): on unless off, 0, no or false.
func (h *Hook) confOn(key string) bool {
	switch strings.ToLower(h.confVal(key)) {
	case "off", "0", "no", "false":
		return false
	}
	return true
}

// --- conf set: the app's change (if/hook-conf-file#writing) ----------------------------------

// ConfError is why conf set refuses a change of key Key: invalid-key (not a key of the file),
// invalid-value (not what the app writes for it) or window (another key's line would move into
// or out of the window, or there is no default to write: done_delay).
type ConfError struct{ Code, Key string }

func (e *ConfError) Error() string { return e.Code + ": " + e.Key }

// CheckConf tells why set cannot be made: each key one of the file's, each value (nil: back to
// the default) canonical, in the app's range. auto_update is never reset: "not asked" is no
// answer the app gives, only a person removes the line (if/hook-conf-file#writing).
func CheckConf(set map[string]*string) *ConfError {
	for _, name := range slices.Sorted(maps.Keys(set)) {
		k, v := keyOf(name), set[name]
		switch {
		case k == nil:
			return &ConfError{"invalid-key", name}
		case v != nil && !k.canonical(*v), v == nil && k.kind == kAnswer:
			return &ConfError{"invalid-value", name}
		}
	}
	return nil
}

// EditConf makes the changes of set to text, the whole file, one key after another in the order
// of confKeys: a value is set (set), nil goes back to the default (reset). Every other byte stays,
// a comment in another code page and other lines' CRLF too. All or nothing: the first change that
// cannot be made is the error, and text is not changed.
func EditConf(text string, set map[string]*string) (string, *ConfError) {
	if e := CheckConf(set); e != nil {
		return text, e
	}
	out := text
	for k := range confKeys {
		v, ok := set[confKeys[k].name]
		if !ok {
			continue
		}
		var e *ConfError
		if v != nil {
			out, e = confKeys[k].set(out, *v)
		} else {
			out, e = confKeys[k].reset(out)
		}
		if e != nil {
			return text, e
		}
	}
	return out, nil
}

// set is text with the key at v: its first line in the window replaced by key=v (a comment of
// that line moved to a line above it), or, with none, a line added at the end where that stays in
// the window, else at the start (after a BOM). The result must read v for the key and the same for
// every other key; a key line cut at the window's edge reads the new value cut, so the line at the
// start is tried then (W17).
func (k *confKey) set(text, v string) (string, *ConfError) {
	line := k.name + "=" + v
	var tries []string
	if ls := k.lines(text); len(ls) > 0 {
		tries = append(tries, replaceLine(text, ls[0], line))
	} else if a := appendLine(text, line); len(a) <= confWindow {
		tries = append(tries, a)
	}
	b := bodyStart(text)
	tries = append(tries, text[:b]+line+"\n"+text[b:])
	for _, next := range tries {
		if keeps(text, next, k.name, &v) {
			return next, nil
		}
	}
	return text, &ConfError{"window", k.name}
}

// reset is text with the key back to its default: every line of it in the window removed, the
// comment of each staying as a line; when that would move another key's line into or out of the
// window, its canonical default on its first line instead (W24).
func (k *confKey) reset(text string) (string, *ConfError) {
	next, e := k.remove(text)
	if e == nil || k.def == "" {
		return next, e
	}
	return k.set(text, k.def)
}

// remove is text without a line of the key in the window, a comment of each staying as a line.
func (k *confKey) remove(text string) (string, *ConfError) {
	next, ls := text, k.lines(text)
	for i := len(ls) - 1; i >= 0; i-- {
		l, rest := ls[i], ""
		if l.end < len(next) {
			rest = next[l.end:] // its LF too
		}
		if c, ok := comment(next, l); ok {
			next = next[:l.start] + c + rest
		} else {
			next = next[:l.start] + strings.TrimPrefix(rest, "\n")
		}
	}
	if !keeps(text, next, k.name, nil) {
		return text, &ConfError{"window", k.name}
	}
	return next, nil
}

// lines are the key's lines in the window.
func (k *confKey) lines(text string) []confLine {
	var out []confLine
	for _, l := range confLines(text) {
		if name, _, ok := l.kv(text); ok && name == k.name {
			out = append(out, l)
		}
	}
	return out
}

// comment is the comment of key line l: from the first # after its =, a CR at its end too.
func comment(text string, l confLine) (string, bool) {
	s := text[l.start:l.end]
	eq := strings.IndexByte(s, '=')
	if h := strings.IndexByte(s[eq+1:], '#'); h >= 0 {
		return s[eq+1+h:], true
	}
	return "", false
}

// replaceLine is text with line l, and its LF, replaced by with and an LF: a comment of l on a
// line above it.
func replaceLine(text string, l confLine, with string) string {
	rest := ""
	if l.end < len(text) {
		rest = text[l.end+1:]
	}
	if c, ok := comment(text, l); ok {
		with = c + "\n" + with
	}
	return text[:l.start] + with + "\n" + rest
}

// appendLine is text with line at its end, after a final LF it lacks.
func appendLine(text, line string) string {
	if len(text) > bodyStart(text) && !strings.HasSuffix(text, "\n") {
		text += "\n"
	}
	return text + line + "\n"
}

// keeps tells whether next reads v for key (nil: no line) and what before read for every other
// key.
func keeps(before, next, key string, v *string) bool {
	a, b := confFirst(before), confFirst(next)
	got, has := b[key]
	if has != (v != nil) || has && got != *v {
		return false
	}
	delete(a, key)
	delete(b, key)
	return maps.Equal(a, b)
}
