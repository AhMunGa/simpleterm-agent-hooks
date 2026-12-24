package hook

import (
	"cmp"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/AhMunGa/simpleterm-agent-hooks/internal/links"
	"github.com/AhMunGa/simpleterm-agent-hooks/internal/sys"
	"github.com/AhMunGa/simpleterm-agent-hooks/internal/wire"
)

// ~/.simpleterm/session-alerts holds the level (all, needs-reply, none) of the agent
// sessions the user picked by their bell or turned off; the app writes it (if/session-alerts-file, if/session-alerts-hook). The level decides only
// what goes to relay links; tunnels get every event, and every state carries the level and
// what it kept back. A failed read or write never fails the hook: it goes on with what it
// read, else as with no line. A session without a line: level (seats.go).

const alertsMax = 65536

type alertState struct {
	Synced bool
	Sid    string // "": not known
	Mk     string // the session's marker, "-": none
	Bg     bool
	Found  string // the level of its line, "-": none
	At     int64  // when the user set that by its bell, 0: never
	Lines  []Bell
}

// Bell is a session that may alert, or a line of the file (exported fields: a job carries the run, gob-encoded).
type Bell struct {
	Agent, Sid, Marker, Level string
	At                        int64  // when the user picked it by its bell, 0: never
	Spoke                     int64  // when a person last spoke to it, 0: never
	Lives                     bool   // it is known to (living)
	Seat                      string // its number for the relays, "": it does not live, or this host can keep none (salt)
}

type alertLine struct {
	text                  string
	session               bool
	agent, sid, mk, level string // agent is "agent" for a line of that kind
	named                 string // an agent line that is read: its agent
	at                    int64
	atText, rest          string
	gone                  bool
}

// readAlertLine reads one line after the header (if/session-alerts-file#fields): a session
// line, an agent line, or a line that is not read (session false, agent "").
func readAlertLine(t string) *alertLine {
	l := &alertLine{text: t}
	f := strings.Split(t, "\t")
	if f[0] == "agent" {
		if len(f) == 3 && f[2] == "v=1" && isAgentName(f[1]) {
			l.named = f[1]
		}
		// Kept as a line of its own kind, not one a cap may take first.
		l.agent = "agent"
		return l
	}
	if len(f) < 5 || len(t) > 511 || !isAgentName(f[0]) || !wire.IsID(f[1]) ||
		f[2] == "" || len(f[2]) > 300 || strings.Contains(f[2], "\r") || (f[1] == "-" && f[2] == "-") ||
		!links.IsLevel(f[3]) {
		return l
	}
	at, ok := sys.Uint(f[4])
	if !ok {
		return l
	}
	l.session, l.agent, l.sid, l.mk, l.level, l.at, l.atText = true, f[0], f[1], f[2], f[3], at, f[4]
	if len(f) > 5 {
		l.rest = "\t" + strings.Join(f[5:], "\t")
	}
	return l
}

func (l *alertLine) write() {
	l.text = strings.Join([]string{l.agent, l.sid, l.mk, l.level, l.atText}, "\t") + l.rest
}

// bell is the line for bells.
func (l *alertLine) bell() Bell {
	return Bell{Agent: l.agent, Sid: l.sid, Marker: l.mk, Level: l.level, At: l.picked()}
}

// picked is when the user set the line's bell. One that does not say it was set when it was written.
func (l *alertLine) picked() int64 {
	if f := strings.Split(l.rest, "\t"); len(f) > 1 {
		if at, ok := sys.Uint(f[1]); ok {
			return at
		}
	}
	return l.at
}

// pick gives the line the level and the time of another one's bell; further fields stay.
func (l *alertLine) pick(of *alertLine) {
	at, f := of.picked(), strings.Split(l.rest, "\t")
	l.level = of.level
	if len(f) > 1 {
		f[1] = itoa(at)
		l.rest = strings.Join(f, "\t")
	} else {
		l.rest = "\t" + itoa(at)
	}
}

func (l *alertLine) touch(now int64) { l.at, l.atText = now, itoa(now) }

func isAgentName(v string) bool {
	for i := 0; i < len(v); i++ {
		if c := v[i]; (c < 'a' || c > 'z') && (c < '0' || c > '9') && c != '-' {
			return false
		}
	}
	return v != "" && len(v) <= 32
}

type alertIn struct {
	text                 string // the file's first 64 KiB
	cut                  bool   // its last line is cut by that edge
	agent, sid, mk       string
	bg                   bool
	now                  int64
	move, clean, refresh bool
	norec                map[[2]string]bool // old lines without a session record
}

type alertOut struct {
	use     string // yes, no, later (a newer format)
	level   string // of the session's line, "-": none
	at      int64  // when that was picked, 0: there is none
	lines   []Bell
	changed bool
	olds    [][2]string
	text    string
}

// alertRun finds the session's line (if/session-alerts-file#match), makes the moves
// of if/session-alerts-hook#states, the refresh, the cleanup and the caps.
func alertRun(in alertIn) (out alertOut) {
	lines := strings.Split(in.text, "\n")
	if lines[len(lines)-1] == "" {
		lines = lines[:len(lines)-1]
	}
	out = alertOut{use: "no", level: "-"}
	if len(lines) == 0 || lines[0] != "v=1" {
		if len(lines) > 0 && strings.HasPrefix(lines[0], "v=") {
			out.use = "later"
		}
		return out
	}
	out.use = "yes"
	lines = lines[1:]
	if in.cut && len(lines) > 0 {
		lines = lines[:len(lines)-1]
	}
	ls := make([]*alertLine, 0, len(lines)+1)
	for _, t := range lines {
		ls = append(ls, readAlertLine(t))
	}
	// The session lines as they are when the run is over, moved or not.
	defer func() {
		for _, l := range ls {
			if l.session && !l.gone {
				out.lines = append(out.lines, l.bell())
			}
		}
	}()
	mine := func(l *alertLine) bool { return l.session && l.agent == in.agent }
	tied := in.mk != "-" && !servedApp(in.agent) && !in.bg
	s, next, pane := -1, -1, -1
	if in.sid != "" {
		for i, l := range ls {
			if mine(l) && l.sid == in.sid {
				s = i
			}
		}
	}
	if tied {
		for i, l := range ls {
			if !mine(l) || l.mk != in.mk {
				continue
			}
			if s < 0 {
				pane = i
			} else if ls[s].mk != in.mk && l.sid == "-" && laterPick(l.picked(), i, ls[s].picked(), s) &&
				(next < 0 || laterPick(l.picked(), i, ls[next].picked(), next)) {
				next = i
			}
		}
	}
	if i := cmp.Or(next+1, s+1, pane+1) - 1; i >= 0 {
		out.level, out.at = ls[i].level, ls[i].picked()
	}
	var kept *alertLine // the session's line after a change: no cap takes it
	again := func(i int) int {
		c := *ls[i]
		c.write()
		ls[i].gone = true
		ls = append(ls, &c)
		kept, out.changed = &c, true
		return len(ls) - 1
	}
	if in.move && in.sid != "" && tied {
		switch {
		case s < 0 && pane >= 0:
			ls[pane].sid = in.sid
			ls[pane].touch(in.now)
			s = again(pane)
		case s >= 0 && ls[s].mk != in.mk:
			ls[s].mk = in.mk
			if next >= 0 {
				ls[s].pick(ls[next])
				ls[next].gone = true
			}
			s = again(s)
		case s >= 0:
			for _, l := range ls[s+1:] {
				if mine(l) && l.mk == in.mk {
					s = again(s)
					break
				}
			}
		}
	}
	if in.refresh && s >= 0 && in.now-ls[s].at > 86400 {
		ls[s].touch(in.now)
		ls[s].write()
		kept, out.changed = ls[s], true
	}
	var old []*alertLine
	for _, l := range ls {
		if l.session && !l.gone && l != kept && in.now-l.at > 604800 {
			old = append(old, l)
			if l.sid != "-" {
				out.olds = append(out.olds, [2]string{l.agent, l.sid})
			}
		}
	}
	if out.changed || in.clean {
		for _, l := range old {
			if l.sid == "-" || in.norec[[2]string{l.agent, l.sid}] {
				l.gone, out.changed = true, true
			}
		}
	}
	if !out.changed {
		return out
	}
	// The caps: 200 lines, 64 KiB. Lines that cannot be read go first, then the
	// sessions seen longest ago.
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
	out.text = b.String()
	return out
}

func (h *Hook) alertFile() string { return filepath.Join(h.StDir, "session-alerts") }
func (h *Hook) skipDir() string   { return filepath.Join(h.StDir, "relay-skip") }

// recName is the file name of a session id (if/session-record#files).
func recName(sid string) string {
	if strings.Contains(sid, ":") {
		return wire.Sha256(sid)[:32]
	}
	return sid
}

// alertMarker is the session's marker (if/session-alerts-file#marker), from the
// values the hook sends.
func (h *Hook) alertMarker() string {
	if m := sys.TestEnv("ALMK"); m != "" {
		return m
	}
	t, mk := h.tab(), "-"
	switch t.Mux {
	case "tmux":
		if t.Pane == "" || t.MSock == "" {
			break
		}
		dir, name := "", t.MSock
		if k := strings.LastIndexByte(t.MSock, '/'); k >= 0 {
			dir, name = t.MSock[:k], t.MSock[k+1:]
		}
		if r, ok := strings.CutPrefix(dir, "/run/user/"); ok {
			if u, _, _ := strings.Cut(r, "/"); dir == "/run/user/"+u+"/tmux-"+u {
				name = "run:" + name
			}
		}
		mk = "tmux " + t.Pane
		if name != "default" && name != "run:default" {
			mk += " " + name
		}
	case "herdr", "zellij", "orca":
		if t.Pane == "" {
			break
		}
		mk = t.Mux + " " + t.Pane
		if t.MSess != "" {
			mk += " " + t.MSess
		}
	case "":
		if t.St == "a" && t.Tm != "" {
			mk = "tab " + t.Tm
		}
	}
	if len(mk) > 300 || strings.ContainsAny(mk, "\t\r\n") {
		return "-"
	}
	return mk
}

// alertLockWait is how long a hook waits for the lock of the writers of session-alerts: an app's
// write holds it for milliseconds.
const alertLockWait = 300 * time.Millisecond

// alertLevel reads the file for this session and, with move, clean or refresh,
// writes what changed.
func (h *Hook) alertLevel(move, clean, refresh bool) {
	f := h.alertFile()
	if !h.alertPass(f, move, clean, refresh, false) {
		return
	}
	// A change: once more under the lock that the app's writes take too (alerts set), from the
	// file as it is then, so that neither loses the other's change. Without the lock nothing is
	// written: the level is the one just found, and the session's next event makes the move (its
	// next start the cleanup).
	unlock, err := sys.Lock(WriteLock(h.StDir), alertLockWait)
	if err != nil {
		h.log("alerts not-written")
		return
	}
	defer unlock()
	h.alertPass(f, move, clean, refresh, true)
}

// alertPass reads the file for this session and sets the level. It tells whether a change is
// due, and with write makes it.
func (h *Hook) alertPass(f string, move, clean, refresh, write bool) bool {
	h.Al.Found, h.Al.At, h.Al.Lines = "-", 0, nil
	size := sys.Size(f)
	if size < 0 {
		return false
	}
	text, err := sys.Head(f, alertsMax)
	if err != nil {
		h.log("alerts read-failed")
		return false
	}
	// Written only when it is a plain file within the limit
	// (if/session-alerts-hook#writing).
	if st, err := sys.Lstat(f); err != nil || !st.Mode().IsRegular() || size > alertsMax {
		move, clean, refresh = false, false, false
	}
	in := alertIn{text: text, cut: size > alertsMax && !strings.HasSuffix(text, "\n"), agent: h.App, sid: h.Al.Sid,
		mk: h.Al.Mk, bg: h.Al.Bg, now: h.Now, move: move, clean: clean, refresh: refresh}
	out := alertRun(in)
	h.Al.Found, h.Al.At, h.Al.Lines = out.level, out.at, out.lines
	if !out.changed && !clean {
		return false
	}
	// Old lines go only without a session record: once more with those.
	for _, o := range out.olds {
		b := filepath.Join(h.StDir, "sessions", o[0], recName(o[1]))
		if !sys.IsFile(b+".json") && !sys.IsFile(b+".beat") {
			if in.norec == nil {
				in.norec = map[[2]string]bool{}
			}
			in.norec[o] = true
		}
	}
	if in.norec != nil {
		out = alertRun(in)
	}
	if !out.changed || !write {
		return out.changed
	}
	if sys.Replace(f, out.text, 0o600) != nil {
		h.log("alerts write-failed")
	}
	return true
}

func (h *Hook) starts() bool { return h.Ev == evStart }

// alertSync, once a run and before a level is read: the moves of
// if/session-alerts-hook#continuity, the refresh, and at a session start the cleanup.
func (h *Hook) alertSync() {
	if h.Al.Synced {
		return
	}
	h.Al.Synced = true
	h.Al.Mk = h.alertMarker()
	move, refresh, clean := !h.agent().served() && !h.Al.Bg && h.Al.Sid != "", true, false
	switch h.Ev {
	case evStart:
		clean = true
	case evPrompt: // a resume: its .ended goes
	case evEnd:
		move, refresh = false, false
	default:
		if h.Al.Sid != "" && sys.IsFile(filepath.Join(h.StDir, "sessions", h.App, recName(h.Al.Sid)+".ended")) {
			move, refresh = false, false
		}
	}
	h.alertLevel(move, clean, refresh)
	if clean {
		ds, _ := os.ReadDir(h.skipDir())
		for _, d := range ds {
			if d.IsDir() {
				removeOld(filepath.Join(h.skipDir(), d.Name()), "", 7*24*time.Hour)
			}
		}
		removeOld(h.runDir(), "alh.", time.Hour)
	}
}

// removeOld removes the plain files of a folder whose name starts with prefix and
// that have not changed for age.
func removeOld(dir, prefix string, age time.Duration) {
	es, _ := os.ReadDir(dir)
	for _, e := range es {
		if !e.Type().IsRegular() || !strings.HasPrefix(e.Name(), prefix) {
			continue
		}
		if st, err := e.Info(); err == nil && time.Since(st.ModTime()) > age {
			_ = sys.Remove(filepath.Join(dir, e.Name()))
		}
	}
}

// alertEarly moves the session's line at every event, before the event is handled
// and whether or not anything is sent.
func (h *Hook) alertEarly() {
	if h.RawSid == "" || (!sys.IsFile(h.alertFile()) && !h.starts()) {
		return
	}
	h.alertSession()
	h.alertSync()
}

// alertSession names the session whose line counts: a sub-agent's is its session's.
func (h *Hook) alertSession() {
	s := h.RawSid
	if wire.IsID(h.SubParSession) && wire.IsID(s) {
		s = h.SubParSession
	}
	if wire.IsID(s) {
		h.Al.Sid = s
	}
	h.Al.Bg = h.inBackground()
}

// alertCounts is what the level kept back of this session: done, error, info.
func (h *Hook) alertCounts() (c [3]int64, ok bool) {
	if h.Al.Sid == "" {
		return c, false
	}
	s, err := sys.Head(filepath.Join(h.skipDir(), h.App, recName(h.Al.Sid)), 64)
	if os.IsNotExist(err) {
		return c, true
	}
	f := strings.Fields(s)
	if err != nil || len(f) != 3 {
		return c, false
	}
	for k, v := range f {
		if c[k], ok = sys.Uint(v); !ok || len(v) > 6 {
			return c, false
		}
	}
	return c, true
}

// alertParams are a state's alerts (the level the session alerts at), bells (every session of this host that may alert,
// for the app's list) and alerts_skipped (if/event-v2-turn#state-alerts).
func (h *Hook) alertParams() []wire.Param {
	h.common()
	h.alertLevel(false, false, false)
	ps := at(at(nil, "alerts", h.level()), "bells", strings.Join(bellTexts(h.bells()), "\n"))
	if c, ok := h.alertCounts(); ok {
		ps = at(ps, "askip", itoa(c[0])+" "+itoa(c[1])+" "+itoa(c[2]))
	}
	return ps
}

// noLevel tells whether ev is of no session: neither its level nor the seats hold it back.
func noLevel(ev string) bool {
	return ev == "resolved" || ev == "notify" || ev == "test" || ev == "usage"
}

// holds are the ids of the relay links that do not get an event.
type holds map[string]bool

// ids are the link ids, in a stable order.
func (k holds) ids() []string { return slices.Sorted(maps.Keys(k)) }

// relayLinks are the relay links in use.
func (h *Hook) relayLinks() (out []*links.Link) {
	for _, f := range h.Links {
		if l, _ := links.Load(f, h.runDir()); l != nil && !l.Tunnel {
			out = append(out, l)
		}
	}
	return out
}

// holdRelays tells which relay links do not get an event: all of them where the session's level
// keeps it back (level, if/session-alerts-hook#levels), for a sub-agent's, and for a done that asks
// nothing and an error while the session's relay cooldown runs (cooling). An event the level keeps
// back is logged and counted. One answer per event (its request
// and its notify-only copy ask again): run/alh.<rid>, the event and the ids held.
func (h *Hook) holdRelays(ev, rid string) holds {
	if noLevel(ev) {
		return nil
	}
	// A script's request (simpleterm ask) is of no agent session: no level applies to it.
	if h.App == "script" {
		return nil
	}
	relays := h.relayLinks()
	if len(relays) == 0 {
		return nil
	}
	out, f := holds{}, ""
	if wire.IsHex(rid, 16) {
		f = h.alertHeld(rid)
		if s, err := sys.Head(f, 4096); err == nil {
			if w := strings.Fields(s); len(w) > 0 {
				for _, id := range w[1:] {
					out[id] = true
				}
				return out
			}
		}
	}
	h.common()
	h.alertLevel(false, false, false)
	wants := ev == "permission" || ev == "question" || ev == "auth" ||
		(ev == "done" && h.Spec != nil && h.Spec.Has("turn.asks", "true"))
	// A loop that fails the same way again was told of once.
	again := h.Spec != nil && h.Spec.Has("turn.err.again", "true")
	lvl, held := h.level(), true
	switch {
	// A sub-agent raises no alert (if/session-alerts-hook#sub): the tunnels get its request, for the
	// app's card and its row.
	case h.SubID != "" || h.AgentID != "":
		h.log("route ev="+ev, "sub-agent")
	// An agent stopped by an error waits for its person as one that asks does
	// (if/session-alerts-hook#levels).
	case lvl == "none", lvl == "needs-reply" && !wants && ev != "error":
		h.skipped(ev, lvl)
	case again || (!wants && h.cooling(ev)):
		h.log("route ev="+ev, "cooldown")
	default:
		held = false
	}
	if held {
		for _, l := range relays {
			out[l.ID] = true
		}
	}
	if f != "" {
		_ = sys.Write(f, strings.Join(append([]string{ev}, out.ids()...), " ")+"\n")
	}
	return out
}

// alertHeld is the file with the answer of holdRelays for event rid.
func (h *Hook) alertHeld(rid string) string { return h.run("alh." + rid) }

// relayCool is how many seconds a session's done that asks nothing, or its error, is kept from
// the relay links after one of its kind went to them (relay_cooldown; 0: none): an agent in a
// loop of short turns pushes once, not at every turn. It is dropped there, not sent later; the
// tunnels get every one, at once. A turn a person started is never held: they may have left.
func (h *Hook) relayCool() int64 { return h.confSecs("relay_cooldown") }

// coolable tells whether event e takes part in the relay cooldown: a done that asks nothing, an
// error.
func coolable(e string, spec *wire.Spec) bool {
	return e == "error" || (e == "done" && (spec == nil || !spec.Has("turn.asks", "true")))
}

// coolFile is the session's last relay send of a kind: run/<session>.rcool.done, .rcool.error.
func (h *Hook) coolFile(ev string) string { return h.run(h.Sid + ".rcool." + ev) }

// cooling tells whether a done (or an error) of this session went to the relay links within
// relayCool, and the event, of that kind, is not the end of a turn a person started.
func (h *Hook) cooling(ev string) bool {
	c := h.relayCool()
	if c <= 0 || !coolable(ev, h.Spec) || (h.Spec != nil && h.Spec.Has("turn.by", "user")) {
		return false
	}
	t, ok := sys.Uint(sys.Line(h.coolFile(ev), 1))
	return ok && t <= h.Now && h.Now-t < c
}

// cooled notes that event e goes to relay links now (the tunnels left some), before they
// answer: a session's next turn may end sooner. undo puts back what was there, for
// a send no relay link took.
func (h *Hook) cooled(e *Event) (undo func()) {
	if !coolable(e.Ev, e.Spec) {
		return func() {}
	}
	f := h.coolFile(e.Ev)
	old, err := sys.Read(f)
	_ = sys.Replace(f, itoa(h.Now)+"\n", 0o600)
	return func() {
		if err != nil {
			_ = sys.Remove(f)
		} else {
			_ = sys.Replace(f, old, 0o600)
		}
	}
}

// skipped logs and counts an event that the session's level kept from the relay links
// (if/event-v2-turn#alerts-skipped).
func (h *Hook) skipped(ev, level string) {
	dir := filepath.Join(h.skipDir(), h.App)
	_ = sys.MkPrivate(h.skipDir())
	lg := filepath.Join(h.skipDir(), "log")
	if sys.Append(lg, "relay-skip "+itoa(h.Now)+" "+h.App+" "+ev+" "+level+"\n") != nil {
		h.log("alerts skip-log-failed")
	}
	// A line is 30 bytes at least: no need to read a small log.
	if sys.Size(lg) > 5000*30 {
		if s, err := sys.Read(lg); err == nil {
			if t, cut := lastLines(s, 5000); cut {
				_ = sys.Replace(lg, t, 0o600)
			}
		}
	}
	if ev == "permission" || ev == "question" || ev == "auth" || h.Al.Sid == "" {
		return
	}
	c, _ := h.alertCounts()
	k := 2
	if ev == "done" {
		k = 0
	} else if ev == "error" {
		k = 1
	}
	c[k] = min(c[k]+1, 999999)
	_ = sys.MkPrivate(dir)
	if sys.Replace(filepath.Join(dir, recName(h.Al.Sid)), itoa(c[0])+" "+itoa(c[1])+" "+itoa(c[2])+"\n", 0o600) != nil {
		h.log("alerts count-failed")
	}
}
