// Package jsonx reads and cuts JSON text by bytes. String values stay escaped
// as received: they are embedded again as they are, never decoded and encoded
// (encoding/json would rewrite <, > and & and replace bytes that are not UTF-8).
// A key given twice counts with its first value (SimpleTerm
// if/event-v2-limits#same-key). Truncated input is read as far as it goes.
package jsonx

import (
	"strconv"
	"strings"
	"unicode/utf8"
)

// Line is one value: path ("a.0.b"), type and text. Facts use 's' (string,
// still escaped), 'r' (number, true, false, null) and 'j' (a container's own
// text as the content of a JSON string); specs use 'o', 'a', 's' and 'r'.
type Line struct {
	P string
	T byte
	V string
}

// maxDepth and maxPath bound what is named; deeper values, and those below longer keys, are
// passed over.
const (
	maxDepth = 256
	maxPath  = 2048
)

type level struct {
	arr    bool
	key    string
	expect bool // an object's next string is a key
	index  int
	far    bool // not named
	prefix string
	start  int
}

// walk calls emit for each scalar and closed for each container that ended,
// until one of them returns false.
func walk(s string, emit func(path string, t byte, v string) bool, closed func(path string, start, end int) bool) {
	var st []level
	path := func() string {
		l := &st[len(st)-1]
		k := l.key
		if l.arr {
			k = strconv.Itoa(l.index)
		}
		if len(st) == 1 {
			return k
		}
		return l.prefix + "." + k
	}
	near := func() bool {
		l := &st[len(st)-1]
		return len(st) < maxDepth && !l.far && len(l.prefix)+len(l.key) <= maxPath
	}
	n := len(s)
	for i := 0; i < n; {
		c := s[i]
		switch c {
		case ' ', '\t', '\n', '\r':
			i++
		case ',':
			if len(st) > 0 {
				l := &st[len(st)-1]
				if l.arr {
					l.index++
				} else {
					l.expect = true
				}
			}
			i++
		case ':':
			if len(st) > 0 {
				st[len(st)-1].expect = false
			}
			i++
		case '{', '[':
			p, far := "", false
			if len(st) > 0 {
				if far = !near(); !far {
					p = path()
				}
			}
			st = append(st, level{arr: c == '[', expect: c == '{', far: far, prefix: p, start: i})
			i++
		case '}', ']':
			if len(st) > 0 {
				l := st[len(st)-1]
				st = st[:len(st)-1]
				if closed != nil && len(st) > 0 && !l.far && !closed(l.prefix, l.start, i+1) {
					return
				}
			}
			i++
		case '"':
			j := i + 1
			for j < n && s[j] != '"' {
				if s[j] == '\\' {
					j++
				}
				j++
			}
			if j >= n {
				return
			}
			str := s[i+1 : j]
			i = j + 1
			if len(st) == 0 {
				continue
			}
			if l := &st[len(st)-1]; !l.arr && l.expect {
				l.key = str
				continue
			}
			if near() && !emit(path(), 's', str) {
				return
			}
		default:
			j := i
			for j < n && strings.IndexByte(" \t\r\n,:}]", s[j]) < 0 {
				j++
			}
			if len(st) > 0 && near() && !emit(path(), 'r', s[i:j]) {
				return
			}
			i = j
		}
	}
}

// KV is one wanted value.
type KV struct{ K, V string }

// Get returns the first value of each wanted path, in the document's order.
func Get(s string, want ...string) []KV {
	need := make(map[string]bool, len(want))
	for _, w := range want {
		need[w] = true
	}
	var out []KV
	if len(need) == 0 {
		return nil
	}
	walk(s, func(p string, _ byte, v string) bool {
		if need[p] {
			delete(need, p)
			out = append(out, KV{p, v})
		}
		return len(need) > 0
	}, nil)
	return out
}

// GetMap is Get as a map.
func GetMap(s string, want ...string) map[string]string {
	m := make(map[string]string, len(want))
	for _, kv := range Get(s, want...) {
		m[kv.K] = kv.V
	}
	return m
}

var spans = map[string]bool{"tool_input": true, "tool_input.questions": true, "requested_schema": true,
	"toolCall.args.Arguments": true, "toolInput": true, "toolArgs": true, "metadata.input": true,
	"data.permissionRequest.args": true}

func isSpan(p string) bool {
	if spans[p] {
		return true
	}
	r, ok := strings.CutPrefix(p, "permission_suggestions.")
	return ok && IsDigits(r)
}

const maxFacts = 20000

// Facts lists every scalar of the event, and the text of a few containers. A
// top-level key that starts with @ is left out.
func Facts(s string) []Line {
	var out []Line
	add := func(p string, t byte, v string) bool {
		if len(p) > 0 && p[0] == '@' {
			return true
		}
		if len(out) >= maxFacts {
			return false
		}
		if t == 's' {
			v = Spaces(v)
		}
		out = append(out, Line{p, t, v})
		return true
	}
	walk(s, add, func(p string, a, b int) bool {
		if isSpan(p) {
			return add(p, 'j', Esc(s[a:b]))
		}
		return true
	})
	return out
}

// RawSpan is the text of the container at path, control characters as spaces.
func RawSpan(s, path string) string {
	out := ""
	walk(s, func(string, byte, string) bool { return true }, func(p string, a, b int) bool {
		if p == path {
			out = Spaces(s[a:b])
			return false
		}
		return true
	})
	return out
}

// Map indexes lines by path, the first one of each.
func Map(ls []Line) map[string]Line {
	m := make(map[string]Line, len(ls))
	for _, l := range ls {
		if _, ok := m[l.P]; !ok {
			m[l.P] = l
		}
	}
	return m
}

func isCtrl(c byte) bool { return c < 32 || c == 127 }

// Spaces turns every control character into a space.
func Spaces(s string) string {
	k := 0
	for k < len(s) && !isCtrl(s[k]) {
		k++
	}
	if k == len(s) {
		return s
	}
	b := []byte(s)
	for ; k < len(b); k++ {
		if isCtrl(b[k]) {
			b[k] = ' '
		}
	}
	return string(b)
}

// Esc is raw text as the content of a JSON string: \ and " escaped, control
// characters as spaces.
func Esc(t string) string {
	var b strings.Builder
	b.Grow(len(t) + len(t)/8)
	for i := 0; i < len(t); i++ {
		switch c := t[i]; {
		case isCtrl(c):
			b.WriteByte(' ')
		case c == '\\' || c == '"':
			b.WriteByte('\\')
			b.WriteByte(c)
		default:
			b.WriteByte(c)
		}
	}
	return b.String()
}

// Lines is Esc for a text of several lines: its line breaks and tabs stay.
func Lines(t string) string {
	ls := strings.Split(strings.ReplaceAll(t, "\r\n", "\n"), "\n")
	for k, l := range ls {
		ps := strings.Split(l, "\t")
		for n, p := range ps {
			ps[n] = Esc(p)
		}
		ls[k] = strings.Join(ps, "\\t")
	}
	return strings.Join(ls, "\\n")
}

// hex4 reads four hex digits at s[i:]; -1 when they are not there.
func hex4(s string, i int) int {
	if i+4 > len(s) {
		return -1
	}
	v := 0
	for _, c := range []byte(s[i : i+4]) {
		switch {
		case c >= '0' && c <= '9':
			v = v<<4 | int(c-'0')
		case c >= 'a' && c <= 'f':
			v = v<<4 | int(c-'a'+10)
		case c >= 'A' && c <= 'F':
			v = v<<4 | int(c-'A'+10)
		default:
			return -1
		}
	}
	return v
}

// utf8Len is the length of the well-formed UTF-8 sequence of two bytes or more
// at s[i:]; 0 when there is none (overlong forms, surrogates, past U+10FFFF).
func utf8Len(s string, i int) int {
	c := s[i]
	if c < 0xC2 || c > 0xF4 {
		return 0
	}
	w, lo, hi := 2, byte(0x80), byte(0xBF)
	switch {
	case c >= 0xF0:
		w = 4
		if c == 0xF0 {
			lo = 0x90
		} else if c == 0xF4 {
			hi = 0x8F
		}
	case c >= 0xE0:
		w = 3
		if c == 0xE0 {
			lo = 0xA0
		} else if c == 0xED {
			hi = 0x9F
		}
	}
	if i+w > len(s) || s[i+1] < lo || s[i+1] > hi {
		return 0
	}
	for j := 2; j < w; j++ {
		if s[i+j] < 0x80 || s[i+j] > 0xBF {
			return 0
		}
	}
	return w
}

// Norm normalizes JSON-escaped string content (SimpleTerm
// if/event-v2-limits#shrinking): escapes stay as received; control characters
// and the escapes that stand for them become a space (keepNL keeps \n, \t and
// their long forms); lone surrogates and bytes that are not UTF-8 become a
// space each; a broken escape ends the text.
func Norm(s string, keepNL bool) string {
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); {
		c := s[i]
		switch {
		case c == '\\':
			if i+1 >= len(s) {
				return b.String()
			}
			e := s[i+1]
			switch {
			case e == 'u':
				v := hex4(s, i+2)
				if v < 0 {
					return b.String()
				}
				switch {
				case v >= 0xD800 && v <= 0xDBFF:
					v2 := -1
					if i+8 <= len(s) && s[i+6] == '\\' && s[i+7] == 'u' {
						v2 = hex4(s, i+8)
					}
					if v2 >= 0xDC00 && v2 <= 0xDFFF {
						b.WriteString(s[i : i+12])
						i += 12
						continue
					}
					b.WriteByte(' ')
				case v >= 0xDC00 && v <= 0xDFFF:
					b.WriteByte(' ')
				case keepNL && (v == 10 || v == 9):
					b.WriteString(s[i : i+6])
				case v < 32 || (v >= 127 && v <= 159) || v == 0x2028 || v == 0x2029:
					b.WriteByte(' ')
				default:
					b.WriteString(s[i : i+6])
				}
				i += 6
				continue
			case e == '"' || e == '\\' || e == '/' || (keepNL && (e == 'n' || e == 't')):
				b.WriteString(s[i : i+2])
			default:
				b.WriteByte(' ')
			}
			i += 2
		case c >= 0x80:
			w := utf8Len(s, i)
			if w == 0 || (c == 0xC2 && s[i+1] < 0xA0) {
				b.WriteByte(' ')
				i += max(w, 1)
				continue
			}
			b.WriteString(s[i : i+w])
			i += w
		case isCtrl(c):
			b.WriteByte(' ')
			i++
		default:
			b.WriteByte(c)
			i++
		}
	}
	return b.String()
}

// Cut is the longest start of normalized content with at most maxU units (an
// escape, a surrogate pair or a character is one) and maxB bytes.
func Cut(s string, maxU, maxB int) string {
	if len(s) <= maxB && len(s) <= maxU {
		return s
	}
	i, u := 0, 0
	for i < len(s) {
		step := unitLen(s, i)
		if u+1 > maxU || i+step > maxB || i+step > len(s) {
			break
		}
		i += step
		u++
	}
	return s[:i]
}

// unitLen is the bytes of the unit of normalized content at i.
func unitLen(s string, i int) int {
	switch c := s[i]; {
	case c == '\\':
		if i+1 < len(s) && s[i+1] == 'u' {
			if v := hex4(s, i+2); v >= 0xD800 && v <= 0xDBFF {
				return 12
			}
			return 6
		}
		return 2
	case c >= 0xF0:
		return 4
	case c >= 0xE0:
		return 3
	case c >= 0xC0:
		return 2
	}
	return 1
}

// Gap stands in a text CutMiddle cut, between its start and its end: how many characters are
// left out there.
func Gap(n int) string { return " … " + strconv.Itoa(n) + " characters … " }

// CutMiddle is Cut for a text the user approves: what is over the limits is left out of its
// middle, with a Gap in place, and it tells whether anything was. Three parts of five are the
// start and two the end: the start says what runs and on what, and the end is long enough for the
// last command of a line, which is as much a part of what is approved.
func CutMiddle(s string, maxU, maxB int) (string, bool) {
	if len(Cut(s, maxU, maxB)) == len(s) {
		return s, false
	}
	var at []int
	for i := 0; i < len(s); i += unitLen(s, i) {
		at = append(at, i)
	}
	gap := Gap(len(at))
	u, b := max(maxU-utf8.RuneCountInString(gap), 0), max(maxB-len(gap), 0)
	head := Cut(s, u*3/5, b*3/5)
	from := len(at)
	for u, b = u-u*3/5, b-b*3/5; from > 0 && len(at)-from < u && len(s)-at[from-1] <= b; {
		from--
	}
	tail := ""
	if from < len(at) {
		tail = s[at[from]:]
	}
	left := from
	for i := 0; i < len(head); i += unitLen(head, i) {
		left--
	}
	return head + Gap(left) + tail, true
}

// Trim normalizes escaped content to one line and cuts it.
func Trim(s string, maxU, maxB int) string {
	// No unit is made from more than 12 bytes, so the rest cannot matter.
	if maxU < 1<<20 && len(s) > maxU*12+12 {
		s = s[:maxU*12+12]
	}
	return Cut(Norm(s, false), maxU, maxB)
}

// Base is the last component of an escaped path (/ or \\ as separators).
func Base(s string) string {
	for len(s) > 0 {
		if s[len(s)-1] == '/' {
			s = s[:len(s)-1]
		} else if strings.HasSuffix(s, "\\\\") {
			s = s[:len(s)-2]
		} else {
			break
		}
	}
	p := 0
	for k := 0; k < len(s); k++ {
		if s[k] == '/' {
			p = k + 1
		} else if s[k] == '\\' {
			k++
			if k < len(s) && s[k] == '\\' {
				p = k + 1
			}
		}
	}
	return s[p:]
}

// Text escapes plain text (our own files, arguments) and cuts it.
func Text(t string, maxU, maxB int) string { return Trim(TextAll(t), maxU, maxB) }

// TextAll escapes plain text: control characters are left out.
func TextAll(t string) string {
	var b strings.Builder
	for i := 0; i < len(t); i++ {
		c := t[i]
		if isCtrl(c) {
			continue
		}
		if c == '\\' || c == '"' {
			b.WriteByte('\\')
		}
		b.WriteByte(c)
	}
	return b.String()
}

// Notify is the text of a notification, the same for the terminal (OSC 777)
// and the event: runs of white space and line breaks become one space, other
// control characters and bytes that are not UTF-8 go, ; becomes , and the text
// is cut between characters and not after a space.
func Notify(t string, maxU, maxB int) string {
	if len(t) > 65536 {
		t = t[:65536]
	}
	var b strings.Builder
	u, sp := 0, 0
	for i := 0; i < len(t); {
		c, w := t[i], 1
		unit := ""
		switch {
		case c >= 0x80:
			if w = utf8Len(t, i); w == 0 {
				i++
				continue
			}
			unit = t[i : i+w]
			// NEL, LINE SEPARATOR, PARAGRAPH SEPARATOR
			if unit == "\xc2\x85" || unit == "\xe2\x80\xa8" || unit == "\xe2\x80\xa9" {
				unit = " "
			} else if c == 0xC2 && unit[1] < 0xA0 {
				unit = ""
			}
		case c == ' ' || (c >= 9 && c <= 13):
			unit = " "
		case isCtrl(c):
		case c == ';':
			unit = ","
		default:
			unit = t[i : i+1]
		}
		i += w
		if unit == "" {
			continue
		}
		if unit == " " {
			if u > 0 {
				sp = 1
			}
			continue
		}
		if u+sp+1 > maxU || b.Len()+sp+len(unit) > maxB {
			break
		}
		if sp == 1 {
			b.WriteByte(' ')
			u++
			sp = 0
		}
		b.WriteString(unit)
		u++
	}
	return b.String()
}

// Decode is the UTF-8 text of escaped content; a lone surrogate or a broken
// long escape becomes U+FFFD (the plan fingerprint, SimpleTerm
// if/relay-resolved#vectors).
func Decode(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); {
		if s[i] != '\\' {
			b.WriteByte(s[i])
			i++
			continue
		}
		if i+1 >= len(s) {
			break
		}
		e := s[i+1]
		if e == 'u' {
			c := hex4(s, i+2)
			i = min(i+6, len(s))
			if c >= 0xD800 && c < 0xDC00 && strings.HasPrefix(s[i:], "\\u") {
				if d := hex4(s, i+2); d >= 0xDC00 && d < 0xE000 {
					b.WriteRune(rune(0x10000 + (c-0xD800)<<10 + (d - 0xDC00)))
					i += 6
					continue
				}
			}
			if c < 0 || (c >= 0xD800 && c < 0xE000) {
				c = 0xFFFD
			}
			b.WriteRune(rune(c))
			continue
		}
		i += 2
		switch e {
		case 'n':
			b.WriteByte('\n')
		case 't':
			b.WriteByte('\t')
		case 'r':
			b.WriteByte('\r')
		case 'b':
			b.WriteByte('\b')
		case 'f':
			b.WriteByte('\f')
		case '\\', '"', '/':
			b.WriteByte(e)
		}
	}
	return b.String()
}

// Path is a file path from the hook's input, unescaped; "" when it holds an
// escape of a control character.
func Path(s string) string {
	if s == "null" {
		return ""
	}
	for i := 0; i+1 < len(s); i++ {
		if s[i] != '\\' {
			continue
		}
		i++
		switch e := s[i]; {
		case e == '\\' || e == '/' || e == '"':
		case e == 'u' && hex4(s, i+1) >= 0x20:
		default:
			return ""
		}
	}
	return Decode(s)
}

// Str is the string value of the first "key":" in a JSON line, still escaped.
func Str(s, key string) string {
	p := strings.Index(s, "\""+key+"\":\"")
	if p < 0 {
		return ""
	}
	return StrAt(s, p+len(key)+4)
}

// StrAt is the escaped string content that starts at i, up to its quote.
func StrAt(s string, i int) string {
	j := i
	for j < len(s) && s[j] != '"' {
		if s[j] == '\\' {
			if j+1 >= len(s) {
				break
			}
			j++
		}
		j++
	}
	return s[i:min(j, len(s))]
}

// IsDigits tells whether v is one digit or more.
func IsDigits(v string) bool {
	if v == "" {
		return false
	}
	for i := 0; i < len(v); i++ {
		if v[i] < '0' || v[i] > '9' {
			return false
		}
	}
	return true
}

// IsDec tells whether v is digits with an optional fraction.
func IsDec(v string) bool {
	a, f, ok := strings.Cut(v, ".")
	return IsDigits(a) && (!ok || IsDigits(f))
}
