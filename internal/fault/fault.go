// Package fault sorts how an agent's turn failed into kinds a person can act on, the same for
// every agent (SimpleTerm if/error-kinds). The agents only hand over what they have: their own
// names for the error, its HTTP status and its text. The kind is what a name or a status says: what the
// text says is for the person who reads it (if/event-v2#basis).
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

type rules struct{ names, coarse, status map[string]string }

// read is done once per run, and only by a run that ends a turn with an error.
func read(b []byte) rules {
	var t struct {
		Names  map[string][]string `json:"names"`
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
	return r
}

// Told is what an agent says of a failed turn. Names are its own names for the error, the most
// telling first; Status 0 and an empty Text are not told; Reset is a time it gave as a field
// (epoch seconds), 0 for none. Forms are the places where this agent writes a status or a name into
// its text, as groups "status" and "code": nowhere else in it is either looked for.
type Told struct {
	Names  []string
	Status int
	Text   string
	Reset  int64
	Forms  []*regexp.Regexp
}

// Fault is the failed turn as the events carry it: Status and Reset 0 when not known.
type Fault struct {
	Kind   string
	Status int
	Reset  int64
}

// Of sorts what an agent told. now is for a reset told as a duration.
func Of(t Told, now time.Time) Fault {
	r, names := read(table), t.Names
	f := Fault{Status: t.Status}
	if f.Status < 400 || f.Status > 599 {
		f.Status = 0
	}
	for _, re := range t.Forms {
		m := re.FindStringSubmatch(t.Text)
		for k := 1; k < len(m); k++ {
			switch n := re.SubexpNames()[k]; {
			case m[k] == "":
			case n == "code":
				names = append(names[:len(names):len(names)], m[k])
			case n == "status" && f.Status == 0:
				f.Status, _ = strconv.Atoi(m[k])
			}
		}
	}
	f.Kind = r.kind(names, f.Status)
	if f.Kind == Limit {
		f.Reset = reset(t, now)
	}
	return f
}

// kind is what a name says, then the status, then a name that covers several kinds.
func (r rules) kind(names []string, status int) string {
	for _, n := range names {
		if k := r.names[strings.ToLower(n)]; k != "" {
			return k
		}
	}
	if k := r.status[strconv.Itoa(status)]; k != "" {
		return k
	}
	if status >= 500 {
		return r.status["5xx"]
	}
	for _, n := range names {
		if k := r.coarse[strings.ToLower(n)]; k != "" {
			return k
		}
	}
	return Unknown
}

// The fields that agents print with an error: a service's own answer, whole or in part.
var (
	reResetAt    = regexp.MustCompile(`"?resets_at"?: ?([0-9]{10})`)
	reResetStamp = regexp.MustCompile(`quotaResetTimeStamp"?: ?"?([0-9T:.+-]{19,29}Z?)`)
	reResetIn    = regexp.MustCompile(`(?i)(?:resets_in_seconds"?: ?|retryDelay"?: ?"?)([0-9]{1,7})`)
)

// furthest is the latest reset believed: a weekly limit and a day.
const furthest = 8 * 24 * time.Hour

// reset is when a limit ends, from the agent's field or one it printed: a time already past, or
// further than any limit lasts, is none. A time told in a sentence ("resets 3:45pm") stays in the
// text for the person who reads it.
func reset(t Told, now time.Time) int64 {
	at := t.Reset
	if at == 0 {
		at = printed(t.Text, now)
	}
	if at <= now.Unix() || at > now.Add(furthest).Unix() {
		return 0
	}
	return at
}

func printed(s string, now time.Time) int64 {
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
	return 0
}
