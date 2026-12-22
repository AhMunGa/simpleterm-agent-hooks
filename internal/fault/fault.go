// Package fault sorts how an agent's turn failed into kinds a person can act on, the same for
// every agent (SimpleTerm if/error-kinds). The agents only hand over what they have: their own
// words for the error, its HTTP status and its text. The app reads an agent's screen report with
// the same table, kinds.json, so a new agent needs no new branch here or there.
package fault

import (
	_ "embed"
	"encoding/json"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// Kinds. Unknown is what the table does not tell; Crash is the app's own (an agent that ended
// without a word runs no hook).
const (
	Limit   = "limit"
	Auth    = "auth"
	Billing = "billing"
	Service = "service"
	Network = "network"
	Context = "context"
	Config  = "config"
	Unknown = "unknown"
)

//go:embed kinds.json
var table []byte

type word struct {
	kind string
	re   *regexp.Regexp
}

type rules struct {
	names, coarse, status map[string]string
	words                 []word
}

// read is done once per run, and only by a run that ends a turn with an error.
func read(b []byte) rules {
	var t struct {
		Names  map[string][]string `json:"names"`
		Words  [][2]string         `json:"words"`
		Status map[string]string   `json:"status"`
		Coarse map[string][]string `json:"coarse"`
	}
	r := rules{names: map[string]string{}, coarse: map[string]string{}}
	if json.Unmarshal(b, &t) != nil {
		return r
	}
	put := func(to map[string]string, from map[string][]string) {
		for kind, list := range from {
			for _, n := range list {
				to[n] = kind
			}
		}
	}
	put(r.names, t.Names)
	put(r.coarse, t.Coarse)
	r.status = t.Status
	for _, w := range t.Words {
		if re, err := regexp.Compile(w[1]); err == nil {
			r.words = append(r.words, word{w[0], re})
		}
	}
	return r
}

// Told is what an agent says of a failed turn. Names are its own words for the error, the most
// telling first; Status 0 and an empty Text are not told; Reset is a time it gave as a field
// (epoch seconds), 0 for none.
type Told struct {
	Names  []string
	Status int
	Text   string
	Reset  int64
}

// Fault is the failed turn as the events carry it: Status and Reset 0 when not known.
type Fault struct {
	Kind   string
	Status int
	Reset  int64
}

// The status an agent writes into its text: "API Error: 500", "rejected (429)", "status 402",
// "(HTTP 401)", or at the start, "402 Insufficient credits".
var reStatus = regexp.MustCompile(`(?:^|error|status|http|rejected|failed|denied|found|request)[ :(]*([45][0-9][0-9])(?:[^0-9]|$)`)

// Of sorts what an agent told. now is for a reset time told as a duration or a time of day.
func Of(t Told, now time.Time) Fault {
	r, text := read(table), strings.ToLower(t.Text)
	f := Fault{Status: t.Status}
	if f.Status < 400 || f.Status > 599 {
		f.Status = 0
		if m := reStatus.FindStringSubmatch(text); m != nil {
			f.Status, _ = strconv.Atoi(m[1])
		}
	}
	f.Kind = r.kind(t.Names, text, f.Status)
	if f.Kind == Limit {
		f.Reset = reset(t, now)
	}
	return f
}

func (r rules) kind(names []string, text string, status int) string {
	for _, n := range names {
		if k := r.names[strings.ToLower(n)]; k != "" {
			return k
		}
	}
	for _, w := range r.words {
		if w.re.MatchString(text) {
			return w.kind
		}
	}
	if status > 0 {
		if k := r.status[strconv.Itoa(status)]; k != "" {
			return k
		}
		if status >= 500 {
			return r.status["5xx"]
		}
	}
	for _, n := range names {
		if k := r.coarse[strings.ToLower(n)]; k != "" {
			return k
		}
	}
	return Unknown
}

var (
	reResetAt    = regexp.MustCompile(`"?resets_at"?: ?([0-9]{10})`)
	reResetStamp = regexp.MustCompile(`quotaResetTimeStamp"?: ?"?([0-9T:.+-]{19,29}Z?)`)
	reResetIn    = regexp.MustCompile(`(?i)(?:resets_in_seconds"?: ?|retryDelay"?: ?"?)([0-9]{1,7})`)
	reRetryIn    = regexp.MustCompile(`(?i)(?:retry|try again|resets?) in ((?:[0-9]+d ?)?(?:[0-9]+h ?)?(?:[0-9]+m ?)?(?:[0-9]+(?:\.[0-9]+)?s)?)`)
	reResetClock = regexp.MustCompile(`(?i)(?:resets|try again at) (?:at )?(?:([a-z]{3})[a-z]* ([0-9]{1,2})(?:st|nd|rd|th)?,? (?:20[0-9]{2} )?(?:at )?)?([0-9]{1,2})(?::([0-9]{2}))? ?(am|pm)(?: \(([A-Za-z_/+-]+)\))?`)
)

// furthest is the latest reset believed: a weekly limit and a day.
const furthest = 8 * 24 * time.Hour

// reset is when a limit ends, from the agent's field or its text: a time already past, or
// further than any limit lasts, is none.
func reset(t Told, now time.Time) int64 {
	at := t.Reset
	if at == 0 {
		at = resetText(t.Text, now)
	}
	if at <= now.Unix() || at > now.Add(furthest).Unix() {
		return 0
	}
	return at
}

func resetText(s string, now time.Time) int64 {
	if m := reResetAt.FindStringSubmatch(s); m != nil {
		n, _ := strconv.ParseInt(m[1], 10, 64)
		return n
	}
	if m := reResetStamp.FindStringSubmatch(s); m != nil {
		if at, err := time.Parse(time.RFC3339, m[1]); err == nil {
			return at.Unix()
		}
	}
	if m := reResetIn.FindStringSubmatch(s); m != nil {
		n, _ := strconv.ParseInt(m[1], 10, 64)
		return now.Unix() + n
	}
	if m := reRetryIn.FindStringSubmatch(s); m != nil && m[1] != "" {
		if d := duration(m[1]); d > 0 {
			return now.Add(d).Unix()
		}
	}
	if m := reResetClock.FindStringSubmatch(s); m != nil {
		return clock(m, now)
	}
	return 0
}

// duration reads "2h0m0s", "1d 3h", which time.ParseDuration knows but for days and spaces.
func duration(s string) time.Duration {
	s = strings.ToLower(strings.ReplaceAll(s, " ", ""))
	var days time.Duration
	if d, rest, ok := strings.Cut(s, "d"); ok {
		n, _ := strconv.Atoi(d)
		days, s = time.Duration(n)*24*time.Hour, rest
	}
	if s == "" {
		return days
	}
	d, err := time.ParseDuration(s)
	if err != nil {
		return 0
	}
	return days + d
}

// clock is the next time a clock shows what an agent writes. Claude Code: "resets 3:45pm
// (Asia/Seoul)", "resets Dec 24 at 9am"; Codex: "try again at 4:23 AM", "try again at Dec 26th,
// 2026 3:58 AM". Without a zone, or one this machine does not know, it is local time.
func clock(m []string, now time.Time) int64 {
	zone := now.Location()
	if m[6] != "" {
		if z, err := time.LoadLocation(m[6]); err == nil {
			zone = z
		}
	}
	h, _ := strconv.Atoi(m[3])
	min, _ := strconv.Atoi(m[4])
	if h < 1 || h > 12 || min > 59 {
		return 0
	}
	h %= 12
	if strings.EqualFold(m[5], "pm") {
		h += 12
	}
	n := now.In(zone)
	if m[1] == "" {
		at := time.Date(n.Year(), n.Month(), n.Day(), h, min, 0, 0, zone)
		if !at.After(now) {
			at = time.Date(n.Year(), n.Month(), n.Day()+1, h, min, 0, 0, zone)
		}
		return at.Unix()
	}
	mon, err := time.Parse("Jan", strings.ToUpper(m[1][:1])+strings.ToLower(m[1][1:]))
	if err != nil {
		return 0
	}
	day, _ := strconv.Atoi(m[2])
	at := time.Date(n.Year(), mon.Month(), day, h, min, 0, 0, zone)
	if at.Before(now.Add(-24 * time.Hour)) {
		at = time.Date(n.Year()+1, mon.Month(), day, h, min, 0, 0, zone)
	}
	return at.Unix()
}
