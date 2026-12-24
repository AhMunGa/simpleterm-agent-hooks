package hook

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/AhMunGa/simpleterm-agent-hooks/internal/links"
	"github.com/AhMunGa/simpleterm-agent-hooks/internal/relay"
	"github.com/AhMunGa/simpleterm-agent-hooks/internal/sys"
	"github.com/AhMunGa/simpleterm-agent-hooks/internal/wire"
)

// What is owed to relays (if/relay-bell#hook, if/relay-wait-ends). What waits for the person stays on the phones until
// its end was said, so the end is never left to one process: run/rl.<rid> is written before the relays hear of it, says
// at every moment what is true, and is removed when they took its end. Whoever comes by carries on where another was
// killed: the hook that waits, the child it leaves behind, any later hook of this host (carryOn). When a wait ends is
// another matter, the same for tunnels and relays: run/aw... (waits.go).
//
// What holds it all: what is written comes before what is done. An answer is written down as used before the agent gets
// it, so no later hook takes the tool that ran for an answer in the agent's window.

// owed is that record.
type owed struct {
	Rid  string `json:"rid"`
	Bell string `json:"bell,omitempty"` // "": an alert, which nobody can answer over a relay
	To   []owe  `json:"to"`
	// Until is when its hook stops waiting, in seconds since 1970; of an alert, when it was made or sent.
	Until int64 `json:"until"`
	// Read are the answers that were judged, By and ID the one that was used: its link and its id.
	Read []string `json:"read,omitempty"`
	By   string   `json:"by,omitempty"`
	ID   string   `json:"id,omitempty"`
	// Why is how it ended (if/relay-bell#ends), "" while it goes on; Told are the relays that took that.
	Why  string   `json:"why,omitempty"`
	Told []string `json:"told,omitempty"`
	// Sender is the process that asks or alerts just now. It alone knows who may show it, so nobody else says the end
	// while it lives.
	Sender int `json:"sender,omitempty"`
	// Teller is the process that says its end just now, since TellAt: the others leave it to that one.
	Teller int   `json:"teller,omitempty"`
	TellAt int64 `json:"tell_at,omitempty"`
	// Said is the end that every relay took: while the agent's window asks, nothing is to be done for it.
	Said string `json:"said,omitempty"`
	// Later: an alert that nobody has begun to send. An end takes it back, and no phone rings for what is answered.
	Later bool `json:"later,omitempty"`
}

// owe is a relay link of it. May: it may show it.
type owe struct {
	File string `json:"file"`
	ID   string `json:"id"`
	Rid  string `json:"rid"` // the one it was asked under last
	May  bool   `json:"may,omitempty"`
}

const (
	// owedLife is how long after its time a bell is kept: from then on nobody can be told anything (if/relay-bell#document).
	owedLife = 24 * time.Hour
	// senderLife is how long a sender counts after the time of its record, whoever has its number now.
	senderLife = time.Minute
	// window: the agent asks in its own window. Every other end is for good.
	inWindow = "window"
)

func (h *Hook) owedFile(rid string) string { return h.run("rl." + rid) }

// owes writes a record.
func (h *Hook) owes(o owed) error {
	b, err := json.Marshal(o)
	if err == nil {
		err = sys.Write(h.owedFile(o.Rid), string(b))
	}
	if err != nil {
		h.log("relay record rid="+o.Rid, "err="+cleanID(err.Error()))
	}
	return err
}

func readOwed(file string) (o owed, ok bool) {
	s, err := sys.Head(file, 1<<20)
	return o, err == nil && json.Unmarshal([]byte(s), &o) == nil && wire.IsHex(o.Rid, 16)
}

// owing changes record rid in one step: fn has it as it is now and says whether to keep the change; a record that it
// leaves without a rid goes. false: there is none, or it could not be written.
func (h *Hook) owing(rid string, fn func(o *owed) bool) (o owed, ok bool) {
	f := h.owedFile(rid)
	if !sys.IsFile(f) {
		return o, false
	}
	unlock, err := sys.Lock(f+".lock", 5*time.Second)
	if err != nil {
		h.log("relay record rid="+rid, "lock")
	}
	defer unlock()
	if o, ok = readOwed(f); !ok || !fn(&o) {
		return o, ok
	}
	if o.Rid == "" {
		_ = sys.Remove(f)
		return o, true
	}
	return o, h.owes(o) == nil
}

// sent tells whether somebody else sends it just now.
func (o *owed) sent() bool { return busyWith(o.Sender, o.Until) }

// busyWith tells whether process pid, another one, is at it since that second.
func busyWith(pid int, since int64) bool {
	return pid != 0 && pid != selfPid() && alive(pid) && time.Since(time.Unix(since, 0)) < senderLife
}

// due tells whether an end is to be said.
func (o *owed) due() bool { return o.Why != "" && o.Why != o.Said && !o.Later && !o.sent() }

// fate is how a request ended whose hook was killed over it and wrote down no end. Only once its time is over: then no
// hook waits for it, on whatever machine this home is seen from. gone: its agent died with the hook; inWindow: that asks
// in its own window. "": nothing here tells it, and the relay ends it by itself (if/relay-bell#ends).
func (h *Hook) fate(o *owed) string {
	if o.Why != "" || o.Bell == "" || o.sent() || time.Since(time.Unix(o.Until, 0)) < senderLife {
		return ""
	}
	ws, _ := filepath.Glob(h.run("aw.*." + o.Rid))
	if len(ws) == 0 {
		return ""
	}
	wait, out := filepath.Base(ws[0]), ""
	fs, _ := filepath.Glob(h.run("live.*"))
	for _, f := range fs {
		w := strings.Fields(sys.Line(f, 1))
		if len(w) < 6 {
			continue
		}
		name, _ := byApp(w[2])
		pid, _ := sys.Uint(w[1])
		if name == "" || pid == 0 || !strings.HasPrefix(wait, "aw."+name+"."+sidKey(w[3])+".") {
			continue
		}
		if agentRuns(h, w[2], int(pid)) {
			return inWindow
		}
		out = "gone"
	}
	return out
}

// relayOver writes down for the relays that what they were sent under rid came to out, and tells whether that is still
// to be said (carry). An end for good stays; an alert that nobody has begun to send is taken back.
func (h *Hook) relayOver(rid, out string) (due bool) {
	h.owing(rid, func(o *owed) bool {
		if o.Why == out || (o.Why != "" && o.Why != inWindow) {
			return false
		}
		o.Why, o.Told, due = out, nil, !o.Later
		return true
	})
	return due
}

// mayAlert is asked right before an alert goes out to links ls, and makes this process its sender: false when it was
// over before. One without a record ends by itself: nobody is owed anything.
func (h *Hook) mayAlert(rid string, ls []*links.Link) bool {
	may := true
	h.owing(rid, func(o *owed) bool {
		if o.Why != "" && o.Why != inWindow {
			// Taken back; one that this process sends to others meanwhile is said by alerted.
			if may = false; o.Later {
				o.Rid = ""
			}
			return o.Rid == ""
		}
		if len(ls) == 0 && !o.Later {
			return false
		}
		if o.Later {
			o.Later = false
			o.To = slices.DeleteFunc(o.To, func(w owe) bool {
				return !slices.ContainsFunc(ls, func(l *links.Link) bool { return l.ID == w.ID })
			})
			if len(o.To) == 0 {
				o.Rid = ""
				return true
			}
		}
		o.Sender, o.Until = selfPid(), time.Now().Unix()
		return true
	})
	return may
}

// alerted writes down what the relays said to that alert. An end that came meanwhile is said now: whoever writes last
// sees the other's word.
func (h *Hook) alerted(rid string, said map[string]told) {
	if o, ok := h.owing(rid, func(o *owed) bool {
		o.Sender = 0
		for k := range o.To {
			if a, ok := said[o.To[k].ID]; ok {
				o.To[k].May = o.To[k].May || a.mayShow()
			}
		}
		return true
	}); ok && o.Why != "" {
		h.carry()
	}
}

// --- the carrier

// Variables: a test does not wait.
var (
	carryFor   = 10 * time.Minute
	carryWait  = func(try int) time.Duration { return min(time.Second<<min(try, 6), time.Minute) }
	carryLimit = 10 * time.Second
)

// carry says every end there is. What no relay took goes on for ten minutes, by one process for the whole host; what is
// left then, a later hook finds (carryOn). Said twice, an end changes nothing. An agent that exits is held for one round
// (inline), and not for long where a relay does not answer.
func (h *Hook) carry() {
	if h.leaving() {
		h.leaveBy = time.Now().Add(h.inTime(4 * time.Second))
		h.behind = h.carryRound() > 0
		return
	}
	f, end := h.run("carry"), time.Now().Add(carryFor)
	for h.carryRound() > 0 {
		if !sys.Take(f, strconv.Itoa(selfPid()), func(p string) bool {
			pid, ok := sys.Uint(sys.Line(p, 1))
			age, _ := sys.Age(p)
			return !ok || !alive(int(pid)) || age > carryFor+time.Minute
		}) {
			return // another one is at it, and looks for new ones every time
		}
		left := 1
		for try := 0; left > 0 && time.Now().Before(end) && retrySleep(context.Background(), links.Jitter(carryWait(try))); try++ {
			left = h.carryRound()
		}
		_ = sys.Remove(f)
		if left > 0 {
			return
		}
		// Once more: one may have come while this one let go.
	}
}

// rounds: one round at a time in this process, whose jobs run side by side.
var rounds sync.Mutex

// carryRound says every end that is due once, and gives how many are left. A relay that does not answer holds nobody
// else's up.
func (h *Hook) carryRound() (left int) {
	rounds.Lock()
	defer rounds.Unlock()
	away := map[string]bool{}
	es, _ := os.ReadDir(h.runDir())
	for _, e := range es {
		rid, ok := strings.CutPrefix(e.Name(), "rl.")
		if !ok || !wire.IsHex(rid, 16) {
			continue
		}
		o, ok := readOwed(h.run(e.Name()))
		if !ok || time.Since(time.Unix(o.Until, 0)) > owedLife {
			_ = sys.Remove(h.run(e.Name()))
			continue
		}
		if out := h.fate(&o); out != "" && h.relayOver(rid, out) {
			h.log("relay fate rid="+rid, "why="+out)
			o, _ = readOwed(h.run(e.Name()))
		}
		if !o.due() {
			continue
		}
		if h.leaving() && time.Until(h.leaveBy) < time.Second {
			left++
			continue
		}
		mine := false
		o, _ = h.owing(rid, func(now *owed) bool {
			if mine = now.due() && !busyWith(now.Teller, now.TellAt); mine {
				now.Teller, now.TellAt = selfPid(), time.Now().Unix()
			}
			return mine
		})
		// Another one is at it: whether it lives to the end of that is seen in the next round.
		if o.due() && (!mine || !h.sayOver(&o, away)) {
			left++
		}
	}
	return left
}

// sayOver says the end of o to its relays that have not taken it; true when nothing of it is owed any more.
func (h *Hook) sayOver(o *owed, away map[string]bool) bool {
	var to []relay.Shown
	for _, w := range o.To {
		// Whoever sent it was killed over it: then every link may show it.
		if !w.May && o.Sender == 0 {
			continue
		}
		// A link whose file is gone or that was cut is nobody: a host that was taken off says nothing any more.
		if l, _ := links.Load(w.File, h.runDir()); l != nil && l.ID == w.ID && !slices.Contains(o.Told, l.URL) {
			to = append(to, relay.Shown{Link: l, Rid: w.Rid})
		}
	}
	all := true
	var mu sync.Mutex
	var wg sync.WaitGroup
	for _, same := range relay.By(to, func(s relay.Shown) *links.Link { return s.Link }) {
		if away[same[0].Link.URL] {
			all = false
			continue
		}
		wg.Go(func() {
			took, answers := h.sayTo(*o, same)
			mu.Lock()
			defer mu.Unlock()
			all = all && took
			if !answers {
				away[same[0].Link.URL] = true
			}
		})
	}
	wg.Wait()
	if all {
		h.owing(o.Rid, func(now *owed) bool {
			if now.Why != o.Why {
				all = false // another end came meanwhile: that one is owed now
				return false
			}
			if now.Said = now.Why; now.Why != inWindow {
				now.Rid = ""
			}
			return true
		})
	}
	return all
}

// sayTo says the end of o to links of one relay, and tells whether that took it, and whether it answers at all. Answers
// that nobody read come back for a window: the wait is over, so they are read now, and their devices hear that.
func (h *Hook) sayTo(o owed, to []relay.Shown) (took, answers bool) {
	url, why := to[0].Link.URL, o.Why
	for range 4 {
		r := h.sayEnd(context.Background(), &o, to, h.inTime(carryLimit))
		if r.Again() || r.Off() || failed(r) {
			return false, r.Code != 0
		}
		if len(r.Unread) == 0 {
			h.owing(o.Rid, func(now *owed) bool {
				if now.Why != why {
					return false // another end came meanwhile: that one is owed now
				}
				now.Told = append(now.Told, url)
				return true
			})
			return true, true
		}
		var read []string
		for _, a := range r.Unread {
			read = append(read, a.ID)
		}
		h.owing(o.Rid, func(now *owed) bool {
			now.Read = append(now.Read, read...)
			o.Read = now.Read
			return true
		})
	}
	return false, true
}

func failed(r relay.Reply) bool {
	for _, v := range r.Links {
		if v == "failed" {
			return true
		}
	}
	return false
}

// sayEnd is one call that says the end of o to links of one relay.
func (h *Hook) sayEnd(ctx context.Context, o *owed, to []relay.Shown, limit time.Duration) relay.Reply {
	v := relay.Over{Rid: o.Rid, Why: o.Why, Bell: o.Bell, To: to}
	switch o.Why {
	case "applied":
		v.By, v.ID = o.By, o.ID
	case inWindow:
		if o.Bell != "" {
			v.Read = o.Read
		}
	}
	r := relay.End(ctx, v, limit)
	h.log("end rid="+o.Rid, "why="+o.Why, "link="+to[0].Link.Short(), "links="+strconv.Itoa(len(to)), "http="+code3(r.Code), "unread="+strconv.Itoa(len(r.Unread)))
	for _, t := range to {
		h.saidOf(t.Link, r)
	}
	return r
}

// carryOn has a child carry what earlier ones left. Every hook of this host comes by here, and looks once a minute.
func (h *Hook) carryOn() {
	if slices.ContainsFunc(h.jobs, func(j Job) bool { return j.Kind == "results" }) {
		return // the child that says this run's own end looks at all of them
	}
	f := h.run("carry.at")
	if a, ok := sys.Age(f); ok && a >= 0 && a < time.Minute {
		return
	}
	es, _ := os.ReadDir(h.runDir())
	for _, e := range es {
		if rid, ok := strings.CutPrefix(e.Name(), "rl."); ok && wire.IsHex(rid, 16) {
			if o, ok := readOwed(h.run(e.Name())); !ok || o.due() || time.Since(time.Unix(o.Until, 0)) > owedLife || h.fate(&o) != "" {
				_ = sys.Write(f, "")
				h.later(Job{Kind: "results"})
				return
			}
		}
	}
}
