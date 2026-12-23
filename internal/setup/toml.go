package setup

import "strings"

// toml reads the values of a TOML file that setup needs: every key as its path joined by \x00,
// with the raw text of its value. Inline tables are opened. Anything odd ends the reading of
// that line only: the file is the agent's.
func toml(s string) map[string]string {
	out := map[string]string{}
	p := &tomlReader{s: s, out: out}
	var table []string
	for p.i < len(p.s) {
		p.blank(true)
		if p.i >= len(p.s) {
			break
		}
		if p.s[p.i] == '[' {
			array := strings.HasPrefix(p.s[p.i:], "[[")
			p.i++
			if array {
				p.i++
			}
			if k, ok := p.key(); ok {
				table = k
			} else {
				table = []string{"\x01"}
			}
			p.line()
			continue
		}
		p.pair(table, 0)
		p.line()
	}
	return out
}

type tomlReader struct {
	s   string
	i   int
	out map[string]string
}

func (p *tomlReader) blank(lines bool) {
	for p.i < len(p.s) {
		switch c := p.s[p.i]; {
		case c == ' ' || c == '\t' || (lines && (c == '\n' || c == '\r')):
			p.i++
		case c == '#' && lines:
			p.line()
		default:
			return
		}
	}
}

func (p *tomlReader) line() {
	if k := strings.IndexByte(p.s[p.i:], '\n'); k >= 0 {
		p.i += k + 1
	} else {
		p.i = len(p.s)
	}
}

// text reads a quoted string of one line.
func (p *tomlReader) text() (string, bool) {
	q := p.s[p.i]
	var b strings.Builder
	for p.i++; p.i < len(p.s); p.i++ {
		c := p.s[p.i]
		switch {
		case c == q:
			p.i++
			return b.String(), true
		case c == '\n':
			return "", false
		case c == '\\' && q == '"' && p.i+1 < len(p.s):
			p.i++
			b.WriteByte(p.s[p.i])
		default:
			b.WriteByte(c)
		}
	}
	return "", false
}

func (p *tomlReader) key() (parts []string, ok bool) {
	for {
		p.blank(false)
		if p.i >= len(p.s) {
			return nil, false
		}
		if c := p.s[p.i]; c == '"' || c == '\'' {
			t, ok := p.text()
			if !ok {
				return nil, false
			}
			parts = append(parts, t)
		} else {
			k := p.i
			for k < len(p.s) && (p.s[k] == '_' || p.s[k] == '-' || (p.s[k]|0x20 >= 'a' && p.s[k]|0x20 <= 'z') || (p.s[k] >= '0' && p.s[k] <= '9')) {
				k++
			}
			if k == p.i {
				return nil, false
			}
			parts = append(parts, p.s[p.i:k])
			p.i = k
		}
		p.blank(false)
		if p.i >= len(p.s) || p.s[p.i] != '.' {
			return parts, true
		}
		p.i++
	}
}

func (p *tomlReader) pair(table []string, depth int) bool {
	k, ok := p.key()
	if !ok || p.i >= len(p.s) || p.s[p.i] != '=' {
		return false
	}
	p.i++
	p.blank(false)
	path := append(table[:len(table):len(table)], k...)
	if p.i < len(p.s) && p.s[p.i] == '{' && depth < 4 {
		p.i++
		for p.i < len(p.s) {
			p.blank(true)
			if p.i >= len(p.s) {
				return false
			}
			if c := p.s[p.i]; c == '}' {
				p.i++
				return true
			} else if c == ',' {
				p.i++
				continue
			}
			if !p.pair(path, depth+1) {
				return false
			}
		}
		return false
	}
	from := p.i
	if !p.value(depth > 0) {
		return false
	}
	name := strings.Join(path, "\x00")
	if _, twice := p.out[name]; !twice {
		p.out[name] = strings.TrimSpace(p.s[from:p.i])
	}
	return true
}

// value moves past one value.
func (p *tomlReader) value(inline bool) bool {
	depth := 0
	for p.i < len(p.s) {
		switch c := p.s[p.i]; {
		case strings.HasPrefix(p.s[p.i:], "\"\"\"") || strings.HasPrefix(p.s[p.i:], "'''"):
			q := p.s[p.i : p.i+3]
			k := strings.Index(p.s[p.i+3:], q)
			if k < 0 {
				p.i = len(p.s)
				return false
			}
			p.i += k + 6
		case c == '"' || c == '\'':
			if _, ok := p.text(); !ok {
				return false
			}
		case c == '[' || c == '{':
			depth++
			p.i++
		case depth > 0 && (c == ']' || c == '}'):
			depth--
			p.i++
		case depth > 0 && c == '#':
			p.line()
		case depth == 0 && (c == '\n' || c == '#' || (inline && (c == ',' || c == '}'))):
			return true
		default:
			p.i++
		}
	}
	return depth == 0
}

// tomlStr is a string value, "" when the value is something else.
func tomlStr(v string) string {
	if v == "" || (v[0] != '"' && v[0] != '\'') {
		return ""
	}
	t, _ := (&tomlReader{s: v}).text()
	return t
}

// tomlList are the strings of an array.
func tomlList(v string) (out []string) {
	p := &tomlReader{s: v}
	for p.i < len(p.s) {
		if c := p.s[p.i]; c == '"' || c == '\'' {
			t, ok := p.text()
			if !ok {
				return out
			}
			out = append(out, t)
		} else if c == '#' {
			p.line()
		} else {
			p.i++
		}
	}
	return out
}
