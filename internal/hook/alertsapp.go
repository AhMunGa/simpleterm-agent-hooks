package hook

import (
	"errors"
	"path/filepath"
	"strings"

	"github.com/AhMunGa/simpleterm-agent-hooks/internal/links"
	"github.com/AhMunGa/simpleterm-agent-hooks/internal/wire"
)

// What the app writes to session-alerts (if/session-alerts-file#writing-app), done here for
// simpleterm-hook alerts set: the agent lines it adds, the sessions chosen to alert or turned off,
// and how many of this host may alert. The hooks' own moves are alertRun.

// levelDefault in an edit takes the session's line away; no line has it.
const levelDefault = "default"

// AlertSet is the choice for one session: a level, or with "default" that it has none (its lines
// go).
type AlertSet struct {
	Agent, Sid, Marker, Level string
	At                        int64 // the line's time, seconds
	// Why it was chosen, for the app alone: "hand" (its bell) or "written" (the user wrote to it in
	// the app), and when; "" for none.
	By   string
	ByAt int64
}

// rest is the end of the session's line.
func (s *AlertSet) rest() string {
	if s.By == "" {
		return ""
	}
	return "\t" + s.By + "\t" + itoa(s.ByAt)
}

// AlertEdit is one write of the app's: agent lines to add where they are missing, sessions'
// levels in turn, and how many sessions of this host may alert (nil: as it is).
type AlertEdit struct {
	Agents []string
	Set    []AlertSet
	Places *int
}

// Why EditAlerts refuses an edit.
var (
	ErrAlertsLater   = errors.New("later-format")   // the file is of a later format: never written
	ErrAlertsAgent   = errors.New("invalid-agent")  // not an agent value ([a-z0-9-]{1,32}, not "agent"), or over 32 of them
	ErrAlertsSession = errors.New("invalid-sid")    // neither a session id nor -, or - without a marker (or for opencode)
	ErrAlertsMarker  = errors.New("invalid-marker") // empty, over 300 bytes, a TAB, CR or LF
	ErrAlertsLevel   = errors.New("invalid-level")  // not all, needs-reply, none or default
	ErrAlertsPlaces  = errors.New("invalid-places") // not 0 to maxPlaces, or more sessions than one edit takes
	ErrAlertsBy      = errors.New("invalid-by")     // not hand or written, or a time that is not in seconds
)

// WriteLock is the lock that the hooks' rewrites of session-alerts and the app's writes through
// the program (alerts set, conf set, reinstall set, setup) take: ~/.simpleterm/run/write.lock.
func WriteLock(stDir string) string { return filepath.Join(stDir, "run", "write.lock") }

// maxAlertAgents is how many agent lines one edit may ask for: every agent there is, and room.
// maxAlertSets is how many sessions.
const maxAlertAgents, maxAlertSets = 32, 16

// appAgent tells whether v names an agent in a line of the app's: "agent" and "places" start
// lines of another kind.
func appAgent(v string) bool { return isAgentName(v) && v != "agent" && v != "places" }

// Check tells why the edit cannot be made, nil when it can.
func (e AlertEdit) Check() error {
	if len(e.Agents) > maxAlertAgents {
		return ErrAlertsAgent
	}
	for _, a := range e.Agents {
		if !appAgent(a) {
			return ErrAlertsAgent
		}
	}
	if e.Places != nil && (*e.Places < 0 || *e.Places > maxPlaces) || len(e.Set) > maxAlertSets {
		return ErrAlertsPlaces
	}
	for _, s := range e.Set {
		switch {
		case !appAgent(s.Agent):
			return ErrAlertsAgent
		case s.Sid != "-" && !wire.IsID(s.Sid), s.Sid == "-" && (s.Marker == "-" || s.Agent == "opencode"):
			return ErrAlertsSession
		case s.Marker == "" || len(s.Marker) > 300 || strings.ContainsAny(s.Marker, "\t\r\n"):
			return ErrAlertsMarker
		case s.Level != levelDefault && !links.IsLevel(s.Level):
			return ErrAlertsLevel
		case s.By != "" && s.By != "hand" && s.By != "written", s.ByAt < 0, s.ByAt > 99999999999:
			return ErrAlertsBy
		}
	}
	return nil
}

// EditAlerts makes edit e of the file's text, as the app does (if/session-alerts-file#writing-app).
// For each session in turn:
//
//  1. Nothing is written when the line that #match finds says the same already and no other line
//     would go, nor for a session that is turned off and was only written to: the device where that
//     was done may not know yet that another turned it off.
//  2. Of the session lines that are read, those with the agent and the marker go (whatever their
//     sid; for opencode only those with sid -), and with a known sid those with the agent and sid.
//  3. The session's line comes last, with the level, the time and why it was chosen. Level default
//     writes none.
//
// The agent lines that are missing, of the agents in e.Agents and of the sessions, come before
// them, and the places line is replaced. Then the caps (#caps): lines that are not read go first,
// then the session lines seen longest ago, never a line written now or one of another kind.
//
// A text that is empty or whose first line does not start with v= has no lines and is replaced; a
// later v= is never written (ErrAlertsLater). changed is false when the text stays as it is.
func EditAlerts(text string, e AlertEdit) (out string, changed bool, err error) {
	if err = e.Check(); err != nil {
		return text, false, err
	}
	lines := strings.Split(text, "\n")
	if lines[len(lines)-1] == "" {
		lines = lines[:len(lines)-1]
	}
	fresh := len(lines) == 0 || !strings.HasPrefix(lines[0], "v=")
	if !fresh && lines[0] != "v=1" {
		return text, false, ErrAlertsLater
	}
	var ls []*alertLine
	if !fresh {
		for _, t := range lines[1:] {
			ls = append(ls, readAlertLine(t))
		}
	}
	changed = fresh
	named := map[string]bool{}
	for _, l := range ls {
		if l.named != "" {
			named[l.named] = true
		}
	}
	want := append([]string(nil), e.Agents...)
	for _, s := range e.Set {
		if s.Level != levelDefault {
			want = append(want, s.Agent)
		}
	}
	for _, a := range want {
		if !named[a] {
			named[a], changed = true, true
			ls = append(ls, readAlertLine("agent\t"+a+"\tv=1"))
		}
	}
	if e.Places != nil {
		line := "places\t" + itoa(int64(*e.Places)) + "\tv=1"
		has := false
		for _, l := range ls {
			if l.agent != "places" {
				continue
			}
			if has = has || l.text == line; l.text != line {
				l.gone, changed = true, true
			}
		}
		if !has {
			ls, changed = append(ls, readAlertLine(line)), true
		}
	}
	kept := map[*alertLine]bool{}
	for _, s := range e.Set {
		mine := func(l *alertLine) bool { return l.session && !l.gone && l.agent == s.Agent }
		// Step 1: the line #match finds (by sid, else by marker; the app's rows are never bg).
		var found *alertLine
		if s.Sid != "-" {
			for _, l := range ls {
				if mine(l) && l.sid == s.Sid {
					found = l
				}
			}
		}
		if found == nil && s.Marker != "-" && s.Agent != "opencode" {
			for _, l := range ls {
				if mine(l) && l.mk == s.Marker {
					found = l
				}
			}
		}
		// Step 2: the lines that go.
		var drop []*alertLine
		for _, l := range ls {
			sameMk := s.Marker != "-" && l.mk == s.Marker && (s.Agent != "opencode" || l.sid == "-")
			if mine(l) && (sameMk || (s.Sid != "-" && l.sid == s.Sid)) {
				drop = append(drop, l)
			}
		}
		same := found != nil && (found.sid == s.Sid || found.sid == "-" || s.Sid == "-")
		if found != nil && (same && found.level == "none" && s.By == "written" ||
			found.level == s.Level && found.rest == s.rest() && len(drop) == 1 && drop[0] == found) {
			continue
		}
		for _, l := range drop {
			l.gone, changed = true, true
		}
		// Another device may not know where the session runs: its line does.
		if s.Marker == "-" && found != nil {
			s.Marker = found.mk
		}
		if s.Level != levelDefault {
			l := readAlertLine(strings.Join([]string{s.Agent, s.Sid, s.Marker, s.Level, itoa(s.At)}, "\t") + s.rest())
			ls, kept[l], changed = append(ls, l), true, true
		}
	}
	if !changed {
		return text, false, nil
	}
	// The caps.
	n, size := 0, len("v=1\n")
	for _, l := range ls {
		if !l.gone {
			n++
			size += len(l.text) + 1
		}
	}
	over := func() bool { return n > 200 || size > alertsMax }
	drop := func(l *alertLine) {
		l.gone = true
		n--
		size -= len(l.text) + 1
	}
	for _, l := range ls {
		if !over() {
			break
		}
		if !l.gone && !l.session && l.agent == "" {
			drop(l)
		}
	}
	for over() {
		var o *alertLine
		for _, l := range ls {
			if !l.gone && l.session && !kept[l] && (o == nil || l.at < o.at) {
				o = l
			}
		}
		if o == nil {
			break
		}
		drop(o)
	}
	var b strings.Builder
	b.WriteString("v=1\n")
	for _, l := range ls {
		if !l.gone {
			b.WriteString(l.text + "\n")
		}
	}
	return b.String(), true, nil
}
