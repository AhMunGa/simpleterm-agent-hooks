package hook

import (
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/AhMunGa/simpleterm-agent-hooks/internal/jsonx"
	"github.com/AhMunGa/simpleterm-agent-hooks/internal/sys"
	"github.com/AhMunGa/simpleterm-agent-hooks/internal/wire"
)

// What a sub-agent asks (if/event-v2-turn#sub). Its window stands on its session's screen and waits
// for the person, so the session does. The request alerts no one, but the session alerts, once
// whatever the number of them and at its own level: a question that has nothing of a request in it
// (#held). It is taken back a moment after the last of them, so that a window behind another is the
// same wait.
//
// One record says that a request waits, and nothing else does: run/aw.<agent>.<session>.<who>.<rid>,
// as of any wait a phone can only show (waits.go), with two lines more:
//
//	s <session it holds up> <its id> <sub-agent> <session> <who> <pid> <how>
//	w <agent's pid> <asked at> <offset> <0, 1: blind> <the agent's id of it, or -> <file>
//
// the session it holds up, the process that goes with it (0: one is on its way) and how: held (a hook
// that waits itself) or left (to the agent's window); then what a look at the window needs (Watch), so
// that any hook of the session can take the place of a process that was
// killed. The record is written as the window stands, or as a hook begins to wait, and its removal is
// its end, whoever comes first: the process that goes with it (follow) or a hook (waitEnds).
//
// run/sh.<session>: the session's alert: line 1 its rid, 2 the session id, 3 "0" once nothing waits, or
// while it is being sent the process that does. Both change under the lock run/sh.<session>.lock, and
// settle brings the alert in line.
//
// run/call.<session>.<who>.<slot>: a call that may ask at a window no hook tells of (mayAsk);
// run/up.<session>.<call>: its window seems to stand, and is looked at for a moment more (follow).
//
// In doubt a prompt is the session's own: one that rings under the wrong name is seen, one that was
// taken for another's is not. So it is a sub-agent's only where that one alone may have asked (whoAsks),
// and when its window stood for subSure: within that the session's hook tells of its own (follow).

const (
	// subLost: from then on what should have come is taken as killed: the process for a record
	// without one, the end of an alert that nothing holds.
	subLost = 10 * time.Second
	// subBlind is how long a request that nothing sees counts as one the user just heard of.
	subBlind = 10 * time.Second
	// subNear is how long a window that seems to stand (run/up...) keeps the session's alert from going.
	subNear = 5 * time.Second
	// subLife is how long a process goes with a request at most.
	subLife = time.Hour
)

// Variables: a Go test plays the processes.
var (
	selfPid = os.Getpid
	alive   = sys.Alive
	booted  = sync.OnceValue(sys.Booted)
	// pause is what the process self does between two looks.
	pause = func(self int, d time.Duration) { time.Sleep(d) }
)

type subWait struct {
	file, rid, key, id, sub, awSid, awWho, how string
	pid                                        int
	w                                          Watch
	age                                        time.Duration
}

// subOf is the sub-agent's request in record rec of file f; false for any other wait.
func subOf(f, rec string) (s subWait, ok bool) {
	sys.Lines(rec, func(l string) {
		p := strings.Fields(l)
		switch {
		case len(p) == 8 && p[0] == "s":
			pid, _ := sys.Uint(p[6])
			s.key, s.id, s.sub, s.awSid, s.awWho, s.pid, s.how, ok = p[1], p[2], p[3], p[4], p[5], int(pid), p[7], true
		case len(p) > 5 && p[0] == "w":
			pid, _ := sys.Uint(p[1])
			s.w.Pid = int(pid)
			s.w.At, _ = sys.Uint(p[2])
			s.w.Off, _ = sys.Uint(p[3])
			s.w.Blind = p[4] == "1"
			if p[5] != "-" {
				s.w.Asked = p[5]
			}
			if q := strings.SplitN(l, " ", 7); len(q) == 7 {
				s.w.File = q[6]
			}
		}
	})
	s.file, s.rid = f, f[strings.LastIndexByte(f, '.')+1:]
	return s, ok
}

func (s *subWait) lines() string {
	asked := cleanID(s.w.Asked)
	first(&asked, "-")
	file, blind := s.w.File, "0"
	if strings.ContainsAny(file, "\r\n") {
		file = ""
	}
	if s.w.Blind {
		blind = "1"
	}
	return "s " + strings.Join([]string{s.key, s.id, s.sub, s.awSid, s.awWho, strconv.Itoa(s.pid), s.how}, " ") + "\n" +
		"w " + strings.Join([]string{strconv.Itoa(s.w.Pid), itoa(s.w.At), itoa(s.w.Off), blind, asked, file}, " ") + "\n"
}

// change rewrites the two lines of its record, which the caller holds the lock for.
func (s *subWait) change(rec string) error {
	var b strings.Builder
	sys.Lines(rec, func(l string) {
		if !strings.HasPrefix(l, "s ") && !strings.HasPrefix(l, "w ") {
			b.WriteString(l + "\n")
		}
	})
	return sys.Write(s.file, b.String()+s.lines())
}

// dead: what went with it was killed.
func (s *subWait) dead() bool {
	switch {
	case s.stale():
		return true
	case s.pid > 0:
		return !alive(s.pid)
	}
	return s.age > subLost
}

// stale: no process of its time is left, whoever has their numbers now.
func (s *subWait) stale() bool {
	return s.age > subLife+time.Minute || time.Now().Add(-s.age).Before(booted().Add(-5*time.Second))
}

// session is the session this event is of, the parent's for a sub-agent's that has one of its own.
func (h *Hook) session() (key, id string) {
	id = h.RawSid
	if wire.IsID(h.SubParSession) {
		id = h.SubParSession
	}
	if !wire.IsID(id) {
		return "", ""
	}
	return sidKey(id), id
}

func (h *Hook) waitFile(rid string) string {
	return h.run("aw." + h.Agent + "." + h.AwSid + "." + h.AwWho + "." + rid)
}

func (h *Hook) subLock(key string) (unlock func()) {
	unlock, _ = sys.Lock(h.run("sh."+key+".lock"), 2*time.Second)
	return unlock
}

// subWaits are the requests of sub-agents that session key waits on.
func (h *Hook) subWaits(key string) (ws []subWait) {
	es, _ := os.ReadDir(h.runDir())
	for _, e := range es {
		name := e.Name()
		if !strings.HasPrefix(name, "aw.") || !wire.IsHex(name[strings.LastIndexByte(name, '.')+1:], 16) {
			continue
		}
		rec, err := sys.Head(h.run(name), 65536)
		if s, ok := subOf(h.run(name), rec); err == nil && ok && s.key == key {
			s.age, _ = sys.Age(s.file)
			ws = append(ws, s)
		}
	}
	return ws
}

// whoAsks makes this the request of the sub-agent that the prompt is of, where nobody else may have
// asked. Its hooks come under its own id: they end the wait, not the session's.
func (h *Hook) whoAsks() {
	if may := h.agent().asks(h); len(may) == 1 && may[0].id != "" {
		by := may[0]
		h.SubID, h.SubType, h.SubName = by.id, by.kind, by.name
		h.AwSid, h.Watch = sidKey(by.id), by.w
	}
}

// stands writes record rec of the sub-agent's request rid, which waits for the person from now on. One
// whose hook waited (hold) is handed to the agent's window so, unless it ended meanwhile.
func (h *Hook) stands(rid, rec string) {
	key, id := h.session()
	if key == "" {
		_ = sys.Write(h.waitFile(rid), rec)
		return
	}
	if h.Watch == (Watch{}) {
		h.Watch = h.agent().watch(h)
	}
	s := subWait{file: h.waitFile(rid), key: key, id: id, sub: cleanID(h.SubID), awSid: h.AwSid, awWho: h.AwWho, pid: h.Follows, w: h.Watch}
	if s.how = "left"; h.holds {
		s.how = "held"
	}
	unlock := h.subLock(key)
	was := sys.IsFile(s.file)
	if h.held && !was {
		unlock()
		return
	}
	err := s.change(rec)
	unlock()
	if err != nil {
		return
	}
	if h.Follows == 0 {
		h.later(Job{Kind: "follow", A: []string{rid}})
	}
	if !was {
		h.settle(key, rid)
	}
}

// hold keeps the request that this hook waits with itself, for whoever finds this hook killed: its session's
// (its sub-agent's) next ending hook tells the end then.
func (h *Hook) hold(id string) {
	if h.AwSid == "" {
		return
	}
	h.Follows, h.holds = selfPid(), true
	h.writeWait(h.Rid, id, h.agent().handed(h), h.tunnelWaits(h.Rid))
	h.Follows, h.holds, h.held = 0, false, true
}

// heldEnded tells whether the request that hold kept is over already: its session went on (its sub-agent
// ended), and the links are told (over).
func (h *Hook) heldEnded() bool { return h.held && !sys.IsFile(h.waitFile(h.Rid)) }

// letGo: the hook that held the request ended it, and tells its links itself. false: another hook was first.
func (h *Hook) letGo() bool {
	if !h.held {
		return true
	}
	if h.SubID == "" {
		return h.putAway(h.waitFile(h.Rid), "") == nil
	}
	key, _ := h.session()
	unlock := h.subLock(key)
	err := h.putAway(h.waitFile(h.Rid), "")
	unlock()
	if err == nil {
		h.settle(key, "")
	}
	return err == nil
}

// putAway moves or, to "", removes a record. The error of one that is there no more is another hook's doing;
// any other is told to the log: the record stays, and its end goes to nobody.
func (h *Hook) putAway(f, to string) (err error) {
	if to == "" {
		err = sys.Remove(f)
	} else {
		err = sys.Rename(f, to)
	}
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		h.log("record stays "+filepath.Base(f), "err="+cleanID(err.Error()))
	}
	return err
}

// sweep looks after the requests of session key whose process was killed: another goes with them, or
// they went with their agent.
func (h *Hook) sweep(key string) {
	var gone []string
	for _, s := range h.subWaits(key) {
		if s.dead() && (s.stale() || s.w.Pid == 0 || !alive(s.w.Pid) || !h.takeOver(s)) {
			gone = append(gone, s.file)
		}
	}
	h.over(byForm, gone, "gone")
}

// takeOver starts a process in the place of the one that was killed. A hook that held the request has left
// it to the agent's window so: its links hear that.
func (h *Hook) takeOver(s subWait) bool {
	unlock := h.subLock(s.key)
	rec, err := sys.Head(s.file, 65536)
	now, ok := subOf(s.file, rec)
	now.age, _ = sys.Age(s.file)
	mine := err == nil && ok && now.dead()
	c := h.asSession(now.id)
	c.SubID, c.AwSid, c.AwWho, c.Rid = now.sub, now.awSid, now.awWho, now.rid
	held := now.how == "held"
	if mine {
		now.pid, now.how = 0, "left"
		err = now.change(rec)
	}
	unlock()
	if !mine {
		return true // ended, or another hook was first
	}
	if err != nil {
		return false
	}
	h.log("follow rid="+now.rid, "anew")
	c.later(Job{Kind: "follow", A: []string{now.rid}})
	if held {
		if to := h.asSession(now.id).results(byForm, rec, "window"); len(to) > 0 {
			c.later(Job{Kind: "results", To: to})
		}
	}
	h.jobs = append(h.jobs, c.jobs...)
	return true
}

// settle brings the alert of session key in line with its sub-agents' requests: one while there is
// any, none a moment after the last. Every change of a record calls it, with the rid of a fresh one.
func (h *Hook) settle(key, fresh string) { h.settleAfter(key, fresh, subJust) }

// subGone is what the last requests to go were: one that waited just now, or only such as may have been
// allowed long ago (Watch.Blind).
type subGone int

const (
	subJust subGone = iota
	subOld
)

func (h *Hook) settleAfter(key, fresh string, gone subGone) {
	h.sweep(key)
	f := h.run("sh." + key)
	unlock := h.subLock(key)
	s, _ := sys.Head(f, 1024)
	age, _ := sys.Age(f)
	alert, id, state := sys.LineOf(s, 1), sys.LineOf(s, 2), sys.LineOf(s, 3)
	ending := state == "0"
	sender, sending := sys.Uint(state)
	unsent := sending && !ending && !alive(int(sender))
	n, known := 0, false
	for _, w := range h.subWaits(key) {
		if w.dead() {
			continue
		}
		n, id = n+1, w.id
		// Another hook came by between the record and this, and alerted for it.
		known = known || (w.rid == fresh && !sys.Newer(w.file, f))
		// What the user heard of already, and what still waits as far as can be seen: not a call
		// that may have been allowed in the terminal long ago.
		known = known || (w.rid != fresh && (w.how == "held" || !w.w.Blind || w.age < subBlind))
	}
	ring, old := false, false
	switch {
	case n == 0 && alert != "" && gone == subOld:
		// Nothing the user knew of waited for a while: what comes next is news at once.
		_, old = sys.Remove(f), true
	case n == 0 && alert != "" && (!ending || age > subLost):
		_ = sys.Write(f, alert+"\n"+id+"\n0\n")
		h.later(Job{Kind: "subover", A: []string{key, alert}})
	case n == 0:
	case alert == "" || unsent:
		ring = true
	case ending && age <= subLost:
		_ = sys.Write(f, alert+"\n"+id+"\n") // the same wait
	// (Alone beside an alert that stands, it takes the place of one that went just now.)
	case ending || (fresh != "" && n > 1 && !known):
		ring = true
	}
	mine := wire.RandHex(8)
	sent := mine + "\n" + id + "\n"
	if ring {
		_ = sys.Write(f, sent+strconv.Itoa(selfPid())+"\n")
	}
	unlock()
	if !ring && !old {
		return
	}
	c := h.asSession(id)
	if alert != "" {
		c.over(c.agent().sees(c), []string{c.waitFile(alert)}, "terminal")
	}
	if old {
		h.jobs = append(h.jobs, c.jobs...)
		return
	}
	c.Rid = mine
	c.prep(c.agent().sees(c), nil)
	c.log("sub-agent waits rid="+mine, "session alert")
	c.keepAlert(mine, "n")
	c.alert("question")
	h.jobs = append(h.jobs, c.jobs...)
	h.flush()
	unlock = h.subLock(key)
	if s, _ := sys.Head(f, 1024); sys.LineOf(s, 1) == mine && sys.LineOf(s, 3) != "0" {
		_ = sys.Write(f, sent)
	}
	unlock()
}

// subOver takes the session's alert back, unless another window came up in the place of the last.
func (h *Hook) subOver(key, alert string) {
	time.Sleep(testSeconds("SUB_GRACE", 2))
	// A window that came up meanwhile and is not told of yet is the same wait.
	for end := time.Now().Add(subNear); h.near(key) && time.Now().Before(end); {
		time.Sleep(20 * time.Millisecond)
	}
	h.sweep(key)
	f := h.run("sh." + key)
	unlock := h.subLock(key)
	s, _ := sys.Head(f, 1024)
	over := sys.LineOf(s, 1) == alert && sys.LineOf(s, 3) == "0" && len(h.subWaits(key)) == 0
	if over {
		_ = sys.Remove(f)
	}
	unlock()
	if over {
		c := h.asSession(sys.LineOf(s, 2))
		c.over(c.agent().sees(c), []string{c.waitFile(alert)}, "terminal")
		h.jobs = append(h.jobs, c.jobs...)
	}
}

// near tells whether a window of session key seems to stand that is not told of yet.
func (h *Hook) near(key string) bool {
	fs, _ := filepath.Glob(h.run("up." + key + ".*"))
	for _, f := range fs {
		if age, ok := sys.Age(f); ok && age < subNear {
			return true
		}
	}
	return false
}

// subsEnd: the session ended, and with it what its sub-agents ask. Its alert is a wait of its own
// (endWaits).
func (h *Hook) subsEnd() {
	key, _ := h.session()
	var files []string
	for _, w := range h.subWaits(key) {
		files = append(files, w.file)
	}
	h.over(byForm, files, "gone")
	_ = sys.Remove(h.run("sh." + key))
}

// asSession is this run as the session id itself, with nothing of the sub-agent or its request.
func (h *Hook) asSession(id string) *Hook {
	c := *h
	key := sidKey(id)
	c.RawSid, c.Sid, c.AwSid, c.AwWho, c.SubParSession = id, key, key, "s", ""
	c.AgentID, c.SubID, c.SubType, c.SubName, c.SubPar, c.SubBg = "", "", "", "", "", ""
	c.Tool, c.ToolUseID, c.ReqIn, c.MsgF, c.TitleF, c.Tid = "", "", "", "", "", ""
	c.Common, c.AT, c.X, c.Spec, c.Facts, c.jobs = false, nil, nil, nil, []jsonx.Line{}, nil
	c.Follows, c.holds, c.held, c.Watch = 0, false, false, Watch{}
	c.Now = time.Now().Unix()
	c.TS = c.Now
	return &c
}

// --- going with a request ----------------------------------------------------------------------

// follow goes with one request from when it may ask to its end. Told or not, one loop judges for
// every agent when it is over; the agent's window is looked at.
type follow struct {
	window
	self int         // this process
	rid  string      // "": not told yet
	pid  int         // the agent, 0: not known
	over func() bool // before it was told: the call is over
	near string      // the file that says that its window seems to stand (run/up...)
}

func (h *Hook) follow(f follow) {
	life, sure := testSeconds("PW_LIFE", subLife.Seconds()), testSeconds("SUB_SURE", 0.5)
	if h.SubID == "" {
		sure = 0 // the session's own call: nothing to take it from
	}
	start := time.Now()
	from := start        // when its own window may have come up
	var stands time.Time // since when it seems to stand, before it is told
	var said time.Time   // when near was written
	none, lost := 0, 0
	end := func(on basis, out string) {
		if f.rid != "" {
			h.over(on, []string{h.waitFile(f.rid)}, out)
		}
	}
	// Whoever ended it told so.
	gone := func() bool {
		if f.rid != "" {
			return !sys.IsFile(h.waitFile(f.rid))
		}
		return f.over()
	}
	for {
		next := f.every(time.Since(start))
		if !stands.IsZero() {
			next = min(next, sure/5)
		}
		pause(f.self, next)
		switch {
		case gone():
			return
		case time.Since(start) >= life:
			end(byForm, "terminal")
			return
		case f.pid > 0 && !alive(f.pid):
			// Killed: what it wrote stays as it was.
			end(byForm, "gone")
			return
		}
		at := time.Now()
		saw := f.look(f.rid != "")
		// Answered while it looked: what it saw may be another's.
		if gone() {
			return
		}
		if saw != seeLost {
			lost = 0
		}
		if saw != seeMine {
			stands = time.Time{}
		}
		// (Said again while it lasts: a mark counts for subNear.)
		if near := f.rid == "" && (saw == seeMine || saw == seeMaybe); near && time.Since(said) > time.Second {
			said = time.Now()
			_ = sys.Write(f.near, "")
		} else if !near && !said.IsZero() {
			said = time.Time{}
			_ = sys.Remove(f.near)
		}
		switch {
		case saw == seeMine:
			none = 0
			if f.rid != "" {
				continue
			}
			if stands.IsZero() {
				stands = at
			}
			if at.Sub(stands) >= sure {
				h.tellWindow(f.kind, f.match)
				f.rid, stands, said = h.Rid, time.Time{}, time.Time{}
				_ = sys.Remove(f.near)
			}
		case saw == seeLost:
			if lost++; lost >= f.lost {
				end(byForm, "gone")
				return
			}
		case f.rid != "":
			if none++; none >= f.misses {
				end(h.agent().sees(h), "terminal")
				return
			}
		case saw == seeOther || saw == seeMaybe:
			from = time.Now()
		case time.Since(from) >= f.first:
			return
		}
	}
}

// goOn is the process that goes with a request that was told.
func (h *Hook) goOn(rid string) {
	key, _ := h.session()
	f, self := h.waitFile(rid), selfPid()
	unlock := h.subLock(key)
	rec, err := sys.Head(f, 65536)
	s, ok := subOf(f, rec)
	if ok && err == nil {
		s.pid = self
		err = s.change(rec)
	}
	unlock()
	if ok && err == nil {
		h.follow(follow{window: h.agent().window(h, &s.w), self: self, rid: rid, pid: s.w.Pid})
	}
}

// mayAsk goes with a call that may ask at a window no hook tells of. match is how its tool end is known
// (keepAlert), "n" where the asker runs one call at a time and the next says that it is over. Its end
// takes the file away (waitEnds).
func (h *Hook) mayAsk(match string, w Watch) {
	m, fields := h.matchLines(match)
	slot := ""
	if match != "n" {
		slot = wire.Key(h.FP + "\n" + m + "\n" + fields)
	}
	if h.AwSid == "" || sys.Write(h.callFile(slot), h.Rid+"\n"+m+"\n"+fields) != nil {
		return
	}
	// What the processes above this one tell, which the job does not have.
	h.tab()
	h.facts()
	h.Watch = w
	h.later(Job{Kind: "mayask", A: []string{slot}})
}

func (h *Hook) callFile(slot string) string {
	return h.run("call." + h.AwSid + "." + h.AwWho + "." + slot)
}

// goWithCall is the process that goes with a call that may ask.
func (h *Hook) goWithCall(slot string) {
	f, call := h.callFile(slot), h.Rid
	mine := func() bool { return sys.Line(f, 1) == call }
	defer func() {
		if mine() {
			_ = sys.Remove(f)
		}
	}()
	h.Follows = selfPid()
	v := h.agent().window(h, &h.Watch)
	key, _ := h.session()
	near := h.run("up." + key + "." + call)
	defer sys.Remove(near)
	for start := time.Now(); ; {
		h.follow(follow{window: v, self: h.Follows, pid: h.Watch.Pid, near: near, over: func() bool { return !mine() || (v.over != nil && v.over()) }})
		if v.again == nil || !v.again() || !mine() || time.Since(start) >= testSeconds("PW_LIFE", subLife.Seconds()) || (h.Watch.Pid > 0 && !alive(h.Watch.Pid)) {
			return
		}
		h.flush() // (the end of the window before goes out while the call runs on)
	}
}

// callsOver: the calls of files run/call.<pre>... ask no more; toolEnd: the one this event is the end of.
func (h *Hook) callsOver(pre string, toolEnd bool) {
	fs, _ := filepath.Glob(h.run("call." + pre + "*"))
	for _, f := range fs {
		if rec, _ := sys.Head(f, 65536); !toolEnd || h.toolEnds(rec) {
			_ = sys.Remove(f)
		}
	}
}

// tellWindow sends the request of a window that is open now, and keeps it as a wait that match
// ends (keepAlert). A question, as every request whose hook waits for no answer: a permission is
// one that takes it (if/event-v2-request).
func (h *Hook) tellWindow(kind, match string) {
	h.Now = time.Now().Unix()
	h.TS, h.Rid = h.Now, wire.RandHex(8)
	// The links as they are now: the app may have connected since the call.
	h.refreshLinks()
	h.ask(h.agent().sees(h), kind)
	h.flush()
	h.log(kind+" rid="+h.Rid, "open")
	h.keepAlert(h.Rid, match)
	h.deliver(&Job{Ev: h.newEvent("question", h.Rid), Scope: "all", Hold: h.holdRelays("question", h.Rid)})
}

// --- reading an agent's record -----------------------------------------------------------------

// askWait is how long a record may take to tell who asks: it is written up to 0.2 s after the
// notification [measured]. What does not come is the session's own: it rings, with the agent's text.
const askWait = 1500 * time.Millisecond

// tellsSoon asks tells until it does; last is the last time.
func tellsSoon(tells func(last bool) bool) {
	for end := time.Now().Add(askWait); ; time.Sleep(50 * time.Millisecond) {
		if last := !time.Now().Before(end); tells(last) || last {
			return
		}
	}
}

// subIDs are the sub-agents of this session that were started and have not ended.
func (h *Hook) subIDs() (ids []string) {
	fs, _ := filepath.Glob(h.run("*.subof"))
	for _, f := range fs {
		if sys.Line(f, 1) == h.RawSid {
			ids = append(ids, strings.TrimSuffix(filepath.Base(f), ".subof"))
		}
	}
	return ids
}

// askedIDs are the agent's own ids of the requests that wait already.
func (h *Hook) askedIDs() map[string]bool {
	m := map[string]bool{}
	key, _ := h.session()
	for _, s := range h.subWaits(key) {
		m[s.w.Asked] = s.w.Asked != ""
	}
	return m
}

// lastOf is the end of a record, whole lines, and its size up to there.
func lastOf(rec string) (s string, size int64) {
	size = max(sys.Size(rec), 0)
	n := min(size, tailMax)
	s, _ = sys.From(rec, size-n, n)
	if n < size {
		_, s, _ = strings.Cut(s, "\n")
	}
	k := strings.LastIndexByte(s, '\n') + 1
	return s[:k], size - int64(len(s)-k)
}

// grown are the whole lines written to the record since the last look.
func (w *Watch) grown() (string, bool) {
	size := sys.Size(w.File)
	if size < 0 {
		return "", false
	}
	if size-w.Off > tailMax {
		w.Off = size - tailMax
	}
	if size <= w.Off {
		return "", true
	}
	s, err := sys.From(w.File, w.Off, size-w.Off)
	if err != nil {
		return "", false
	}
	s = s[:strings.LastIndexByte(s, '\n')+1]
	w.Off += int64(len(s))
	return s, true
}
