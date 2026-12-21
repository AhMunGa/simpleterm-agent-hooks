package hook

import (
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/AhMunGa/simpleterm-agent-hooks/internal/sys"
)

// The read vectors of SimpleTerm if/hook-conf-vectors#read-vectors.
func TestConfVectors(t *testing.T) {
	b, err := os.ReadFile("../../tests/fixtures/conf/read-vectors.json")
	if err != nil {
		t.Fatal(err)
	}
	var f struct {
		Vectors []struct {
			ID      string
			FileHex string `json:"file_hex"`
			Key     string
			Want    json.RawMessage
			What    string
		}
	}
	if err := json.Unmarshal(b, &f); err != nil || len(f.Vectors) == 0 {
		t.Fatal(err, len(f.Vectors))
	}
	word := func(b bool) string {
		if b {
			return "on"
		}
		return "off"
	}
	for _, v := range f.Vectors {
		raw, err := hex.DecodeString(v.FileHex)
		if err != nil {
			t.Fatal(v.ID, err)
		}
		s := string(raw[:min(len(raw), confWindow)])
		h := &Hook{conf: &s}
		want, got := "", ""
		if json.Unmarshal(v.Want, &want) != nil {
			// done_delay has a default per agent.
			var per map[string]string
			if err := json.Unmarshal(v.Want, &per); err != nil || v.Key != "done_delay" {
				t.Fatal(v.ID, string(v.Want), err)
			}
			for a, w := range per {
				h.Agent = a
				if g := itoa(h.doneDelay()); g != w {
					t.Errorf("%s done_delay of %s: %s, want %s", v.ID, a, g, w)
				}
			}
			continue
		}
		if v.Key == "poll_wait" {
			// No key since 0.19.0: R21-R23 are how an older plugin read it. A long poll is 25 s,
			// whatever the file says.
			if keyOf(v.Key) != nil || h.pollWait() != pollStep {
				t.Errorf("%s poll_wait: a key, or a poll of %d s", v.ID, h.pollWait())
			}
			continue
		}
		switch k := keyOf(v.Key); {
		case k == nil:
			t.Errorf("%s: no reader for key %s (%s)", v.ID, v.Key, v.What)
			continue
		case k.kind == kSecs:
			got = itoa(h.confSecs(v.Key))
		case k.kind == kFlag:
			got = word(h.usageOn())
		case k.kind == kWord:
			got = word(h.confOn(v.Key))
		}
		if got != want {
			t.Errorf("%s %s: %s, want %s (%s)", v.ID, v.Key, got, want, strconv.Quote(s[:min(len(s), 80)]))
		}
		// The whole file read as conf set reads it: the same window.
		if a, b := confVal(string(raw), v.Key), confVal(s, v.Key); a != b {
			t.Errorf("%s %s: %q read whole, %q from the window", v.ID, v.Key, a, b)
		}
	}
}

// What the hooks take of every key when the file says nothing, or more than the app writes: the
// key table is what both the readers and conf set go by.
func TestConfKeys(t *testing.T) {
	empty := ""
	h := &Hook{Agent: "claude", conf: &empty}
	for _, k := range confKeys {
		if k.kind != kSecs {
			continue
		}
		if k.name == "done_delay" {
			if k.def != "" || h.confSecs(k.name) != 3 {
				t.Errorf("done_delay has no default to write: %q %d", k.def, h.confSecs(k.name))
			}
			continue
		}
		if !k.canonical(k.def) || itoa(h.confSecs(k.name)) != k.def {
			t.Errorf("%s: default %q, read %d", k.name, k.def, h.confSecs(k.name))
		}
		big := k.name + "=" + itoa(k.hi+1) + "\n"
		hb := &Hook{Agent: "claude", conf: &big}
		want := k.hi + 1
		if k.cap {
			want = k.hi
		}
		if got := hb.confSecs(k.name); got != want {
			t.Errorf("%s above the app's range: %d, want %d", k.name, got, want)
		}
	}
}

// confNotation is a byte string as the spec's vectors write it: \n LF, \r CR, \t a tab, \\ a
// backslash, \xHH that byte, {c×N} c repeated N times.
func confNotation(t *testing.T, s string) string {
	t.Helper()
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		switch c := s[i]; {
		case c == '\\' && i+1 < len(s):
			i++
			switch s[i] {
			case 'n':
				b.WriteByte('\n')
			case 'r':
				b.WriteByte('\r')
			case 't':
				b.WriteByte('\t')
			case '\\':
				b.WriteByte('\\')
			case 'x':
				n, err := strconv.ParseUint(s[i+1:i+3], 16, 8)
				if err != nil {
					t.Fatalf("%q: %v", s, err)
				}
				b.WriteByte(byte(n))
				i += 2
			default:
				t.Fatalf("%q: escape %q", s, s[i])
			}
		case c == '{':
			end := strings.IndexByte(s[i:], '}')
			ch, count, ok := strings.Cut(s[i+1:i+end], "×")
			n, err := strconv.Atoi(count)
			if end < 0 || !ok || len(ch) != 1 || err != nil {
				t.Fatalf("%q: repeat at %d", s, i)
			}
			b.WriteString(strings.Repeat(ch, n))
			i += end
		default:
			b.WriteByte(c)
		}
	}
	return b.String()
}

type writeVector struct {
	ID, File, Key, Op, Result, Want, What string
	Value                                 *string
}

func writeVectors(t *testing.T) []writeVector {
	t.Helper()
	b, err := os.ReadFile("../../tests/fixtures/conf/write-vectors.json")
	if err != nil {
		t.Fatal(err)
	}
	var f struct{ Vectors []writeVector }
	if err := json.Unmarshal(b, &f); err != nil || len(f.Vectors) != 29 {
		t.Fatal(err, len(f.Vectors))
	}
	return f.Vectors
}

// The write vectors of SimpleTerm if/hook-conf-vectors#write-vectors, W1-W29: what conf set
// writes is what the app wrote, byte for byte.
func TestConfWriteVectors(t *testing.T) {
	for _, v := range writeVectors(t) {
		file := confNotation(t, v.File)
		var got string
		var e *ConfError
		switch v.Op {
		case "set":
			got, e = EditConf(file, map[string]*string{v.Key: v.Value})
		case "reset":
			got, e = EditConf(file, map[string]*string{v.Key: nil})
		case "remove":
			got, e = keyOf(v.Key).remove(file)
			// conf set's reset is the same where the lines can go.
			if r, re := EditConf(file, map[string]*string{v.Key: nil}); r != got || (re == nil) != (e == nil) {
				t.Errorf("%s: reset %q %v, remove %q %v", v.ID, r, re, got, e)
			}
		default:
			t.Fatalf("%s: op %q", v.ID, v.Op)
		}
		switch v.Result {
		case "refused":
			if e == nil || e.Code != "window" || e.Key != v.Key || got != file {
				t.Errorf("%s (%s): not refused: %v %q", v.ID, v.What, e, got)
			}
		case "unchanged":
			if e != nil || got != file {
				t.Errorf("%s (%s): %v %q", v.ID, v.What, e, got)
			}
		case "written":
			if want := confNotation(t, v.Want); e != nil || got != want {
				t.Errorf("%s (%s):\n got %q %v\nwant %q", v.ID, v.What, got, e, want)
			}
		default:
			t.Fatalf("%s: result %q", v.ID, v.Result)
		}
	}
}

func TestConfEdit(t *testing.T) {
	p := func(s string) *string { return &s }
	for _, c := range []struct {
		name, file string
		set        map[string]*string
		want, code string // code: refused, the file as it was
	}{
		{"several keys, in the table's order", "a=1\r\n",
			map[string]*string{"claude_wait": p("90"), "usage": p("0"), "auto_update": p("on")},
			"a=1\r\nusage=0\nclaude_wait=90\nauto_update=on\n", ""},
		{"set and reset at once", "codex_wait=30 # half\nusage_ask=off\n",
			map[string]*string{"codex_wait": nil, "usage_ask": p("on")}, "# half\nusage_ask=on\n", ""},
		{"all or nothing: one refused, none written", "claude_wait=1\n",
			map[string]*string{"claude_wait": p("2"), "agy_wait": p("111")}, "", "invalid-value"},
		{"poll_wait is no key since 0.19.0", "poll_wait=7\n", map[string]*string{"poll_wait": p("25")}, "", "invalid-key"},
		{"a poll_wait line stays as a line the hooks do not read", "poll_wait=7\n",
			map[string]*string{"claude_wait": p("90")}, "poll_wait=7\nclaude_wait=90\n", ""},
		{"a key the file does not have", "", map[string]*string{"claude": p("1")}, "", "invalid-key"},
		{"a key of another case", "", map[string]*string{"CLAUDE_WAIT": p("1")}, "", "invalid-key"},
		{"leading zeros", "", map[string]*string{"claude_wait": p("090")}, "", "invalid-value"},
		{"above the range", "", map[string]*string{"agy_wait": p("111")}, "", "invalid-value"},
		{"a day at most", "", map[string]*string{"done_delay": p("86401")}, "", "invalid-value"},
		{"a word of another case", "", map[string]*string{"usage_ask": p("OFF")}, "", "invalid-value"},
		{"usage is 0 or 1", "", map[string]*string{"usage": p("2")}, "", "invalid-value"},
		{"blanks", "", map[string]*string{"claude_wait": p(" 9")}, "", "invalid-value"},
		{"a line break", "", map[string]*string{"auto_update": p("on\nclaude_wait=0")}, "", "invalid-value"},
		{"done_delay has no default to write", "done_delay=9\n" + strings.Repeat("#", 4080) + "\nask_delay=5\n",
			map[string]*string{"done_delay": nil}, "", "window"},
		{"auto_update is never reset: only a person removes its line", "auto_update=on\n", map[string]*string{"auto_update": nil}, "", "invalid-value"},
		{"all or nothing: a later key that does not fit undoes an earlier one", strings.Repeat("#", 4080) + "\n",
			map[string]*string{"usage": p("0"), "claude_wait": p("90")}, "", "window"},
		{"the earlier key alone fits", strings.Repeat("#", 4080) + "\n",
			map[string]*string{"usage": p("0")}, strings.Repeat("#", 4080) + "\nusage=0\n", ""},
		{"unknown keys and a CP949 comment stay", "# \xc7\xd1\xb1\xdb\r\nfoo = bar\r\nclaude_wait=60\r\n",
			map[string]*string{"claude_wait": p("90")}, "# \xc7\xd1\xb1\xdb\r\nfoo = bar\r\nclaude_wait=90\n", ""},
	} {
		got, e := EditConf(c.file, c.set)
		switch {
		case c.code != "" && (e == nil || e.Code != c.code || got != c.file):
			t.Errorf("%s: %v %q, want %s", c.name, e, got, c.code)
		case c.code == "" && (e != nil || got != c.want):
			t.Errorf("%s: %v %q, want %q", c.name, e, got, c.want)
		}
	}
}

func TestConfValues(t *testing.T) {
	text := "\xef\xbb\xbfclaude_wait = '90' # x\r\nfoo=1\nusage_ask=\nusage_ask=off\npoll_wait=3\nauto_update=yes\n"
	got := ConfValues(text)
	want := map[string]string{"claude_wait": "90", "usage_ask": "", "auto_update": "yes"}
	if len(got) != len(want) {
		t.Errorf("%v", got)
	}
	for k, v := range want {
		if g, ok := got[k]; !ok || g != v {
			t.Errorf("%s: %q %v, want %q", k, g, ok, v)
		}
	}
}

// One long poll is 25 seconds, whatever agent-hook.conf says (poll_wait is no key since 0.19.0); a
// test build takes 1 to 25 from SIMPLETERM_HOOK_TEST_POLL_WAIT, a released one never.
func TestPollWait(t *testing.T) {
	askHome(t)
	h := New("claude", "")
	if err := sys.MkPrivate(h.StDir); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(h.StDir, "agent-hook.conf"), []byte("poll_wait=7\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	was := sys.Testing
	t.Cleanup(func() { sys.Testing = was })
	for _, c := range []struct {
		testing bool
		env     string
		want    int64
	}{
		{false, "", 25}, {false, "3", 25}, {true, "", 25}, {true, "3", 3}, {true, "0", 25}, {true, "26", 25}, {true, "x", 25},
	} {
		sys.Testing = c.testing
		t.Setenv("SIMPLETERM_HOOK_TEST_POLL_WAIT", c.env)
		if got := h.pollWait(); got != c.want {
			t.Errorf("test build %v, %q: %d, want %d", c.testing, c.env, got, c.want)
		}
	}
	if _, ok := Settings()["poll_wait"]; ok {
		t.Error("settings name poll_wait")
	}
}
