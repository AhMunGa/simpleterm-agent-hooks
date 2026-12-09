package usage

import (
	"encoding/base64"
	"encoding/json"
	"regexp"
	"strings"

	"github.com/AhMunGa/simpleterm-agent-hooks/internal/jsonx"
	"github.com/AhMunGa/simpleterm-agent-hooks/internal/sys"
)

var (
	reInt     = regexp.MustCompile("^-?[0-9]{1,15}$")
	reRFC3339 = regexp.MustCompile("^[0-9]{4}-[0-9]{2}-[0-9]{2}T[0-9]{2}:[0-9]{2}:[0-9]{2}([.][0-9]+)?(Z|[+-][0-9]{2}:[0-9]{2})$")
)

func integer(v string) (n int64, ok bool) {
	if !reInt.MatchString(v) {
		return 0, false
	}
	neg := strings.HasPrefix(v, "-")
	for _, c := range strings.TrimPrefix(v, "-") {
		n = n*10 + int64(c-'0')
	}
	if neg {
		n = -n
	}
	return n, true
}

// RefreshDue tells why an ask must not run now, "" when it may (if/usage-ask-refresh#skip): the
// asking process would refresh the agent's sign-in, and one that ends after the server rotated
// the token signs every process of that agent out. Claude Code: less than 10 minutes left; a
// file that cannot be read does not skip. Codex, in this order (its App D25 rule): no readable
// file skips; an API key login never refreshes; less than 10 minutes left skips; without a
// readable expiry, more than 7 days (or an unknown time) since the last refresh skips. The
// values are used here only.
func RefreshDue(agent, file string, now int64) string {
	const due, unknown = "sign-in refresh due", "sign-in state unknown"
	s, err := sys.Head(file, 65537)
	whole := err == nil && len(s) <= 65536 && json.Valid([]byte(s)) && strings.HasPrefix(strings.TrimLeft(s, " \t\r\n"), "{")
	if agent != "codex" {
		if !whole {
			return ""
		}
		if l, ok := jsonx.Map(jsonx.Facts(s))["claudeAiOauth.expiresAt"]; ok && l.T == 'r' {
			if ms, ok := integer(l.V); ok && ms-now*1000 < 600000 {
				return due
			}
		}
		return ""
	}
	if !whole {
		return unknown
	}
	m := jsonx.Map(jsonx.Facts(s))
	if raw := tokens(s); raw == "" || raw == "null" {
		if k := m["OPENAI_API_KEY"]; k.T == 's' && k.V != "" {
			return ""
		}
	}
	if t := m["tokens.access_token"]; t.T == 's' {
		if p := strings.Split(t.V, "."); len(p) == 3 {
			if b, err := base64.RawURLEncoding.DecodeString(p[1]); err == nil && json.Valid(b) {
				if l := jsonx.Map(jsonx.Facts(string(b)))["exp"]; l.T == 'r' {
					if e, ok := integer(l.V); ok {
						if e-now < 600 {
							return due
						}
						return ""
					}
				}
			}
		}
	}
	if l := m["last_refresh"]; l.T == 's' && reRFC3339.MatchString(l.V) {
		if e, ok := Epoch(l.V); ok {
			if now-e > 604800 {
				return due
			}
			return ""
		}
	}
	return unknown
}

// tokens is the raw text of the first top-level tokens value, "" without one.
func tokens(s string) string {
	d := json.NewDecoder(strings.NewReader(s))
	_, _ = d.Token()
	for d.More() {
		k, err := d.Token()
		var v json.RawMessage
		if err != nil || d.Decode(&v) != nil {
			return ""
		}
		if k == "tokens" {
			return string(v)
		}
	}
	return ""
}
