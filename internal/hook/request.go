package hook

import (
	"context"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/AhMunGa/simpleterm-agent-hooks/internal/jsonx"
	"github.com/AhMunGa/simpleterm-agent-hooks/internal/links"
	"github.com/AhMunGa/simpleterm-agent-hooks/internal/sys"
	"github.com/AhMunGa/simpleterm-agent-hooks/internal/wire"
)

// reqLink is one link of a request.
type reqLink struct {
	l        *links.Link
	ans      answer
	took     bool // an answer (or none in time) is known
	marked   bool // a relay the request goes to, whether or not it has answered yet
	nonce    string
	rid      string
	dec      bool
	meta     wire.Meta
	held     bool // a tunnel that holds it back for a wait the user is looking at
	waiting  bool
	rejects  int
	inflight bool // a replay on its way to a tunnel that opened while the request waits
}

type gotVerdict struct {
	k *reqLink
	v verdict
}

// request is a request that waits for a device (spec/request-wait#hook-wait).
type request struct {
	h        *Hook
	ev, mode string
	id, win  string
	base     string // the terminal-answer notes there were
	deadline time.Time
	links    []*reqLink
	ctx      context.Context
	got      chan gotVerdict
	w        *claudeWindow
	miss     int
	again    time.Time
	pending  bool // OpenCode's bridge listed the request when the wait began
	parent   int
	shells   []int

	// Tunnels that open while it waits (relink.go).
	rl      *relinker
	replays chan replayed
	replayN int
	grace   bool           // wait relinkGrace for the app's next connection
	lost    time.Time      // when a tunnel's connection ended under the wait
	added   func(*reqLink) // simpleterm ask: a link the request goes to now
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
	if r.w.pid > 0 && !sys.Alive(r.w.pid) {
		r.h.log("permission agent-gone")
		return choice{}, nil, "gone"
	}
	r.h.log("permission signal")
	// The bridge ends the hook when its prompt was answered.
	if r.h.Agent == "opencode" {
		return choice{}, nil, "terminal"
	}
	return choice{}, nil, "gone"
}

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
//	         without a nonce; otherwise the relay is decidable (Codex, agy, a Claude
//	         subagent)
//	relay    the relay only, decidable (agy after an unanswered probe)
//	agyplan  tunnels an alert (wait none); the fmt=2 relay decidable, the others an
//	         alert, only when no tunnel answered and agy_wait > 0
//
// Which relay links get it, and with fast, the tunnels' answers say (route).
func (h *Hook) wait(ev, mode string) {
	limit := h.waitCap(h.Agent)
	// A Claude Code subagent's request has no window in the terminal while it waits,
	// as for Codex, so at most 60 seconds (spec/request-wait-link#send-order).
	if h.Agent == "claude" && mode == "hidden" {
		limit = min(limit, testInt("SUB_CAP", 60))
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	r := &request{h: h, ev: ev, mode: mode, id: h.Spec.S("req.id"), win: h.Spec.S("req.win"), base: h.resNotes(),
		// The limit counts from the hook's start.
		deadline: time.Unix(h.Start+limit, 0), ctx: ctx, got: make(chan gotVerdict, 4*links.Max),
		w: &claudeWindow{h: h}, again: h.T0.Add(5 * time.Second), parent: os.Getppid()}
	r.w.pid, r.shells = agentPid()
	h.RidUsed = true
	r.pending = h.Agent == "opencode" && has(h.openOthers(""), r.id)
	// A subagent's request has no mark: its window opens after its hook ends [measured
	// 2.1.331], so a window the hook sees is another's.
	if h.Agent == "claude" && h.AgentID == "" {
		r.w.setMark()
	}
	// The agent may end the wait (Claude Code when a turn is interrupted, the OpenCode
	// bridge when its prompt was answered): print nothing, leave the decision to it.
	stop := sys.OnEnd(cancel)
	defer stop()
	go r.watch(cancel)
	// The first look at the agent's window, before anything is sent: a link can take
	// seconds to answer, and an answer at the terminal in that time would leave no look
	// with the window open.
	r.w.answered()
	for _, f := range h.Links {
		if l := h.loadLink(f); l != nil {
			r.links = append(r.links, &reqLink{l: l})
		}
	}
	// A tunnel that opens while the request waits gets it too, where the hook waits on the
	// tunnels (agy's relay and plan modes do not). Waited for after a lost connection only where
	// the agent's own window shows meanwhile (not a subagent's: its windows may open only after
	// the hook ends).
	if r.mode == "shared" || r.mode == "hidden" {
		r.relink(r.mode == "shared" && h.AgentID == "")
	}
	r.sendAll()
	for _, k := range r.links {
		r.poll(k)
	}
	c, from, out := r.loop()
	cancel()
	r.w.dropMark()
	if from != nil && c.act != "" {
		if s := h.emit(c); s != "" {
			h.answered = true
			h.print(s)
			h.log("permission", c.act)
			r.finish("applied", from, c.act)
			return
		}
	}
	if out == "window" && from == nil {
		h.log("permission no-decision")
	}
	h.agyDefault()
	r.finish(out, nil, "")
}

func (r *request) left() time.Duration {
	return min(max(time.Until(r.deadline), time.Second), 20*time.Second)
}

// sendAll sends the request. A relay link gets it with fast where the tunnels were asked and
// none took it: no device will tell the relay it showed it (if/relay-http#fast).
func (r *request) sendAll() {
	h := r.h
	switch r.mode {
	case "shared":
		// The tunnels answer at once; a relay may hold its answer seconds, and the tunnels
		// are waited on meanwhile.
		r.pass("tunnel", true, "", 5*time.Second, false)
		r.relaysLater(r.route())
	case "relay":
		// After agy's probe of the tunnels: none answered.
		r.pass("relay", true, "", r.left(), r.tunnels())
	case "hidden":
		r.pass("tunnel", true, "", 5*time.Second, false)
		if r.tunnelTook() {
			// The app is connected: other devices get an alert without buttons, so a
			// decision there is never left unheard.
			r.alertRelays("question", r.route())
		} else {
			r.pass("relay", true, "", r.left(), r.route().fast)
		}
	case "agyplan":
		r.pass("tunnel", false, "none", 5*time.Second, false)
		if !r.tunnelTook() && h.waitCap("agy") > 0 {
			r.pass("relay", true, "hidden", r.left(), r.route().fast)
		} else {
			r.alertRelays(r.ev, r.route())
		}
	}
}

// holds tells whether the session's alert level keeps the request from the relays.
func (r *request) holds() bool { return r.h.hasRelay() && r.h.holdRelays(r.ev, r.h.Rid) }

// route is what the tunnels' answers to the request say of its relay links (routeOf). A
// request waits on its tunnels and holds no relay's copy back: where a tunnel asks for a hold
// the relays get it now, without fast, so that the relay's seen wait still spares the device
// that holds it a second alert.
func (r *request) route() route {
	var ts []told
	for _, k := range r.links {
		if k.l.Tunnel && k.took {
			ts = append(ts, told{k.l, k.ans})
		}
	}
	rt := routeOf(ts)
	if rt.hold > 0 && !rt.skipAll {
		r.h.log("route ev="+r.ev, "hold"+itoa(int64(rt.hold))+": a request's relays now, without fast")
		rt.hold, rt.holders, rt.fast = 0, nil, false
	}
	return rt
}

// relays are the request's relay links that route rt leaves, the others logged.
func (r *request) relays(rt route) (left []*reqLink) {
	n := 0
	for _, k := range r.links {
		switch {
		case k.l.Tunnel:
			continue
		case rt.skip[k.l.ID]:
			r.h.log("route ev="+r.ev, "skip link="+k.l.Short())
		default:
			left = append(left, k)
		}
		n++
	}
	if rt.skipAll && n > 0 {
		r.h.log("route ev="+r.ev, "skip-all")
		return nil
	}
	return left
}

// relaysLater sends the request, decidable, to the relay links route rt leaves, each beside
// the loop, which takes its answer as it comes (replayDone, as a replay's) and waits on it
// then. Until then the link is one the request goes to (marked) and one in flight: the wait
// does not end for want of a link, and an end reaches it. A link the route leaves out is not
// the request's: no send, no wait, no end.
func (r *request) relaysLater(rt route) {
	h := r.h
	if rt.skipAll {
		r.relays(rt)
		return
	}
	if r.holds() {
		return
	}
	left := r.relays(rt)
	if len(left) == 0 {
		return
	}
	if r.replays == nil {
		r.replays = make(chan replayed, 2*links.Max)
	}
	// The sends get a copy of the run: the loop's goes on (a replay's new time).
	c := *h
	c.jobs = nil
	for _, k := range left {
		e, dec := r.event(k.l, h.Rid, true, "", rt.fast)
		k.marked, k.inflight, k.rid = true, true, h.Rid
		// The guard of simpleterm ask hears of it before it goes.
		if r.added != nil {
			r.added(k)
		}
		go func() {
			d := r.sealPost(&c, k.l, e, dec, 20*time.Second)
			d.k = k
			r.replays <- d
		}()
	}
}

// alertRelays has the background child send the relay links route rt leaves a copy nobody
// can decide.
func (r *request) alertRelays(ev string, rt route) {
	if rt.skipAll {
		r.relays(rt)
		return
	}
	if r.holds() {
		return
	}
	left := r.relays(rt)
	if len(left) == 0 {
		return
	}
	for _, k := range left {
		k.marked, k.rid = true, r.h.Rid
	}
	e := r.h.newEvent(ev, r.h.Rid)
	e.WaitOv, e.Fast = "none", rt.fast
	r.h.later(Job{Kind: "send", Ev: e, Scope: "relay", Skip: rt.ids()})
	r.h.flush()
}

// pass sends the request to the links of a kind, side by side; fast to a relay link.
func (r *request) pass(scope string, dec bool, waitOv string, limit time.Duration, fast bool) {
	if scope != "tunnel" && r.holds() {
		if scope == "relay" {
			return
		}
		scope = "tunnel"
	}
	var wg sync.WaitGroup
	for _, k := range r.links {
		if (scope == "tunnel" && !k.l.Tunnel) || (scope == "relay" && k.l.Tunnel) {
			continue
		}
		k.marked = !k.l.Tunnel
		wg.Go(func() { r.send(k, r.h.Rid, dec, waitOv, fast, limit) })
	}
	wg.Wait()
}

func newNonce() string {
	if n := sys.TestEnv("NONCE"); n != "" {
		return n
	}
	return wire.RandHex(16)
}

func (r *request) send(k *reqLink, rid string, dec bool, waitOv string, fast bool, limit time.Duration) {
	e, dec := r.event(k.l, rid, dec, waitOv, fast)
	k.rid = rid
	d := r.sealPost(r.h, k.l, e, dec, limit)
	k.meta = d.meta
	r.note(k, d.a, d.nonce, d.dec)
}

// event is the request as it goes to link l now, and whether it is decidable there. A
// question is decidable only where the receiver takes decisions on questions (fmt=2).
// Elsewhere it is an alert, and one whose window would hide while the hook waits does not
// wait.
func (r *request) event(l *links.Link, rid string, dec bool, waitOv string, fast bool) (*Event, bool) {
	if r.ev == "question" && !l.Fmt2 && dec {
		dec = false
		if waitOv == "hidden" {
			waitOv = "none"
		}
	}
	e := r.h.newEvent(r.ev, rid)
	e.WaitOv, e.Fast = waitOv, fast
	if dec {
		e.Nonce = newNonce()
	}
	return e, dec
}

// sealPost seals event e for link l and posts it. It changes nothing of the request, so it may
// go beside the loop, with h a copy of the run then.
func (r *request) sealPost(h *Hook, l *links.Link, e *Event, dec bool, limit time.Duration) replayed {
	body, meta := h.seal(l, e)
	if body == "" {
		return replayed{a: answer{push: "seal"}}
	}
	a := h.post(r.ctx, l, r.ev, body, limit)
	if a.code == 400 && a.err == "invalid-nh" && dec && !l.Tunnel {
		// The relay was rolled back (hist/relay-http#r-changes): the same rid once more,
		// not decidable, and no wait there.
		h.log("ingest invalid-nh link="+l.Short()+":", "again without a nonce")
		dec, e.Nonce = false, ""
		if body, meta = h.seal(l, e); body != "" {
			a = h.post(r.ctx, l, r.ev, body, limit)
		}
	}
	return replayed{a: a, nonce: e.Nonce, meta: meta, dec: dec}
}

// note keeps what a link answered.
func (r *request) note(k *reqLink, a answer, nonce string, dec bool) {
	k.ans, k.took, k.nonce, k.dec = a, true, nonce, dec
	k.held = a.ok() && a.held && a.push == "suppressed" && dec && k.l.Tunnel && k.l.Fmt2 && r.mode == "shared"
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

// poll waits on a link that took the request to wait on.
func (r *request) poll(k *reqLink) {
	if !k.took || k.ans.push != "sent" || !k.dec {
		return
	}
	k.waiting = true
	l, rid, nonce := k.l, k.rid, k.nonce
	go func() { r.got <- gotVerdict{k, r.h.poll(r.ctx, l, rid, nonce, r.deadline)} }()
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
		for more := true; more; {
			select {
			case g := <-r.got:
				g.k.waiting = false
				r.heard(g)
				c, res := r.judge(g.k, g.v)
				switch res {
				case "apply", "window":
					if r.stopped() {
						return r.ended()
					}
					if local() {
						return choice{}, nil, "terminal"
					}
					return c, g.k, "window"
				case "bad", "changed":
					r.reject(g.k, res)
				}
			default:
				more = false
			}
		}
		if r.ctx.Err() != nil {
			return r.ended()
		}
		waiting := r.heldAgain()
		for _, k := range r.links {
			waiting = waiting || k.waiting || k.inflight
		}
		waiting = waiting || r.reconnecting()
		switch {
		case !waiting:
			// (A poll ends at the deadline itself.)
			if !time.Now().Add(time.Second).Before(r.deadline) {
				h.log("permission timeout")
			}
			return choice{}, nil, "window"
		case local():
			h.log("permission answered-at-terminal")
			return choice{}, nil, "terminal"
		case r.w.answered():
			h.log("permission answered-at-terminal (window closed)")
			return choice{}, nil, "terminal"
		// Windows has no signal for the bridge to send.
		case sys.Windows && r.pending && !has(h.openOthers(""), r.id):
			h.log("permission answered-at-terminal (not pending)")
			return choice{}, nil, "terminal"
		case r.w.pid > 0 && !sys.Alive(r.w.pid):
			h.log("permission agent-gone")
			return choice{}, nil, "gone"
		case !time.Now().Before(r.deadline):
			h.log("permission timeout")
			return choice{}, nil, "window"
		}
		select {
		case g := <-r.got:
			r.got <- g // judged at the top
		case l := <-r.foundLinks():
			r.replay(l)
		case d := <-r.replays:
			r.replayDone(d)
		case <-tick.C:
		case <-r.ctx.Done():
		}
	}
}

// judge checks the decision a link brought (if/event-decision#validation): apply,
// window (nothing to print: an old app's allow of a question), bad, changed, or none.
func (r *request) judge(k *reqLink, v verdict) (choice, string) {
	h, m := r.h, k.meta
	id := m.Req
	if id == "" {
		id = r.id
	}
	aff := m.Aff
	// OpenCode settles the session's other open permission requests with always and
	// reject: these decisions are judged by the requests open now. A question's reject
	// settles only the question.
	if h.Agent == "opencode" && h.Event == "PermissionRequest" {
		aff = []string{"allow_scope", "deny", "deny_reason"}
	}
	switch {
	case v.r == "invalid" || (v.r != "none" && v.x == "bad"):
		return choice{}, "bad"
	case v.r != "allow" && v.r != "deny":
		return choice{}, "none"
	}
	if v.x != "ok" {
		// No extension (an older app, an alert's quick action): the decision's default
		// meaning for the request.
		c := choice{act: "allow"}
		switch {
		case v.r == "deny":
			c.act = "deny"
		case m.Win == "question":
			return choice{}, "window"
		case m.Win == "plan":
			c.act = "plan_approve"
			if h.Agent == "claude" {
				c.mode = "default"
			}
		}
		if len(aff) > 0 && c.act == "deny" && len(h.openOthers(id)) > 0 {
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
	// hist/event-decision#n10: the request the user saw.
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
		f := askFields{path: "questions", q: "question", label: "label", free: true}
		if h.Agent == "claude" {
			f.path, f.object = "tool_input.questions", true
		}
		if c.answers = answers(h.Facts, ext, f, m.Qs); c.answers == "" {
			return choice{}, "bad"
		}
	}
	// hist/event-decision#n10: the other requests that this decision also settles were
	// all seen.
	if has(aff, c.act) {
		var seen []string
		for _, l := range ext {
			if strings.HasPrefix(l.P, "seen.") {
				seen = append(seen, l.V)
			}
		}
		for _, o := range append(h.openOthers(id), id) {
			if !has(seen, o) {
				return choice{}, "changed"
			}
		}
	}
	return c, "apply"
}

// result is how a request ended for one link (if/ssh-tunnel-wait#resolved), nil when
// that link is not told: a relay hears only a request-level end that is not "window"
// (if/relay-wait-ends#decidable).
func (r *request) result(k *reqLink, scope, out, what string) *Event {
	if !k.l.Tunnel && (scope != "req" || out == "window") {
		return nil
	}
	return r.h.resultEvent(scope, r.id, k.rid, out, what)
}

func (h *Hook) resultEvent(scope, id, rrid, out, what string) *Event {
	x := []wire.Param{{K: "res.scope", V: scope}, {K: "res.req", V: id}, {K: "res.rrid", V: rrid}, {K: "res.out", V: out}}
	switch out {
	case "applied":
		x = at(x, "res.act", what)
	case "window":
		x = at(x, "res.win", what)
	}
	s := wire.MakeSpec(h.Facts, h.AT, x)
	return &Event{Rid: wire.RandHex(8), Ev: "resolved", TS: itoa(time.Now().Unix()), Spec: &s, NoMsg: true,
		RRid: rrid, Applied: scope == "req" && out == "applied"}
}

// finish tells every link that took the request how it ended, in the background. from
// is the link whose decision applied.
func (r *request) finish(out string, from *reqLink, act string) {
	if r.id == "" {
		return
	}
	// Handed back to the window: its relay copies stay on the phones until the session's
	// next ending hook (if/relay-wait-ends#window).
	if out == "window" {
		r.keep()
	}
	if to := r.ends(out, from, act); len(to) > 0 {
		r.h.later(Job{Kind: "results", To: to})
	}
}

// told tells whether link k hears how the request ended: one that took it, a replay still
// on its way (the app may show it), and a relay it went to that gave no HTTP answer (it may
// hold the request). Not a refusal, nor a send that was never made.
func (k *reqLink) told() bool {
	switch {
	case k.took && k.ans.ok(), k.inflight:
		return true
	case k.l.Tunnel || !k.marked:
		return false
	}
	return !k.took || (k.ans.code == 0 && k.ans.push != "seal")
}

// ends are the request-level results of an end, one for every link that is told.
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
		if e := r.result(k, "req", o, what); e != nil {
			to = append(to, Addressed{k.l.File, e})
		}
	}
	return to
}

// sendResults sends result events, tunnels first, those of a kind side by side: one
// that never answers delays no other's end.
func (h *Hook) sendResults(to []Addressed) {
	for _, tunnel := range [...]bool{true, false} {
		var wg sync.WaitGroup
		for _, a := range to {
			if l := h.loadLink(a.File); l != nil && l.Tunnel == tunnel {
				wg.Go(func() { h.ingest(context.Background(), l, a.Ev, 0) })
			}
		}
		wg.Wait()
	}
}

// reject: a decision was dropped (bad or changed, if/event-decision#link-result). That
// link's wait ends; a tunnel of a v2 app hears it at once and gets the request again
// under a new rid, 3 times at most.
func (r *request) reject(k *reqLink, why string) {
	h := r.h
	h.log("decision link="+k.l.Short(), "dropped:", why)
	if !k.l.Tunnel || !k.l.Fmt2 {
		return
	}
	if e := r.result(k, "link", why, ""); e != nil {
		h.ingest(r.ctx, k.l, e, 5*time.Second)
	}
	if k.rejects >= 3 || h.answeredLocally(r.base, h.Start, h.FP) {
		return
	}
	k.rejects++
	if h.Agent == "opencode" {
		// The other open requests as they are now.
		var f []jsonx.Line
		for _, l := range h.Facts {
			if !strings.HasPrefix(l.P, "others.") {
				f = append(f, l)
			}
		}
		for n, o := range h.openOthers(r.id) {
			f = append(f, jsonx.Line{P: "others." + itoa(int64(n)), T: 's', V: o})
		}
		h.Facts = f
		h.respec()
	}
	r.send(k, wire.RandHex(8), true, "", false, 5*time.Second)
	r.poll(k)
}

// heldAgain: tunnels that hold the request back for a wait the user is looking at
// (if/ssh-tunnel-wait#held) hear it again every 5 seconds while the agent's own window
// for it is open: one new rid for them all (the app shows a rid once), a new nonce
// each. True while one is kept.
func (r *request) heldAgain() bool {
	h := r.h
	var held []*reqLink
	for _, k := range r.links {
		if k.held {
			held = append(held, k)
		}
	}
	if len(held) == 0 {
		return false
	}
	drop := func(why string) bool {
		h.log("held: " + why + " (stop)")
		for _, k := range held {
			k.held = false
		}
		return false
	}
	if h.Agent != "claude" {
		return drop("no record of " + h.Agent + "'s window to tell it by")
	}
	// check is true while the window is open; keep while it is not known yet: a few
	// seconds for the agent to record it, then a few reads that fail in a row.
	st := r.w.look()
	switch st {
	case winOpen:
		r.miss = 0
	case winOther:
		return drop("unknown waitingFor \"" + r.w.unk + "\" for " + h.Tool)
	case winUnknown:
		r.miss++
		if (r.w.wat == "" && time.Now().Unix()-h.Start < 5) || (r.w.wat != "" && r.miss < 3) {
			return true
		}
		fallthrough
	default:
		return drop("the window is not open")
	}
	if time.Now().Before(r.again) {
		return true
	}
	r.again = time.Now().Add(5 * time.Second)
	// A fresh time: the tunnel takes events within 5 minutes of now.
	h.Now = time.Now().Unix()
	h.TS = h.Now
	h.respec()
	rid := wire.RandHex(8)
	type round struct {
		k           *reqLink
		body, nonce string
		meta        wire.Meta
	}
	var ready []round
	for _, k := range held {
		if l, _ := links.Load(k.l.File, h.runDir()); l == nil {
			k.held = false
			continue
		}
		e := h.newEvent(r.ev, rid)
		e.Nonce, e.WaitOv = newNonce(), ""
		if b, m := h.seal(k.l, e); b != "" {
			ready = append(ready, round{k, b, e.Nonce, m})
		}
	}
	// Answered at the terminal, or the agent gone: not sent; the loop ends the request
	// with what it finds.
	if len(ready) == 0 || h.answeredLocally(r.base, h.Start, h.FP) || (r.w.pid > 0 && !sys.Alive(r.w.pid)) {
		return true
	}
	var wg sync.WaitGroup
	for _, o := range ready {
		wg.Go(func() {
			h.log("held link="+o.k.l.Short(), "again")
			// Not ended by a signal: the results must name the rids the tunnels got.
			a := h.post(context.Background(), o.k.l, r.ev, o.body, 5*time.Second)
			o.k.rid, o.k.meta = rid, o.meta
			r.note(o.k, a, o.nonce, true)
		})
	}
	wg.Wait()
	for _, o := range ready {
		r.poll(o.k)
	}
	return true
}
