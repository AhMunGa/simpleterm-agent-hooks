package hook

import (
	"errors"
	"path/filepath"
	"strings"

	"github.com/AhMunGa/simpleterm-agent-hooks/internal/links"
	"github.com/AhMunGa/simpleterm-agent-hooks/internal/wire"
)

// What the app writes to session-alerts (if/session-alerts-file#writing-app), done here for
// simpleterm-hook alerts set: the agent lines it adds and the level the user chose for a session.
// The hooks' own moves are alertRun.

// AlertSet is what the user chose for one session: a level, or with "default" that it has none of
// its own (its lines go), or with Once too that the end of the work under way is told of, once: the level it
// has now stays in the line and is back after that (if/session-alerts-file#once).
type AlertSet struct {
	Agent, Sid, Marker, Level string
	Once                      bool
	At                        int64 // the line's time, seconds
}

// forgets tells whether the edit leaves the session without a line.
func (s *AlertSet) forgets() bool { return s.Level == levelDefault && !s.Once }

// AlertEdit is one write of the app's: agent lines to add where they are missing, and a session's
// level.
type AlertEdit struct {
	Agents []string
	Set    *AlertSet
}

// Why EditAlerts refuses an edit.
var (
	ErrAlertsLater   = errors.New("later-format")   // the file is of a later format: never written
	ErrAlertsAgent   = errors.New("invalid-agent")  // not an agent value ([a-z0-9-]{1,32}, not "agent"), or over 32 of them
	ErrAlertsSession = errors.New("invalid-sid")    // neither a session id nor -, or - without a marker (or for opencode)
	ErrAlertsMarker  = errors.New("invalid-marker") // empty, over 300 bytes, a TAB, CR or LF
	ErrAlertsLevel   = errors.New("invalid-level")  // not all, needs-reply, none or default, or once with a level
)

// WriteLock is the lock that the hooks' rewrites of session-alerts and the app's writes through
// the program (alerts set, conf set, reinstall set, setup) take: ~/.simpleterm/run/write.lock.
func WriteLock(stDir string) string { return filepath.Join(stDir, "run", "write.lock") }

// maxAlertAgents is how many agent lines one edit may ask for: every agent there is, and room.
const maxAlertAgents = 32

// appAgent tells whether v names an agent in a line of the app's: "agent" starts an agent line.
func appAgent(v string) bool { return isAgentName(v) && v != "agent" }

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
	s := e.Set
	switch {
	case s == nil:
		return nil
	case !appAgent(s.Agent):
		return ErrAlertsAgent
	case s.Sid != "-" && !wire.IsID(s.Sid), s.Sid == "-" && (s.Marker == "-" || s.Agent == "opencode"):
		return ErrAlertsSession
	case s.Marker == "" || len(s.Marker) > 300 || strings.ContainsAny(s.Marker, "\t\r\n"):
		return ErrAlertsMarker
	case s.Level != levelDefault && (s.Once || !links.IsLevel(s.Level)):
		return ErrAlertsLevel
	}
	return nil
}

// EditAlerts makes edit e of the file's text, as the app does (if/session-alerts-file#writing-app):
//
//  1. Nothing is written for the level when the line that #match finds has it already and no
//     other line would go.
//  2. Of the session lines that are read, those with the agent and the marker go (whatever their
//     sid; for opencode only those with sid -), and with a known sid those with the agent and sid.
//  3. The session's line comes last, with the level and the time, and once after them where it was
//     asked; a missing agent line of its agent, and of each agent in e.Agents, is added before it.
//     Level default without once writes none: the session is at each device's level again. With
//     once the line keeps the level of the line that #match finds.
//  4. The caps (#caps): lines that are not read go first, then the session lines seen longest
//     ago, never the line written or an agent line.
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
	if s := e.Set; s != nil && !s.forgets() {
		want = append(want, s.Agent)
	}
	var add []*alertLine
	for _, a := range want {
		if !named[a] {
			named[a] = true
			add = append(add, readAlertLine("agent\t"+a+"\tv=1"))
		}
	}
	var kept *alertLine
	if s := e.Set; s != nil {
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
		level := s.Level
		if s.Once && found != nil {
			level = found.level
		}
		same := found != nil && found.level == level && !s.Once && !found.once && len(drop) == 1 && drop[0] == found
		if !same {
			for _, l := range drop {
				l.gone, changed = true, true
			}
		}
		if !same && !s.forgets() {
			line := strings.Join([]string{s.Agent, s.Sid, s.Marker, level, itoa(s.At)}, "\t")
			if s.Once {
				line += "\tonce"
			}
			kept = readAlertLine(line)
			add = append(add, kept)
		}
	}
	if len(add) == 0 && !changed {
		return text, false, nil
	}
	ls = append(ls, add...)
	// Step 4: the caps.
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
			if !l.gone && l.session && l != kept && (o == nil || l.at < o.at) {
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
