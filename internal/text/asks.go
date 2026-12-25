package text

import (
	"regexp"
	"strings"
	"unicode"
)

const (
	wideQ = "？"
	wideE = "！"
	ideo  = "。"
	fence = "\x60\x60\x60"
)

func prose(s string) string {
	var b strings.Builder
	for {
		p := strings.IndexByte(s, '\\')
		if p < 0 {
			b.WriteString(s)
			return b.String()
		}
		b.WriteString(s[:p])
		if p+1 >= len(s) {
			return b.String()
		}
		c := s[p+1]
		s = s[p+2:]
		switch c {
		case 'n', 'r':
			b.WriteByte('\n')
		case 't':
			b.WriteByte(' ')
		case 'u':
			v := hex4(s)
			if v >= 0 {
				s = s[4:]
			}
			if v < 32 || (v >= 0xD800 && v <= 0xDFFF) {
				b.WriteByte(' ')
			} else {
				b.WriteRune(rune(v))
			}
		default:
			b.WriteByte(c)
		}
	}
}

func hex4(s string) int {
	if len(s) < 4 {
		return -1
	}
	v := 0
	for i := 0; i < 4; i++ {
		d := strings.IndexByte("0123456789abcdef", s[i]|0x20)
		if d < 0 || (s[i] < 'A' && s[i] > '9') || s[i] < '0' {
			return -1
		}
		v = v<<4 | d
	}
	return v
}

var reNumber = regexp.MustCompile("^[0-9]+[.)]?$")

func isWord(c byte) bool { return (c >= '0' && c <= '9') || (c|0x20 >= 'a' && c|0x20 <= 'z') }

// Asks tells whether the last message of a turn (the content of a JSON string) ends with a question mark:
// its last sentence does, fenced code, inline code and table rows left out. The mark alone counts, no word of
// any language, and no question before the last sentence (the user's decision, AhMunGa/simple-term#2237):
// "tell me if you need more" asks for nothing.
func Asks(s string) bool {
	if s == "" {
		return false
	}
	inFence := false
	if k := len(s) - 2000; k > 0 {
		head, rest := s[:k], s[k:]
		if p := strings.Index(rest, "\\n"); p >= 0 {
			head, rest = s[:k+p+2], rest[p+2:]
		}
		inFence = strings.Count(head, fence)%2 == 1
		s = rest
	}
	var b strings.Builder
	for _, l := range strings.Split(prose(s), "\n") {
		if x := strings.TrimLeft(l, " \t"); strings.HasPrefix(x, fence) {
			inFence = !inFence
		} else if !inFence && !strings.HasPrefix(x, "|") {
			b.WriteString(l + "\n")
		}
	}
	t := b.String()
	var ends []string // how each sentence ends
	from, code := 0, false
	add := func(to int, end string) {
		x := strings.Trim(t[from:to], " \t\n")
		from = to
		// A closing quote or bracket, an emoji, a line across: no sentence.
		if strings.ContainsFunc(x, func(r rune) bool { return unicode.IsLetter(r) || unicode.IsDigit(r) }) && !reNumber.MatchString(x) {
			ends = append(ends, end)
		}
	}
	at := func(k int) byte {
		if k < len(t) {
			return t[k]
		}
		return 0
	}
	for i := 0; i < len(t); i++ {
		switch c := t[i]; {
		case c == '\n':
			add(i+1, "")
			code = false
		case c == 0x60:
			code = !code
		// No sentence ends inside inline code; a?.b is not one either.
		case c == '?' || c == '!':
			if !code && !isWord(at(i+1)) &&
				(c != '?' || at(i+1) != '.' || (!isWord(at(i+2)) && at(i+2) != '_' && at(i+2) != '$')) {
				add(i+1, string(c))
			}
		case c == '.':
			if n := at(i + 1); !code && (n == 0 || n == ' ' || n == '\n') {
				add(i+1, ".")
			}
		case c >= 0x80 && i+3 <= len(t):
			if w := t[i : i+3]; w == wideQ || w == wideE || w == ideo {
				i += 2
				add(i+1, w)
			}
		}
	}
	add(len(t), "")
	end := ""
	if len(ends) > 0 {
		end = ends[len(ends)-1]
	}
	return end == "?" || end == wideQ
}
