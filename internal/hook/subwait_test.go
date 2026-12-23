package hook

import (
	"encoding/json"
	"fmt"
	"math/rand/v2"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/AhMunGa/simpleterm-agent-hooks/internal/links"
	"github.com/AhMunGa/simpleterm-agent-hooks/internal/wire"
)

// subWorld plays an agent, its windows and the processes of its hooks: each job runs in this process,
// under a pid of its own, and can be killed between two of its looks.
type subWorld struct {
	t      *testing.T
	h      *Hook // the session's own run
	plain  string
	tun    *links.Link
	agent  int // its process
	wg     sync.WaitGroup
	asks   []*subAsk
	runs   int // times the session began to wait
	mu     sync.Mutex
	next   int
	killed map[int]bool
	shut   bool // the test is over: so is every process
	up     map[string]bool
	maybe  map[string]time.Time // until then nobody knows whether the window is this one's
	wrong  map[string]time.Time // until then another's window looks like this one's
	may    []subAsker           // who may have asked
}

type subAsk struct {
	id, kind string
	rid      string // of its call, or its request
	c        *Hook
	r        *request // held: while its hook waits
}

// fakeAgent is the adapter of the world: the engine asks it as any other.
type fakeAgent struct {
	script
	w *subWorld
}

func (f fakeAgent) asks(*Hook) []subAsker { return f.w.may }
func (f fakeAgent) watch(h *Hook) Watch   { return Watch{Pid: f.w.agent, At: h.Start, Asked: h.SubID} }
func (fakeAgent) handed(*Hook) string     { return "n" }

func (fakeAgent) doing(*Hook, string, int) (string, int64) { return "", 0 }
func (fakeAgent) ends(h *Hook) ending {
	return map[string]ending{"Tool": {what: endCall, out: "terminal"}, "Prompt": {what: endTurn, out: "terminal"},
		"SubDone": {what: endTurn, out: "terminal"}}[h.Event]
}
func (f fakeAgent) window(h *Hook, w *Watch) window {
	return window{first: 2 * time.Second, misses: 2, lost: 3, kind: "agy_seen", match: "n",
		every: func(time.Duration) time.Duration { return 4 * time.Millisecond },
		over:  func() bool { return !f.w.stands(w.Asked) && f.w.until(w.Asked).IsZero() },
		look: func(bool) see {
			f.w.mu.Lock()
			maybe := f.w.maybe[w.Asked]
			f.w.mu.Unlock()
			switch until := f.w.until(w.Asked); {
			case time.Now().Before(maybe):
				return seeMaybe
			case f.w.stands(w.Asked) || time.Now().Before(until):
				return seeMine
			case !until.IsZero():
				return seeOther
			}
			return seeNone
		}}
}

func newSubWorld(t *testing.T) *subWorld {
	w := &subWorld{t: t, h: costRun(t), plain: t.TempDir(), next: 1 << 30, killed: map[int]bool{}, up: map[string]bool{},
		wrong: map[string]time.Time{}, maybe: map[string]time.Time{}}
	for k, v := range map[string]string{"PLAIN": w.plain, "SUB_GRACE": "0.25", "SUB_SURE": "0.02", "RID": "", "TMS": "", "TS": ""} {
		t.Setenv("SIMPLETERM_HOOK_TEST_"+k, v)
	}
	costLink(t, w.h, idR, newFake(t).URL, false, false)
	costSession(t, w.h, "needs-reply")
	w.tun = costLink(t, w.h, idT, newFake(t).URL, false, true)
	w.h.Agent, w.h.AwSid, w.h.AwWho = "fake", "s1", "m"
	oldSpawn, oldPid, oldAlive, oldPause, oldBooted := spawnFed, selfPid, alive, pause, booted
	agents["fake"] = fakeAgent{w: w}
	spawnFed = func(_ string, _ *os.File, args ...string) error {
		w.wg.Go(func() { RunJobs(args[1]) })
		return nil
	}
	selfPid = func() int { w.mu.Lock(); defer w.mu.Unlock(); w.next++; return w.next }
	alive = func(pid int) bool { w.mu.Lock(); defer w.mu.Unlock(); return pid > 1<<30 && !w.killed[pid] && !w.shut }
	pause = func(self int, d time.Duration) {
		time.Sleep(d)
		if !alive(self) {
			runtime.Goexit()
		}
	}
	w.agent = selfPid()
	t.Cleanup(func() {
		w.mu.Lock()
		w.shut = true
		w.mu.Unlock()
		w.wg.Wait()
		spawnFed, selfPid, alive, pause, booted = oldSpawn, oldPid, oldAlive, oldPause, oldBooted
		delete(agents, "fake")
	})
	return w
}

func (w *subWorld) stands(id string) bool { w.mu.Lock(); defer w.mu.Unlock(); return w.up[id] }
func (w *subWorld) until(id string) time.Time {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.wrong[id]
}
func (w *subWorld) set(id string, up bool) { w.mu.Lock(); defer w.mu.Unlock(); w.up[id] = up }
func (w *subWorld) kill(pid int)           { w.mu.Lock(); defer w.mu.Unlock(); w.killed[pid] = true }

func (w *subWorld) standing() (n int) {
	for _, a := range w.asks {
		if w.stands(a.id) {
			n++
		}
	}
	return n
}

// ask: a new sub-agent asks, its window comes up. No hook tells that it does (call), a hook tells it
// (told), or the hook waits for the answer itself (held).
func (w *subWorld) ask(kind string) *subAsk {
	a := w.make(kind)
	c := a.c
	w.set(a.id, true)
	switch kind {
	case "call":
		c.mayAsk("n", c.agent().watch(c))
	case "told":
		c.keepAlert(c.Rid, "n")
		c.alert("question")
	case "held":
		c.hold("req-" + a.id)
		c.deliver(&Job{Kind: "send", Ev: c.newEvent("question", c.Rid), Scope: "tunnel"})
		a.r = &request{h: c, id: "req-" + a.id, w: untold{},
			links: []*reqLink{{l: w.tun, took: true, ans: answer{code: 200, push: "sent"}, rid: c.Rid}}}
	}
	c.flush()
	return a
}

// make is a new sub-agent, before it asks.
func (w *subWorld) make(kind string) *subAsk {
	if w.standing() == 0 {
		w.runs++
	}
	c := *w.h
	a := &subAsk{id: "sub" + strconv.Itoa(len(w.asks)+1), kind: kind, c: &c}
	c.SubID, c.AwWho, c.Rid, c.jobs = a.id, "a"+a.id, wire.RandHex(8), nil
	c.Common, c.AT = false, nil
	c.prep(nil)
	a.rid = c.Rid
	w.asks = append(w.asks, a)
	return a
}

// end: the user answered. Another window that stands is known by then, or it would be a wait of its own: its
// process had its first look.
func (w *subWorld) end(a *subAsk) {
	if !w.stands(a.id) {
		return
	}
	for end := time.Now().Add(20 * time.Second); w.unseen(a) && time.Now().Before(end); {
		time.Sleep(2 * time.Millisecond)
	}
	w.set(a.id, false)
	if a.r != nil {
		a.r.finish("terminal", nil, "")
		a.r = nil
		a.c.flush()
	}
}

// unseen tells whether one stands beside a that no process looked at yet.
func (w *subWorld) unseen(a *subAsk) bool {
	subs, _, _, _ := w.heard()
	for _, b := range w.asks {
		up, _ := filepath.Glob(w.h.run("up.s1." + b.rid))
		if b != a && w.stands(b.id) && (subs[b.id] == nil || len(subs[b.id].asked) == 0) && len(up) == 0 {
			return true
		}
	}
	return false
}

// hookEnds: a hook of the sub-agent says that it is over, before anything saw it.
func (w *subWorld) hookEnds(a *subAsk) {
	for end := time.Now().Add(20 * time.Second); w.unseen(a) && time.Now().Before(end); {
		time.Sleep(2 * time.Millisecond)
	}
	x := *a.c
	x.jobs, x.held, x.Watch, x.Event = nil, false, Watch{}, "SubDone"
	x.waitEnds()
	x.flush()
	w.end(a)
}

// hand: the hook that waited is out of time, and the agent's window has the request.
func (w *subWorld) hand(a *subAsk) {
	if a.r != nil && w.stands(a.id) {
		a.r.finish("window", nil, "")
		a.r = nil
		a.c.flush()
	}
}

// gone are the records of the requests that were handed over, once the process that goes with each has put its
// number in: that is the last write, so a time set after it stays.
func (w *subWorld) gone() []subWait {
	w.t.Helper()
	for end := time.Now().Add(8 * time.Second); time.Now().Before(end); time.Sleep(2 * time.Millisecond) {
		ws := w.h.subWaits("s1")
		if len(ws) > 0 && !slices.ContainsFunc(ws, func(s subWait) bool { return s.how != "left" || s.pid == 0 }) {
			return ws
		}
	}
	w.t.Fatal("no process goes with what was handed over")
	return nil
}

// killOne kills the process that goes with a request. The window stands on: any hook of the session
// finds it out.
func (w *subWorld) killOne(a *subAsk) {
	for _, s := range w.h.subWaits("s1") {
		if s.sub == a.id && s.pid > 0 {
			w.kill(s.pid)
			a.r = nil
		}
	}
	w.session("Tool")
}

// killAgent: every window is gone with it, and so are the hooks that wait.
func (w *subWorld) killAgent() {
	w.kill(w.agent)
	for _, a := range w.asks {
		w.set(a.id, false)
		if a.r != nil {
			for _, s := range w.h.subWaits("s1") {
				if s.sub == a.id && s.pid > 0 {
					w.kill(s.pid)
				}
			}
			a.r = nil
		}
	}
	w.session("Tool")
	w.agent = selfPid()
}

// session runs a hook of the session itself.
func (w *subWorld) session(ev string) {
	x := *w.h
	x.Event, x.jobs = ev, nil
	x.waitEnds()
	x.flush()
}

type subHeard struct{ asked, over []string }

// heard is what the links got: of each sub-agent, of the session's alert for them, and of its own waits.
func (w *subWorld) heard() (subs map[string]*subHeard, alert, own subHeard, bad []string) {
	subs = map[string]*subHeard{}
	es, _ := os.ReadDir(w.plain)
	of := map[string]string{}
	type ev struct {
		Rid, Ev, Sid, Msg string
		Sub               *struct{ ID string }
		Res               *struct{ Rrid, Req, Out string }
	}
	var ends, relay []ev
	seen := map[string]bool{}
	for _, e := range es {
		p := strings.Split(e.Name(), ".")
		if len(p) < 3 || strings.HasSuffix(e.Name(), ".jsonl") {
			continue
		}
		b, _ := os.ReadFile(filepath.Join(w.plain, e.Name()))
		var j ev
		if json.Unmarshal(b, &j) != nil {
			continue // (being written)
		}
		tunnel := strings.HasPrefix(idT, p[0])
		if !tunnel {
			if j.Sub != nil {
				bad = append(bad, "the relay got "+e.Name())
			}
			if j.Ev == "resolved" {
				relay = append(relay, j)
			}
			continue
		}
		if j.Sid != "s1" {
			bad = append(bad, e.Name()+" has sid "+j.Sid)
		}
		switch {
		case seen[j.Rid]:
		case j.Ev == "resolved":
			if j.Res.Out != "window" {
				ends = append(ends, j)
			}
		case j.Sub != nil:
			if subs[j.Sub.ID] == nil {
				subs[j.Sub.ID] = &subHeard{}
			}
			subs[j.Sub.ID].asked = append(subs[j.Sub.ID].asked, j.Rid)
			of[j.Rid] = j.Sub.ID
		case j.Msg == "own":
			own.asked = append(own.asked, j.Rid)
			of[j.Rid] = "own"
		case j.Ev == "question":
			alert.asked = append(alert.asked, j.Rid)
			of[j.Rid] = "alert"
		}
		seen[j.Rid] = true
	}
	for _, j := range ends {
		switch who := of[j.Res.Rrid]; {
		case who == "alert":
			alert.over = append(alert.over, j.Res.Rrid)
		case who == "own":
			own.over = append(own.over, j.Res.Rrid)
		case subs[who] != nil:
			subs[who].over = append(subs[who].over, j.Res.Rrid)
		default:
			bad = append(bad, "an end of nothing: "+j.Res.Rrid)
		}
		if j.Res.Req == "" {
			bad = append(bad, "an end that names no request")
		}
	}
	for _, j := range relay {
		if who := of[j.Res.Rrid]; who != "alert" && who != "own" {
			bad = append(bad, "the relay got an end of "+who+" "+j.Res.Rrid)
		}
	}
	return subs, alert, own, bad
}

// agrees: every window that stands was told once, every one that closed is taken back once, and
// the session alerts as long as one stands, once.
func (w *subWorld) agrees() (why string) {
	subs, alert, _, bad := w.heard()
	if len(bad) > 0 {
		return strings.Join(bad, "; ")
	}
	for _, a := range w.asks {
		id := a.id
		s := subs[id]
		if s == nil {
			s = &subHeard{}
		}
		up := w.stands(id)
		switch {
		case len(s.asked) > 1, up && len(s.asked) != 1:
			return fmt.Sprintf("%s (%s) told %d times", id, a.kind, len(s.asked))
		case up && len(s.over) != 0, !up && len(s.over) != len(s.asked):
			return fmt.Sprintf("%s (%s) stands %v, told %d, taken back %d", id, a.kind, up, len(s.asked), len(s.over))
		}
	}
	if up, n := len(alert.asked)-len(alert.over), w.standing(); up != min(n, 1) {
		return fmt.Sprintf("%d stand, %d alerts of the session do", n, up)
	}
	if len(alert.asked) > w.runs {
		return fmt.Sprintf("the session alerted %d times for %d waits", len(alert.asked), w.runs)
	}
	return ""
}

func (w *subWorld) rest(did []string) {
	w.t.Helper()
	why := "?"
	for end := time.Now().Add(8 * time.Second); time.Now().Before(end); time.Sleep(10 * time.Millisecond) {
		if why = w.agrees(); why == "" {
			// And it stays so.
			time.Sleep(60 * time.Millisecond)
			if why = w.agrees(); why == "" {
				return
			}
		}
	}
	l, _ := os.ReadFile(filepath.Join(w.h.StDir, "agent-hook.log"))
	es, _ := os.ReadDir(w.h.runDir())
	var fs []string
	for _, e := range es {
		fs = append(fs, e.Name())
	}
	w.t.Fatalf("%s\nafter %s\nrun: %s\nlog: %s", why, strings.Join(did, ", "), strings.Join(fs, " "), l[max(0, len(l)-1500):])
}

// Sub-agents ask and are answered in any order, side by side, beside a session that goes on, asks for
// itself and ends its turns; hooks hand their request over, and processes are killed. Every window
// that stands is told once, every one that closed is taken back, the session alerts once while one
// stands, and its own waits are nobody else's.
func TestSubWaitsAnyOrder(t *testing.T) {
	seeds, _ := strconv.Atoi(os.Getenv("SUBWAIT_SEEDS"))
	for seed := range max(seeds, 16) {
		t.Run(strconv.Itoa(seed), func(t *testing.T) {
			w := newSubWorld(t)
			rnd := rand.New(rand.NewPCG(uint64(seed), 7))
			var did []string
			owns := 0
			for range 24 {
				var a *subAsk
				if len(w.asks) > 0 {
					a = w.asks[rnd.IntN(len(w.asks))]
				}
				op := rnd.IntN(13)
				switch {
				case op < 4 || a == nil:
					kind := []string{"call", "told", "held"}[rnd.IntN(3)]
					did = append(did, w.ask(kind).id+" asks ("+kind+")")
				case op < 7:
					did = append(did, "answered "+a.id)
					w.end(a)
				case op == 7:
					did = append(did, "a hook ends "+a.id)
					w.hookEnds(a)
				case op == 8:
					did = append(did, "handed over "+a.id)
					w.hand(a)
				case op == 9:
					if w.stands(a.id) {
						w.rest(did)
						did = append(did, "killed the process of "+a.id)
						w.killOne(a)
					}
				case op == 10:
					x := *w.h
					x.Rid, x.MsgF = wire.RandHex(8), "own"
					x.prep(nil)
					x.keepAlert(x.Rid, "n")
					x.alert("question")
					x.flush()
					owns++
					did = append(did, "the session asks")
				case op == 11 && rnd.IntN(3) == 0:
					w.rest(did)
					did = append(did, "killed the agent")
					w.killAgent()
				default:
					did = append(did, "the session's next prompt")
					w.session("Prompt")
				}
				if rnd.IntN(3) == 0 {
					w.rest(did)
				} else {
					time.Sleep(time.Duration(rnd.IntN(25)) * time.Millisecond)
				}
			}
			for _, a := range w.asks {
				w.end(a)
			}
			w.session("Prompt")
			w.rest(append(did, "all answered"))
			if _, _, own, _ := w.heard(); len(own.asked) != owns || len(own.over) != owns {
				t.Errorf("the session's own: asked %d, told %d, taken back %d\nafter %s", owns, len(own.asked), len(own.over), strings.Join(did, ", "))
			}
			left := func() (left []string) {
				fs, _ := filepath.Glob(filepath.Join(w.h.runDir(), "*"))
				for _, f := range fs {
					if b := filepath.Base(f); strings.HasPrefix(b, "aw.") || strings.HasPrefix(b, "sh.") || strings.HasPrefix(b, "up.") {
						left = append(left, b)
					}
				}
				return left
			}
			// (The last process may have the lock yet.)
			for end := time.Now().Add(8 * time.Second); len(left()) > 0 && time.Now().Before(end); {
				time.Sleep(10 * time.Millisecond)
			}
			if l := left(); len(l) > 0 {
				t.Errorf("left: %s", strings.Join(l, " "))
			}
		})
	}
}

// The process of the only request there is is killed: the next hook of the session starts another, which
// sees the answer. With its agent killed too, the request is over.
func TestSubWaitsKilled(t *testing.T) {
	for _, kind := range []string{"call", "told", "held"} {
		t.Run(kind, func(t *testing.T) {
			w := newSubWorld(t)
			a := w.ask(kind)
			w.rest([]string{kind + " asks"})
			w.killOne(a)
			w.rest([]string{kind + " asks", "its process is killed"})
			w.end(a)
			w.rest([]string{kind + " asks", "its process is killed", "answered"})
			w.ask(kind)
			w.rest([]string{"another " + kind + " asks"})
			w.killAgent()
			w.rest([]string{"another " + kind + " asks", "its agent is killed"})
		})
	}
}

// In doubt a prompt is the session's own: a window that looks like the call's for a moment is told of
// nobody, and one that several may have asked for rings as the session's.
func TestSubWaitsDoubt(t *testing.T) {
	w := newSubWorld(t)
	t.Setenv("SIMPLETERM_HOOK_TEST_SUB_SURE", "0.05")
	a := w.make("call")
	w.runs--
	w.wrong[a.id] = time.Now().Add(20 * time.Millisecond)
	a.c.mayAsk("n", a.c.agent().watch(a.c))
	a.c.flush()
	time.Sleep(200 * time.Millisecond)
	w.rest([]string{"another's window comes up beside its call"})
	for name, c := range map[string]struct {
		may  []subAsker
		want string
	}{
		"nobody":                    {nil, ""},
		"one sub-agent":             {[]subAsker{{id: "a"}}, "a"},
		"the session":               {[]subAsker{{}}, ""},
		"the session, a sub-agent":  {[]subAsker{{}, {id: "a"}}, ""},
		"one of several sub-agents": {[]subAsker{{id: "a"}, {id: "b"}}, ""},
	} {
		h := *w.h
		w.may = c.may
		if h.whoAsks(); h.SubID != c.want {
			t.Errorf("%s: the prompt is of %q", name, h.SubID)
		}
	}
}

// Windows that come up at the same moment are one wait of the session, and one that is ended by several
// hooks at once is taken back once.
func TestSubWaitsAtOnce(t *testing.T) {
	together := func(n int, do func(k int)) {
		var ready, done sync.WaitGroup
		start := make(chan struct{})
		for k := range n {
			ready.Add(1)
			done.Go(func() { ready.Done(); <-start; do(k) })
		}
		ready.Wait()
		close(start)
		done.Wait()
	}
	w := newSubWorld(t)
	for range 6 {
		var as []*subAsk
		for range 6 {
			a := w.make("told")
			w.runs = max(w.runs-1, 0)
			as = append(as, a)
		}
		w.runs++
		for _, a := range as {
			w.set(a.id, true)
		}
		together(len(as), func(k int) {
			c := as[k].c
			c.keepAlert(c.Rid, "n")
			c.alert("question")
			c.flush()
		})
		w.rest([]string{"six ask at once"})
		for _, a := range as {
			w.set(a.id, false)
		}
		together(3*len(as), func(k int) {
			x := *as[k%len(as)].c
			x.jobs, x.Watch, x.Event = nil, Watch{}, "SubDone"
			x.waitEnds()
			x.flush()
		})
		w.rest([]string{"six ask at once", "each is ended by three hooks"})
	}
}

// The hook that told of a request was killed before it told the session's alert: right after the record, or
// with the alert about to go. The session's next hook does.
func TestSubWaitsCutShort(t *testing.T) {
	for _, about := range []bool{false, true} {
		w := newSubWorld(t)
		a := w.ask("told")
		w.rest([]string{"asks"})
		w.hookEnds(a)
		w.rest([]string{"asks", "ended"})
		a = w.make("told")
		w.set(a.id, true)
		s := subWait{file: a.c.waitFile(a.c.Rid), key: "s1", id: "s1", sub: a.id, awSid: a.c.AwSid, awWho: a.c.AwWho, how: "left", w: a.c.agent().watch(a.c)}
		if err := s.change(a.c.Rid + "\nn\nl " + a.c.Rid + " " + w.tun.File + "\n"); err != nil {
			t.Fatal(err)
		}
		a.c.alert("question")
		a.c.flush()
		if about {
			pid := selfPid()
			w.kill(pid)
			if err := os.WriteFile(w.h.run("sh.s1"), []byte(wire.RandHex(8)+"\ns1\n"+strconv.Itoa(pid)+"\n"), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		w.session("Tool")
		w.rest([]string{"asks, and its hook is killed at once", "the session's next hook"})
		if a.c.settle("s1", a.c.Rid); !about {
			w.rest([]string{"another hook alerted for it before its own did"})
		}
		w.hookEnds(a)
		w.rest([]string{"asks, and its hook is killed at once", "the session's next hook", "ended"})
	}
}

// The next window came up, and is looked at for whose it is, as the one before it goes: the session waits on,
// and says so once, however long that look and the telling take.
func TestSubWaitsNext(t *testing.T) {
	w := newSubWorld(t)
	t.Setenv("SIMPLETERM_HOOK_TEST_SUB_SURE", "1.2")
	a := w.ask("told")
	w.rest([]string{"asks"})
	w.ask("call")
	w.end(a) // (its alert would go after 0.25 s)
	time.Sleep(600 * time.Millisecond)
	if _, alert, _, _ := w.heard(); len(alert.asked) != 1 || len(alert.over) != 0 {
		t.Errorf("alerted %d times, taken back %d", len(alert.asked), len(alert.over))
	}
	w.rest([]string{"asks", "the next asks", "the first is answered"})
}

// A request comes between the end of the last one and the word of it: the same wait.
func TestSubWaitsBetween(t *testing.T) {
	w := newSubWorld(t)
	w.ask("told")
	w.rest([]string{"asks"})
	if err := os.Remove(w.h.subWaits("s1")[0].file); err != nil { // (over, before it settles)
		t.Fatal(err)
	}
	w.ask("told")
	time.Sleep(100 * time.Millisecond)
	w.session("Tool")
	time.Sleep(400 * time.Millisecond)
	if _, alert, _, _ := w.heard(); len(alert.asked) != 1 || len(alert.over) != 0 {
		t.Errorf("alerted %d times, taken back %d", len(alert.asked), len(alert.over))
	}
}

// The next window came up as the one before it went, and it takes a while to tell that it is the next
// call's (Claude Code): the session waits on.
func TestSubWaitsMaybe(t *testing.T) {
	w := newSubWorld(t)
	a := w.ask("told")
	w.rest([]string{"asks"})
	b := w.make("call")
	w.set(b.id, true)
	w.mu.Lock()
	w.maybe[b.id] = time.Now().Add(900 * time.Millisecond)
	w.mu.Unlock()
	b.c.mayAsk("n", b.c.agent().watch(b.c))
	b.c.flush()
	w.end(a) // (its alert would go after 0.25 s)
	time.Sleep(600 * time.Millisecond)
	if subs, alert, _, _ := w.heard(); subs[b.id] != nil || len(alert.asked) != 1 || len(alert.over) != 0 {
		t.Errorf("told %v, alerted %d times, taken back %d", subs[b.id], len(alert.asked), len(alert.over))
	}
	w.rest([]string{"asks", "the next one may ask", "the first is answered"})
}

// A request that may have been allowed long ago ends: nothing the user knew of waited, so the next one alerts
// at once, though it comes in the same moment.
func TestSubWaitsOldEnds(t *testing.T) {
	w := newSubWorld(t)
	a := w.ask("held")
	a.c.Watch.Blind = true
	w.hand(a)
	w.rest([]string{"handed over"})
	for _, s := range w.gone() {
		old := time.Now().Add(-2 * subBlind)
		if err := os.Chtimes(s.file, old, old); err != nil {
			t.Fatal(err)
		}
	}
	w.end(a)
	for end := time.Now().Add(8 * time.Second); len(w.h.subWaits("s1")) > 0 && time.Now().Before(end); {
		time.Sleep(time.Millisecond)
	}
	w.ask("told")
	w.rest([]string{"handed over", "it ends long after", "another asks at once"})
	if _, alert, _, _ := w.heard(); len(alert.asked) != 2 || len(alert.over) != 1 {
		t.Errorf("alerted %d times, taken back %d", len(alert.asked), len(alert.over))
	}
}

// Windows refuses to move or remove a file that another process reads just then: the end of a request is told
// all the same.
func TestSubWaitsEndWhileRead(t *testing.T) {
	w := newSubWorld(t)
	a := w.ask("told")
	w.rest([]string{"asks"})
	f, err := os.Open(w.h.subWaits("s1")[0].file)
	if err != nil {
		t.Fatal(err)
	}
	time.AfterFunc(150*time.Millisecond, func() { _ = f.Close() })
	w.hookEnds(a)
	w.rest([]string{"asks", "ended while another reads the record"})
}

// After a restart another process may have the number of the one that went with a request: the record is of the
// time before, so nothing waits, and the next window alerts.
func TestSubWaitsRestart(t *testing.T) {
	w := newSubWorld(t)
	a := w.ask("told")
	w.rest([]string{"asks"})
	w.set(a.id, false)
	for _, s := range w.h.subWaits("s1") {
		w.kill(s.pid)
		time.Sleep(50 * time.Millisecond)
		w.mu.Lock()
		delete(w.killed, s.pid) // (another process has its number)
		w.mu.Unlock()
	}
	started := time.Now().Add(time.Minute)
	booted = func() time.Time { return started }
	w.session("Tool")
	w.rest([]string{"asks", "the machine starts again", "a hook"})
	booted = func() time.Time { return time.Time{} }
	w.ask("told")
	w.rest([]string{"asks", "the machine starts again", "a hook", "another asks"})
}

// The sub-agent ended as its hook ran out of time: the request is not handed to a window any more.
func TestSubWaitsHandedLate(t *testing.T) {
	w := newSubWorld(t)
	a := w.ask("held")
	w.rest([]string{"asks"})
	r := a.r
	a.r = nil
	w.hookEnds(a)
	r.keep()
	w.rest([]string{"asks", "its sub-agent ends", "handed over"})
	if n := len(w.h.subWaits("s1")); n != 0 {
		t.Errorf("%d records left", n)
	}
}

// A request that may have been allowed long ago, for all that can be seen (Watch.Blind), counts for a
// while only: the next one alerts anew, and the alert before is taken back.
func TestSubWaitsBlind(t *testing.T) {
	w := newSubWorld(t)
	a := w.ask("held")
	a.c.Watch.Blind = true
	w.hand(a)
	w.rest([]string{"handed over"})
	for _, s := range w.gone() {
		old := time.Now().Add(-2 * subBlind)
		if err := os.Chtimes(s.file, old, old); err != nil {
			t.Fatal(err)
		}
	}
	w.runs++
	w.ask("told")
	w.rest([]string{"handed over", "long after, another asks"})
	if _, alert, _, _ := w.heard(); len(alert.asked) != 2 {
		t.Errorf("alerted %d times", len(alert.asked))
	}
}

// Every file of the hook goes through sys, which tries again where Windows refuses it for a moment.
func TestFilesThroughSys(t *testing.T) {
	fs, _ := filepath.Glob("*.go")
	for _, f := range fs {
		if b, _ := os.ReadFile(f); !strings.HasSuffix(f, "_test.go") && (strings.Contains(string(b), "os.Rename(") || strings.Contains(string(b), "os.Remove(")) {
			t.Errorf("%s moves or removes a file by os", f)
		}
	}
}

// The agents that the engine knows are those that setup puts our files into (internal/setup/agents.go,
// which starts from this package).
func TestAgentsOfSetup(t *testing.T) {
	b, err := os.ReadFile("../setup/agents.go")
	if err != nil {
		t.Fatal(err)
	}
	_, table, ok := strings.Cut(string(b), "var agents = []agent{\n")
	table, _, _ = strings.Cut(table, "\n}")
	apps := map[string]bool{}
	for name, a := range agents {
		if _, is := a.(script); is || a.app() == "script" {
			continue
		}
		if apps[a.app()] = true; !strings.Contains(table, strconv.Quote(a.app())) {
			t.Errorf("setup does not know %s", name)
		}
	}
	if n := strings.Count(table, "\n") + 1; !ok || n != len(apps) {
		t.Errorf("setup knows %d agents, the engine %d", n, len(apps))
	}
}

// The engine knows no agent by name: what one does differently is in its file.
func TestEngineNamesNoAgent(t *testing.T) {
	files, _ := filepath.Glob("*.go")
	// Nor does it call what is in one agent's file, but for the answers that every agent has.
	var own []string
	for _, f := range files {
		if strings.HasPrefix(f, "agent_") && !strings.HasSuffix(f, "_test.go") {
			b, _ := os.ReadFile(f)
			for _, m := range regexp.MustCompile("(?m)^func (?:\\(h \\*Hook\\) )?([A-Za-z0-9]+)\\(").FindAllSubmatch(b, -1) {
				own = append(own, string(m[1]))
			}
		}
	}
	calls := regexp.MustCompile("(?m)(?:^|[^.\\w]|\\b[a-z]\\.)(" + strings.Join(own, "|") + ")\\(")
	for _, f := range files {
		if f == "agents.go" || strings.HasPrefix(f, "agent_") || strings.HasSuffix(f, "_test.go") {
			continue
		}
		b, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		for _, m := range calls.FindAllStringSubmatch(regexp.MustCompile("(?m)//.*$").ReplaceAllString(string(b), ""), -1) {
			t.Errorf("%s calls %s, which is one agent's", f, m[1])
		}
		for name, a := range agents {
			if _, ok := a.(script); ok {
				continue
			}
			if strings.Contains(string(b), strconv.Quote(name)) {
				t.Errorf("%s names %q", f, name)
			}
		}
	}
}
