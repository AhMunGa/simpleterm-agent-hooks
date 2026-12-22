package jsonx

import (
	"encoding/json"
	"strconv"
	"strings"
	"testing"
	"unicode/utf8"
)

// leaves are the string values of a document by path, as encoding/json reads them.
func leaves(v any, path string, out map[string]string) {
	join := func(k string) string {
		if path == "" {
			return k
		}
		return path + "." + k
	}
	switch x := v.(type) {
	case map[string]any:
		for k, e := range x {
			leaves(e, join(k), out)
		}
	case []any:
		for k, e := range x {
			leaves(e, join(strconv.Itoa(k)), out)
		}
	case string:
		out[path] = x
	}
}

func TestFacts(t *testing.T) {
	const doc = `{"session_id":"s-1","n":12.50,"ok":true,"none":null,"@own":"no","tool_input":{"command":"printf \"a\\n\" \u00e9 \ud83d\ude00","list":[{"k":"v"},"x"]}}`
	m := Map(Facts(doc))
	for p, want := range map[string]Line{
		"session_id": {"session_id", 's', "s-1"}, "n": {"n", 'r', "12.50"}, "ok": {"ok", 'r', "true"}, "none": {"none", 'r', "null"},
		"tool_input.list.0.k": {"tool_input.list.0.k", 's', "v"}, "tool_input.list.1": {"tool_input.list.1", 's', "x"},
	} {
		if m[p] != want {
			t.Errorf("%s: %+v", p, m[p])
		}
	}
	if _, ok := m["@own"]; ok {
		t.Error("a key with @ is taken")
	}
	if v := Decode(m["tool_input.command"].V); v != `printf "a\n" `+string([]rune{0xe9, ' ', 0x1f600}) {
		t.Errorf("command %q", v)
	}
}

// A long key above many values must not be repeated for each of them.
func TestFactsLongPath(t *testing.T) {
	long := strings.Repeat("k", 120000)
	s := `{"a":1,"` + long + `":[` + strings.Repeat("1,", 60000) + `1],"b":{"` + long + `":{"x":[1,2]},"c":"d"},"e":2}`
	n, size := 0, 0
	for _, l := range Facts(s) {
		n++
		size += len(l.P)
	}
	m := Map(Facts(s))
	if n != 3 || size > 100 || m["a"].V != "1" || m["b.c"].V != "d" || m["e"].V != "2" {
		t.Errorf("%d values, %d bytes of paths", n, size)
	}
}

func TestCutMiddle(t *testing.T) {
	for _, c := range []struct {
		in, want   string
		maxU, maxB int
	}{
		{"make all", "make all", 8, 8},
		{strings.Repeat("a", 30) + strings.Repeat("b", 30), strings.Repeat("a", 18) + " … 30 characters … " + strings.Repeat("b", 12), 49, 99},
		{strings.Repeat("가", 60), strings.Repeat("가", 6) + " … 50 characters … " + strings.Repeat("가", 4), 99, 53},
		{strings.Repeat(`\n`, 60), strings.Repeat(`\n`, 6) + " … 50 characters … " + strings.Repeat(`\n`, 4), 29, 99},
	} {
		if got, cut := CutMiddle(c.in, c.maxU, c.maxB); got != c.want || cut != (c.in != c.want) {
			t.Errorf("%q: %q %v, want %q", c.in, got, cut, c.want)
		}
	}
}

// FuzzFacts: no input makes the reader panic, and every string of a valid document reads as
// encoding/json reads it.
func FuzzFacts(f *testing.F) {
	for _, s := range []string{"", "{", `{"a":`, "[1,2", `{"a":{"b":["c",{"d":"\u0041\ud800"}]}}`, `{"a":"\`, "\xff\xfe", `{"a" : "x" , "b":[ ] }`,
		`{"tool_input":{"questions":[{"question":"q"}]}}`} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, s string) {
		facts := Facts(s)
		for _, l := range facts {
			_, _, _, _ = Decode(l.V), Path(l.V), Norm(l.V, true), Notify(l.V, 64, 256)
			if c := Cut(l.V, 10, 40); len(c) > len(l.V) {
				t.Errorf("cut made %q longer", l.V)
			}
			if c, _ := CutMiddle(Norm(l.V, true), 40, 60); len(c) > 60 || !json.Valid([]byte("\""+c+"\"")) {
				t.Errorf("%q cut to %q", l.V, c)
			}
		}
		var doc map[string]any
		if !utf8.ValidString(s) || json.Unmarshal([]byte(s), &doc) != nil || len(s) > 4096 {
			return
		}
		want, m, odd := map[string]string{}, map[string]string{}, false
		for _, l := range facts {
			if _, twice := m[l.P]; twice {
				odd = true
			}
			if l.T == 's' {
				m[l.P] = Decode(l.V)
			}
		}
		leaves(doc, "", want)
		for p, v := range want {
			// (Keys with a dot, an escape or an @, the same path twice: not compared.)
			if g, ok := m[p]; ok && !odd && g != v && Spaces(v) == v {
				t.Errorf("%s: %q, want %q", p, g, v)
			}
		}
	})
}
