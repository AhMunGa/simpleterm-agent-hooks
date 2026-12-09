package text

import (
	"regexp"
	"strings"
)

// Endings of a Korean request or question, and English asks. A request ending after a
// word of notice ("wait a moment", "for your reference") asks for nothing.
var (
	koAsks = []string{"까요", "니까", "하시겠어요", "주세요", "주시겠어요", "주실래요", "나요", "인가요", "바랍니다", "할래요", "부탁드립니다"}
	koReq  = map[string]bool{"주세요": true, "바랍니다": true, "부탁드립니다": true}
	koFYI  = []string{"기다", "참고", "참조", "양해", "이해", "감안", "유의"}
	koHon  = []string{"주시기", "하시기", "시기"}
	enAsks = []string{"should i", "shall i", "would you like", "do you want", "let me know which", "let me know whether",
		"want me to", "please confirm", "please choose", "please select", "please tell me"}
	closers = []string{"」", "』", "”", "’", "）", "？", "！", "。"}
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

type sentence struct{ s, end string }

var reNumber = regexp.MustCompile("^[0-9]+[.)]?$")

func isWord(c byte) bool { return (c >= '0' && c <= '9') || (c|0x20 >= 'a' && c|0x20 <= 'z') }

// Asks tells whether the last message of a turn (the content of a JSON string) asks the
// user something. Only its last two sentences count, fenced code left out. One asks when
// it ends with a question mark, a Korean request or question ending, or contains an
// English ask. A wrong guess costs one extra alert, or the answer to come with the final
// report.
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
		if strings.HasPrefix(strings.TrimLeft(l, " \t"), fence) {
			inFence = !inFence
		} else if !inFence {
			b.WriteString(l + "\n")
		}
	}
	t := b.String()
	var all []sentence
	from, line, code := 0, 0, false
	add := func(to int, end string) {
		x := strings.Trim(t[from:to], " \t\n")
		from = to
		for i := 0; i < len(x); i++ {
			if isWord(x[i]) || x[i] >= 0x80 {
				if !reNumber.MatchString(x) {
					all = append(all, sentence{x, end})
				}
				return
			}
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
			line, code = i+1, false
		case c == 0x60:
			code = !code
		// No sentence ends inside inline code or in a table row; a?.b is not one either.
		case c == '?' || c == '!':
			if !code && !strings.HasPrefix(strings.TrimLeft(t[line:i+1], " \t"), "|") && !isWord(at(i+1)) &&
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
	for k := len(all) - 1; k >= 0 && k >= len(all)-2; k-- {
		if all[k].asks() {
			return true
		}
	}
	return false
}

// core is the sentence without trailing space, markup, quotes and punctuation.
func core(s string) string {
again:
	for s != "" {
		if strings.IndexByte(" \t\n*_\x60\"')]}>.,;:!?", s[len(s)-1]) >= 0 {
			s = s[:len(s)-1]
			continue
		}
		for _, c := range closers {
			if strings.HasSuffix(s, c) {
				s = s[:len(s)-len(c)]
				continue again
			}
		}
		break
	}
	return s
}

func (x sentence) asks() bool {
	if x.end == "?" || x.end == wideQ {
		return true
	}
	c := core(x.s)
	for _, k := range koAsks {
		if r, ok := strings.CutSuffix(c, k); ok && (!koReq[k] || !notice(r)) {
			return true
		}
	}
	l := " " + lower(c) + " "
	for _, e := range enAsks {
		if p := strings.Index(l, " "+e+" "); p >= 0 && (p < 6 || l[p-6:p] != "if you") {
			return true
		}
	}
	return false
}

// notice: the word before the ending (past a polite form) starts with one of koFYI.
func notice(s string) bool {
	s = strings.TrimRight(s, " ")
	for _, p := range koHon {
		if r, ok := strings.CutSuffix(s, p); ok {
			s = r
			break
		}
	}
	f := strings.Fields(s)
	if len(f) == 0 {
		return false
	}
	for _, p := range koFYI {
		if strings.HasPrefix(f[len(f)-1], p) {
			return true
		}
	}
	return false
}
