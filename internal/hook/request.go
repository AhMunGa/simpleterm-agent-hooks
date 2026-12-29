package hook

import (
	"context"
	"os"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/AhMunGa/simpleterm-agent-hooks/internal/jsonx"
	"github.com/AhMunGa/simpleterm-agent-hooks/internal/links"
	"github.com/AhMunGa/simpleterm-agent-hooks/internal/relay"
	"github.com/AhMunGa/simpleterm-agent-hooks/internal/sys"
	"github.com/AhMunGa/simpleterm-agent-hooks/internal/wire"
)

// reqLink is one link of a request.
type reqLink struct {
	l        *links.Link
	ans      answer
	took     bool // an answer (or none in time) is known
	nonce    string
	rid      string
	dec      bool
	meta     wire.Meta
	waiting  bool
	rejects  int
	inflight bool // a send on its way beside the loop: to a relay, or a replay to a tunnel that opened

	// Of a relay link that the request goes to (side.go).
	ev    *Event      // what it is asked with, nil: it is not
	drop  *relay.Drop // the answer that this asking refuses
	next  time.Time   // when it is asked again, zero: not
	tries int
	// unasked: its relay was switched off when the request began, and it was not tried yet.
	unasked bool
	lost    bool // a try got no answer: it may show the request
}

type gotVerdict struct {
	k  *reqLink
	v  verdict
	id string // of an answer that came through a relay
}

// request is a request that waits for a device (if/ssh-tunnel-wait#link-wait).
type request struct {
	h        *Hook
	ev, mode string
	alone    bool // simpleterm ask without a terminal: only a device can answer
	id, win  string
	base     string // the terminal-answer notes there were
	deadline time.Time
	links    []*reqLink
	ctx      context.Context
	got      chan gotVerdict
	pid      int // the agent, 0: not known
	w        standing
	parent   int
	shells   []int

	// Tunnels that open while it waits (relink.go).
	rl      *relinker
	replays chan replayed
	replayN int
	grace   bool           // wait relinkGrace for the app's next connection
	lost    time.Time      // when a tunnel's connection ended under the wait
	added   func(*reqLink) // simpleterm ask: a link the request goes to now

	// Its relays (side.go).
	began  time.Time
	bell   string          // where their answers are left, "": it does not go to a relay for an answer
	rung   chan rang       // what was read there
	hears  map[string]bool // the relays that are listened to
	queue  []gotVerdict    // answers that wait for the loop
	read   []string        // the ids of all that were judged
	usedID string          // the one that was used
	given  bool            // and the agent has it
	told   []string        // the relays that took a window (lastCall)
	due    bool            // an end is still to be said to relays
	rec    owed            // what was to be written down of it (askRelays)
	// unwritten: it could not be; bare: nor how it ended, so this run says that itself (finish).
	unwritten, bare bool
}

// stopped tells whether the agent ended this wait: it signalled the program, or ended the
// shell that runs it. The registered commands go on after the program (; exit 0), so the
// shell stays between the agent and the program and a signal to it alone comes no further.
func (r *request) stopped() bool {
	if r.ctx.Err() != nil || (r.parent > 0 && os.Getppid() != r.parent) {
		return true
	}
	for _, p := range r.shells {
		if !sys.Alive(p) {
			return true
		}
	}
	return false
}

// watch ends the wait when the agent did.
func (r *request) watch(cancel func()) {
	t := time.NewTicker(250 * time.Millisecond)
	defer t.Stop()
	for !r.stopped() {
		select {
		case <-t.C:
		case <-r.ctx.Done():
		}
	}
	cancel()
}

// ended tells how a wait that the agent ended is over.
func (r *request) ended() (choice, *reqLink, string) {
	if r.gone() {
		r.h.log("permission agent-gone")
		return choice{}, nil, "gone"
	}
	r.h.log("permission signal")
	return choice{}, nil, r.h.agent().cut()
}

// gone tells whether the agent's process ended.
func (r *request) gone() bool { return r.pid > 0 && !sys.Alive(r.pid) }

// Addressed is one result event for one link.
type Addressed struct {
	File string
	Ev   *Event
}

func has(list []string, v string) bool {
	for _, x := range list {
		if x == v {
			return true
		}
	}
	return false
}

// wait sends the request in Spec and waits per link (if/ssh-tunnel-wait#link-wait);
// then it prints the agent's answer, or nothing (its safe no-decision), and tells the
// links how the request ended.
//
//	shared   every link, decidable (Claude Code, OpenCode): the tunnels first, then the
//	         relays their answers leave, beside the wait on the tunnels
//	hidden   tunnels first; if one answered, the relays it leaves only get an alert
//	         without a nonce; otherwise the relay is decidable (Codex, agy)
//	relay    the relay only, decidable (agy after an unanswered probe)
//	agyplan  tunnels an alert (wait none); the relays decidable when no tunnel answered
//	         and agy_wait > 0, else an alert
//
// The agent's own window shows meanwhile in shared alone: there the hook goes on trying a relay
// that is away. Elsewhere it holds nobody up for one (reachable).
//
// Which relay links get it, and with fast, the tunnels' answers say (route).
func (h *Hook) wait(ev, mode string) {
	if len(h.Links) == 0 || h.Worker {
		h.keepAlert(h.Rid, h.agent().handed(h))
		h.send(ev, h.Rid, "all", "", "") // (a worker's: that it waits)
		return
	}
	limit := h.waitCap()
	// And what follows the wait: its end goes to the links.
	h.allow(time.Duration(limit)*time.Second + 20*time.Second)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	r := &request{h: h, ev: ev, mode: mode, id: h.Spec.S("req.id"), win: h.Spec.S("req.win"), base: h.resNotes(),
		// The limit counts from the hook's start.
		deadline: time.Unix(h.Start+limit, 0), ctx: ctx, got: make(chan gotVerdict, 4*links.Max),
		parent: os.Getppid()}
	r.pid, r.shells = agentPid()
	r.ready()
	h.RidUsed = true
	r.w = h.agent().shown(h, r.pid, r.id)
	// The agent may end the wait (Claude Code when a turn is interrupted, the OpenCode
	// bridge when its prompt was answered): print nothing, leave the decision to it.
	stop := sys.OnEnd(cancel)
	defer stop()
	// An agent that is gone is an error of the write then, and not this run's end (print).
	defer sys.KeepOnPipe()()
	go r.watch(cancel)
	// The first look at the agent's window, before anything is sent: a link can take
	// seconds to answer, and an answer at the terminal in that time would leave no look
	// with the window open.
	r.w.answered()
	r.links = h.linksFor(r.patient())
	// A tunnel that opens while the request waits gets it too, where the hook waits on the
	// tunnels (agy's relay and plan modes do not). Waited for after a lost connection only where
	// the agent's own window shows meanwhile.
	if r.mode == "shared" || r.mode == "hidden" {
		r.relink(r.mode == "shared")
	}
	h.hold(r.id)
	r.sendAll()
	for _, k := range r.links {
		r.poll(k)
	}
	c, from, out := r.loop()
	if out == inWindow && from == nil {
		// The time is over: what was answered until now still counts.
		r.lastCall(func(g gotVerdict) bool {
			d, res := r.judge(g.k, g.v)
			if res != "apply" || r.stopped() || h.answeredLocally(r.base, h.Start, h.FP) {
				return false
			}
			c, from, r.usedID = d, g.k, g.id
			return true
		})
	}
	cancel()
	r.w.leave(out == inWindow && c.act == "")
	if from != nil && c.act != "" {
		if s := h.agent().give(h, c); s != "" {
			r.relaysOver("applied", from)
			h.answer()
			if h.print(s) != nil {
				_, _, out = r.ended()
				r.relaysUnused()
				r.finish(out, nil, "")
				return
			}
			h.log("permission", c.act)
			r.given = true
			r.finish("applied", from, c.act)
			return
		}
	}
	if out == inWindow && from == nil {
		h.log("permission no-decision")
		r.alertUnheard()
	}
	h.undecided()
	r.finish(out, nil, "")
}

// linksFor are the links of a request. patient: one whose relay is switched off is among them, and tried once that may be
// over (if/relay-bell#hook).
func (h *Hook) linksFor(patient bool) (out []*reqLink) {
	for _, f := range h.Links {
		l := h.loadLink(f)
		if l == nil && patient {
			if off, _ := links.Load(f, h.runDir()); off != nil && h.relayIsOff(off) {
				l = off
			}
		}
		if l != nil {
			out = append(out, &reqLink{l: l})
		}
	}
	return out
}

// patient tells whether the user is asked where the request came from all the while: then the hook holds nobody up, and
// goes on trying a relay that is away.
func (r *request) patient() bool { return r.mode == "shared" && !r.alone }

func (r *request) left() time.Duration {
	return min(max(time.Until(r.deadline), time.Second), 20*time.Second)
}

// sendAll sends the request. A relay link gets it with fast where the tunnels were asked and
// none took it: no device will tell the relay it showed it (if/relay-http#fast).
func (r *request) sendAll() {
	h := r.h
	switch r.mode {
	case "shared":
		r.pass(true, "")
		r.askRelays(r.route(), "")
	case "relay":
		// After agy's probe of the tunnels: none answered.
		r.askRelays(route{fast: r.tunnels()}, "")
	case "hidden":
		r.pass(true, "")
		if r.tunnelTook() {
			// The app is connected: other devices get an alert without buttons, so a
			// decision there is never left unheard.
			r.alertRelays("question", r.route())
		} else {
			r.askRelays(r.route(), "")
		}
	case "agyplan":
		r.pass(false, "none")
		if !r.tunnelTook() && h.waitCap() > 0 {
			r.askRelays(r.route(), "hidden")
		} else {
			r.alertRelays(r.ev, r.route())
		}
	}
}

// holds are the relay links the alert levels keep the request from.
func (r *request) holds() holds { return r.h.holdRelays(r.ev, r.h.Rid) }

// route is what the tunnels' answers to the request say of its relay links (routeOf).
func (r *request) route() route {
	var told []answer
	for _, k := range r.links {
		if k.l.Tunnel && k.took {
			told = append(told, k.ans)
		}
	}
	return routeOf(told)
}

// relays are the request's relay links that the levels (hold) and route rt leave, those the route
// leaves out logged.
func (r *request) relays(rt route, hold holds) (left []*reqLink) {
	for _, k := range r.links {
		switch {
		case k.l.Tunnel, hold[k.l.ID]:
		case rt.skip[k.l.ID]:
			r.h.log("route ev="+r.ev, "skip link="+k.l.Short())
		default:
			left = append(left, k)
		}
	}
	return left
}

// alertRelays has the background child send the relay links route rt leaves a copy nobody
// can decide.
func (r *request) alertRelays(ev string, rt route) {
	h, hold := r.h, r.holds()
	left := r.relays(rt, hold)
	if len(left) == 0 {
		return
	}
	o := owed{Rid: h.Rid, Until: time.Now().Unix(), Later: true}
	for _, k := range left {
		o.To = append(o.To, owe{File: k.l.File, ID: k.l.ID, Rid: h.Rid})
	}
	h.owes(o)
	e := h.newEvent(ev, h.Rid)
	e.WaitOv, e.Fast, e.NoTunnel = "none", rt.fast, !r.tunnels()
	h.later(Job{Kind: "send", Ev: e, Scope: "relay", Hold: hold, Skip: rt.ids()})
	h.flush()
}

// alertUnheard has the background child send the request once more, as an alert nobody can decide,
// to every relay link that did not say what became of it when the wait ended by itself
// (if/relay-wait-ends#window). The end of the wait takes a send still on its way with it (its
// context): one that had not left yet, on a machine slow to start the hook or a network slow to
// connect, reached nobody, while the agent goes on asking in its own window. No other hook would
// tell it: this one took the question (askOnce). The copy has the rid of the first, and a relay
// that got that one after all answers with what became of it and rings nobody again.
func (r *request) alertUnheard() {
	byRid := map[string][]*reqLink{}
	for _, k := range r.links {
		if k.unheard() {
			r.h.log("permission unheard link=" + k.l.Short())
			byRid[k.rid] = append(byRid[k.rid], k)
		}
	}
	for rid, ks := range byRid {
		e := r.h.newEvent("question", rid)
		e.WaitOv, e.Fast, e.NoTunnel = "none", r.route().fast, !r.tunnels()
		skip := map[string]bool{}
		for _, k := range r.links {
			if !k.l.Tunnel && !slices.Contains(ks, k) {
				skip[k.l.ID] = true
			}
		}
		r.h.later(Job{Kind: "send", Ev: e, Scope: "relay", Hold: r.holds(), Skip: route{skip: skip}.ids()})
	}
}

// unheard tells whether a relay link that was asked did not say yet what became of it.
func (k *reqLink) unheard() bool {
	return k.ev != nil && (k.inflight || !k.took || k.ans.again())
}

// pass sends the request to the tunnels, side by side.
func (r *request) pass(dec bool, waitOv string) {
	var wg sync.WaitGroup
	for _, k := range r.links {
		if k.l.Tunnel {
			wg.Go(func() { r.send(k, r.h.Rid, dec, waitOv, 5*time.Second) })
		}
	}
	wg.Wait()
}

func newNonce() string {
	if n := sys.TestEnv("NONCE"); n != "" {
		return n
	}
	return wire.RandHex(16)
}

// send sends the request to a tunnel.
func (r *request) send(k *reqLink, rid string, dec bool, waitOv string, limit time.Duration) {
	e := r.event(rid, dec, waitOv, false)
	k.rid = rid
	body, meta := r.h.seal(k.l, e)
	if k.meta = meta; body == "" {
		r.note(k, answer{push: "seal"}, "", false)
		return
	}
	r.note(k, r.h.post(r.ctx, k.l, r.ev, body, limit), e.Nonce, dec)
}

// event is the request as it goes to a link now: decidable (dec) with a nonce and the time the
// hook still waits for it.
func (r *request) event(rid string, dec bool, waitOv string, fast bool) *Event {
	e := r.h.newEvent(r.ev, rid)
	e.WaitOv, e.Fast, e.NoTunnel = waitOv, fast, !r.tunnels()
	if dec {
		e.Nonce, e.WaitSec, e.Bell = newNonce(), r.waitSec(), r.bell
	}
	return e
}

// waitSec is how many seconds the hook still waits for a decision, counted from the time of an
// event made now (its ts): wait_sec of a copy with a nonce (if/event-v2-request#wait-sec), so the
// app knows when the request's buttons stop counting. 1 at least.
func (r *request) waitSec() int64 { return max(r.deadline.Unix()-r.h.Now, 1) }

// note keeps what a link answered.
func (r *request) note(k *reqLink, a answer, nonce string, dec bool) {
	k.ans, k.took, k.nonce, k.dec = a, true, nonce, dec
}

// tunnels tells whether the request has a tunnel link.
func (r *request) tunnels() bool {
	for _, k := range r.links {
		if k.l.Tunnel {
			return true
		}
	}
	return false
}

func (r *request) tunnelTook() bool {
	for _, k := range r.links {
		if k.l.Tunnel && k.took && k.ans.ok() {
			return true
		}
	}
	return false
}

// poll waits on a tunnel that took the request to wait on.
func (r *request) poll(k *reqLink) {
	if !k.took || k.ans.push != "sent" || !k.dec {
		return
	}
	k.waiting = true
	l, rid, nonce, step := k.l, k.rid, k.nonce, r.h.pollWait()
	go func() { r.got <- gotVerdict{k: k, v: r.h.poll(r.ctx, l, rid, nonce, r.deadline, step)} }()
}

// loop waits for the first decision that applies, or for what ends the wait: out is
// window (handed back to the agent's window), terminal or gone.
func (r *request) loop() (c choice, from *reqLink, out string) {
	h := r.h
	local := func() bool { return h.answeredLocally(r.base, h.Start, h.FP) }
	tick := time.NewTicker(time.Second)
	defer tick.Stop()
	for {
		// Decisions first, as they come.
		for g, ok := r.verdict(); ok; g, ok = r.verdict() {
			c, res := r.judge(g.k, g.v)
			switch res {
			case "apply", "window":
				if r.stopped() {
					return r.ended()
				}
				if local() {
					return choice{}, nil, "terminal"
				}
				r.usedID = g.id
				return c, g.k, "window"
			case "bad", "changed":
				r.reject(g, res)
			}
		}
		if r.ctx.Err() != nil {
			return r.ended()
		}
		r.askAgain()
		waiting := r.answerable(r.patient()) > 0 || r.reconnecting()
		switch {
		case local() || h.heldEnded():
			h.log("permission answered-at-terminal")
			return choice{}, nil, "terminal"
		case !waiting:
			// (A poll ends at the deadline itself.)
			if !time.Now().Add(time.Second).Before(r.deadline) {
				h.log("permission timeout")
			}
			return choice{}, nil, "window"
		case r.answered():
			return choice{}, nil, "terminal"
		case r.gone():
			h.log("permission agent-gone")
			return choice{}, nil, "gone"
		case !time.Now().Before(r.deadline):
			h.log("permission timeout")
			return choice{}, nil, "window"
		}
		r.more(tick.C)
	}
}

// more waits for what comes next: a verdict, which the caller takes then (verdict), a tunnel that
// opened, what a relay said, or the next tick.
func (r *request) more(tick <-chan time.Time) {
	select {
	case g := <-r.got:
		g.k.waiting = false
		r.heard(g)
		r.queue = append(r.queue, g)
	case l := <-r.foundLinks():
		r.replay(l)
	case d := <-r.replays:
		r.replayDone(d)
	case b := <-r.rung:
		r.hear(b)
	case <-tick:
	case <-r.ctx.Done():
	}
}

// verdict is the next one that nobody has judged; false: there is none now.
func (r *request) verdict() (g gotVerdict, ok bool) {
	for len(r.queue) == 0 {
		select {
		case g := <-r.got:
			g.k.waiting = false
			r.heard(g)
			return g, true
		default:
			return g, false
		}
	}
	g, r.queue = r.queue[0], r.queue[1:]
	return g, true
}

// answerable is the number of links that an answer may still come by. A relay that did not take the request yet
// counts for awayWait, and for the whole time where the hook holds nobody up (patient).
func (r *request) answerable(patient bool) (n int) {
	for _, k := range r.links {
		if k.waiting || (k.inflight && k.l.Tunnel) ||
			(k.ev != nil && (k.inflight || !k.next.IsZero()) && (patient || time.Since(r.began) < awayWait())) {
			n++
		}
	}
	return n
}

// awayWait is how long a relay that is not reached, at its limit or stumbling holds up an agent that asks in its own
// window only after the hook (if/relay-bell#hook).
func awayWait() time.Duration { return testSeconds("AWAY", 10) }

// answered tells whether the agent's own window shows that the user answered there.
func (r *request) answered() bool {
	how := r.w.answered()
	if how != "" {
		r.h.log("permission answered-at-terminal (" + how + ")")
	}
	return how != ""
}

// judge checks the decision a link brought (if/event-decision#validation): apply,
// window (nothing to print: an allow of a question without its choice), bad, changed, or none.
func (r *request) judge(k *reqLink, v verdict) (choice, string) {
	h, m := r.h, k.meta
	id := m.Req
	if id == "" {
		id = r.id
	}
	aff := m.Aff
	if _, now := h.agent().others(h, id); now != nil {
		aff = now
	}
	switch {
	case v.r == "invalid" || (v.r != "none" && v.x == "bad"):
		return choice{}, "bad"
	case v.r != "allow" && v.r != "deny":
		return choice{}, "none"
	}
	if v.x != "ok" {
		// No extension (an alert's quick action): the decision's default meaning for the
		// request.
		c := choice{act: "allow"}
		switch {
		case v.r == "deny":
			c.act = "deny"
		case m.Win == "question":
			return choice{}, "window"
		case m.Win == "plan":
			c.act, c.mode = "plan_approve", "default"
		}
		if len(aff) > 0 && c.act == "deny" && len(h.others(id)) > 0 {
			return choice{}, "changed"
		}
		if len(m.Can) > 0 && !has(m.Can, c.act) {
			return choice{}, "bad"
		}
		return c, "apply"
	}
	// The extension (if/event-decision#dext-plaintext).
	ext := jsonx.Facts(v.p)
	x := jsonx.Map(ext)
	if x["v"].V != "1" || x["rid"].V != k.rid || x["nonce"].V != k.nonce || x["decision"].V != v.r {
		return choice{}, "bad"
	}
	// The request the user saw.
	if id == "" || x["req"].V != id {
		return choice{}, "changed"
	}
	c := choice{act: x["act"].V}
	if !has(m.Can, c.act) {
		return choice{}, "bad"
	}
	want := "deny"
	switch c.act {
	case "allow", "allow_scope", "allow_edit", "answer", "plan_approve", "form_accept":
		want = "allow"
	}
	if v.r != want {
		return choice{}, "bad"
	}
	switch c.act {
	case "allow_scope":
		n, ok := sys.Uint(x["scope"].V)
		if !ok || x["scope"].T != 'r' || n >= int64(m.Scopes) {
			return choice{}, "bad"
		}
		// The agent's own index, where there is a map (Claude Code's suggestions;
		// OpenCode's scope is its one pattern list).
		if len(m.Smap) > 0 {
			if n >= int64(len(m.Smap)) {
				return choice{}, "bad"
			}
			c.orig = m.Smap[n]
		}
	case "plan_approve":
		if c.mode = x["mode"].V; c.mode != "" && !has(m.Modes, c.mode) {
			return choice{}, "bad"
		}
	case "deny_reason", "plan_refine":
		if l := x["reason"]; l.T == 's' {
			c.reason = l.V
		}
		if c.reason == "" || len(c.reason) > 6000 {
			return choice{}, "bad"
		}
	case "answer":
		if c.answers = picked(h.Facts, ext, h.agent().questions(), m.Qs); c.answers == "" {
			return choice{}, "bad"
		}
	}
	// The other requests that this decision also settles were
	// all seen.
	if has(aff, c.act) {
		var seen []string
		for _, l := range ext {
			if strings.HasPrefix(l.P, "seen.") {
				seen = append(seen, l.V)
			}
		}
		for _, o := range append(h.others(id), id) {
			if !has(seen, o) {
				return choice{}, "changed"
			}
		}
	}
	return c, "apply"
}

// result is how a request ended for one tunnel (if/ssh-tunnel-wait#resolved).
func (r *request) result(k *reqLink, scope, out, what string) *Event {
	return r.h.resultEvent(byForm, scope, r.id, k.rid, out, what)
}

// resultEvent is a resolved event; on: what tells that the request is over.
func (h *Hook) resultEvent(on basis, scope, id, rrid, out, what string) *Event {
	// Every caller has made the common fields by now (a no-op then); should one ever not have,
	// the end still carries them rather than going without.
	h.common()
	x := []wire.Param{{K: "res.scope", V: scope}, {K: "res.req", V: id}, {K: "res.rrid", V: rrid}, {K: "res.out", V: out}}
	switch out {
	case "applied":
		x = at(x, "res.act", what)
	case "window":
		x = at(x, "res.win", what)
	}
	s := wire.MakeSpec(h.Facts, h.AT, rests(on, x))
	return &Event{Rid: wire.RandHex(8), Ev: "resolved", TS: itoa(time.Now().Unix()), Spec: &s, NoMsg: true}
}

// finish tells every link that took the request how it ended, in the background: the tunnels first,
// then the relays. from is the link whose decision applied.
func (r *request) finish(out string, from *reqLink, act string) {
	// Another hook of its session (its sub-agent's) ended it meanwhile, and tells every link.
	other := r.h.heldEnded()
	if !other && (out != inWindow || r.id == "") {
		other = !r.h.letGo()
	}
	if other {
		out = ""
	}
	due := r.relaysOver(out, from)
	var to []Addressed
	if !other && r.id != "" {
		// Handed back to the window: it stays on the devices until the session's next ending hook
		// (if/relay-wait-ends#window).
		if out == inWindow {
			r.keep()
		}
		to = r.ends(out, from, act)
	}
	if due && r.bare {
		c := *r.h
		c.leaveBy = time.Now().Add(lastShort) // (an agent may read its answer only at the hook's end)
		due = !c.sayOver(&r.rec, map[string]bool{})
	}
	if len(to) > 0 || due {
		r.h.later(Job{Kind: "results", To: to})
	}
}

// told tells whether tunnel k hears how the request ended: one that took it, or a replay still on
// its way (the app may show it).
func (k *reqLink) told() bool { return k.l.Tunnel && ((k.took && k.ans.ok()) || k.inflight) }

// ends are the request-level results of an end, one for every tunnel that is told.
func (r *request) ends(out string, from *reqLink, act string) (to []Addressed) {
	for _, k := range r.links {
		if !k.told() {
			continue
		}
		o, what := out, act
		if out == "applied" && k != from {
			o, what = "other", ""
		}
		if o == "window" {
			what = r.win
		}
		to = append(to, Addressed{k.l.File, r.result(k, "req", o, what)})
	}
	return to
}

// sendResults sends result events to tunnels, side by side: one that never answers delays no other's
// end.
func (h *Hook) sendResults(to []Addressed) {
	var wg sync.WaitGroup
	for _, a := range to {
		if l := h.loadLink(a.File); l != nil && l.Tunnel {
			wg.Go(func() { h.ingest(context.Background(), l, a.Ev, 0) })
		}
	}
	wg.Wait()
}

// reject: a decision was dropped (bad or changed, if/event-decision#link-result). That
// link's wait ends; a tunnel hears it at once and gets the request again under a new rid,
// 3 times at most. A relay link gets it again when the request changed; an answer there that is not
// signed right is passed over.
func (r *request) reject(g gotVerdict, why string) {
	h, k := r.h, g.k
	h.log("decision link="+k.l.Short(), "dropped:", why)
	if k.l.Tunnel {
		h.ingest(r.ctx, k.l, r.result(k, "link", why, ""), 5*time.Second)
	} else if k.waiting = false; why != "changed" {
		return
	}
	if k.rejects >= 3 || h.answeredLocally(r.base, h.Start, h.FP) {
		return
	}
	k.rejects++
	if others, settle := h.agent().others(h, r.id); settle != nil {
		// The other open requests as they are now.
		var f []jsonx.Line
		for _, l := range h.Facts {
			if !strings.HasPrefix(l.P, "others.") {
				f = append(f, l)
			}
		}
		for n, o := range others {
			f = append(f, jsonx.Line{P: "others." + itoa(int64(n)), T: 's', V: o})
		}
		h.Facts = f
		h.respec()
	}
	if !k.l.Tunnel {
		r.askAnew(k, g.id)
		return
	}
	r.send(k, wire.RandHex(8), true, "", 5*time.Second)
	r.poll(k)
}
