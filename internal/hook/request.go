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
	waiting  bool
	rejects  int
	inflight bool // a send on its way beside the loop: to a relay, or a replay to a tunnel that opened
	again    bool // a relay that gets a copy from the background child (alertUnheard)
}

type gotVerdict struct {
	k *reqLink
	v verdict
}

// request is a request that waits for a device (if/ssh-tunnel-wait#link-wait).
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
//	         without a nonce; otherwise the relay is decidable (Codex, agy)
//	relay    the relay only, decidable (agy after an unanswered probe)
//	agyplan  tunnels an alert (wait none); the relays decidable when no tunnel answered
//	         and agy_wait > 0, else an alert
//
// Which relay links get it, and with fast, the tunnels' answers say (route).
func (h *Hook) wait(ev, mode string) {
	limit := h.waitCap(h.Agent)
	// And what follows the wait: its end goes to the links.
	h.allow(time.Duration(limit)*time.Second + 20*time.Second)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	r := &request{h: h, ev: ev, mode: mode, id: h.Spec.S("req.id"), win: h.Spec.S("req.win"), base: h.resNotes(),
		// The limit counts from the hook's start.
		deadline: time.Unix(h.Start+limit, 0), ctx: ctx, got: make(chan gotVerdict, 4*links.Max),
		w: &claudeWindow{h: h}, parent: os.Getppid()}
	r.w.pid, r.shells = agentPid()
	h.RidUsed = true
	r.pending = h.Agent == "opencode" && has(h.openOthers(""), r.id)
	if h.Agent == "claude" {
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
	// the agent's own window shows meanwhile.
	if r.mode == "shared" || r.mode == "hidden" {
		r.relink(r.mode == "shared")
	}
	h.subStands(h.Rid, os.Getpid())
	r.sendAll()
	for _, k := range r.links {
		r.poll(k)
	}
	c, from, out := r.loop()
	cancel()
	r.w.dropMark()
	if from != nil && c.act != "" {
		if s := h.emit(c); s != "" {
			h.answer()
			h.print(s)
			h.log("permission", c.act)
			r.finish("applied", from, c.act)
			return
		}
	}
	if out == "window" && from == nil {
		h.log("permission no-decision")
		r.alertUnheard()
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

// relaysLater sends the request, decidable, to the relay links route rt leaves, each beside
// the loop, which takes its answer as it comes (replayDone, as a replay's) and waits on it
// then. Until then the link is one the request goes to (marked) and one in flight: the wait
// does not end for want of a link, and an end reaches it. A link the route leaves out is not
// the request's: no send, no wait, no end.
func (r *request) relaysLater(rt route) {
	h := r.h
	left := r.relays(rt, r.holds())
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
		e := r.event(h.Rid, true, "", rt.fast)
		k.marked, k.inflight, k.rid = true, true, h.Rid
		// The guard of simpleterm ask hears of it before it goes.
		if r.added != nil {
			r.added(k)
		}
		go func() {
			d := r.sealPost(&c, k.l, e, true, 20*time.Second)
			d.k = k
			r.replays <- d
		}()
	}
}

// alertRelays has the background child send the relay links route rt leaves a copy nobody
// can decide.
func (r *request) alertRelays(ev string, rt route) {
	left := r.relays(rt, r.holds())
	if len(left) == 0 {
		return
	}
	for _, k := range left {
		k.marked, k.rid = true, r.h.Rid
	}
	e := r.h.newEvent(ev, r.h.Rid)
	e.WaitOv, e.Fast, e.NoTunnel = "none", rt.fast, !r.tunnels()
	r.h.later(Job{Kind: "send", Ev: e, Scope: "relay", Hold: r.holds(), Skip: rt.ids()})
	r.h.flush()
}

// alertUnheard has the background child send the request once more, as an alert nobody can decide,
// to every relay link that did not say it has it when the wait ended by itself (unheard). The end
// of the wait takes a send still on its way with it (its context): one that had not left yet, on a
// machine slow to start the hook or a network slow to connect, reached nobody, while the agent
// goes on asking in its own window. No other hook would tell it: this one took the question
// (askOnce). The copy has the rid of the first, and a relay that got that one after all answers
// with what it did for it: no second push (if/relay-http#ingest-order).
func (r *request) alertUnheard() {
	var to []Addressed
	for _, k := range r.links {
		if !k.unheard() {
			continue
		}
		e := r.h.newEvent("question", k.rid)
		e.WaitOv, e.Fast, e.NoTunnel = "none", r.route().fast, !r.tunnels()
		r.h.log("permission unheard link=" + k.l.Short())
		k.again = true
		to = append(to, Addressed{k.l.File, e})
	}
	if len(to) > 0 {
		r.h.later(Job{Kind: "results", To: to})
	}
}

// unheard tells whether a relay link the request went to gave no answer yet, or one that a send in
// the background would try again (post): none at all, a proxy's 408 or a 5xx.
func (k *reqLink) unheard() bool {
	return !k.l.Tunnel && (k.inflight || (k.took && retryOK(k.ans.code) && k.ans.push != "seal"))
}

// pass sends the request to the links of a kind, side by side; fast to a relay link.
func (r *request) pass(scope string, dec bool, waitOv string, limit time.Duration, fast bool) {
	var hold holds
	if scope != "tunnel" {
		hold = r.holds()
	}
	var wg sync.WaitGroup
	for _, k := range r.links {
		if (scope == "tunnel" && !k.l.Tunnel) || (scope == "relay" && k.l.Tunnel) || hold[k.l.ID] {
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
	e := r.event(rid, dec, waitOv, fast)
	k.rid = rid
	d := r.sealPost(r.h, k.l, e, dec, limit)
	k.meta = d.meta
	r.note(k, d.a, d.nonce, d.dec)
}

// event is the request as it goes to a link now: decidable (dec) with a nonce and the time the
// hook still waits for it.
func (r *request) event(rid string, dec bool, waitOv string, fast bool) *Event {
	e := r.h.newEvent(r.ev, rid)
	e.WaitOv, e.Fast, e.NoTunnel = waitOv, fast, !r.tunnels()
	if dec {
		e.Nonce, e.WaitSec = newNonce(), r.waitSec()
	}
	return e
}

// waitSec is how many seconds the hook still waits for a decision, counted from the time of an
// event made now (its ts): wait_sec of a copy with a nonce (if/event-v2-request#wait-sec), so the
// app knows when the request's buttons stop counting. 1 at least.
func (r *request) waitSec() int64 { return max(r.deadline.Unix()-r.h.Now, 1) }

// sealPost seals event e for link l and posts it. It changes nothing of the request, so it may
// go beside the loop, with h a copy of the run then.
func (r *request) sealPost(h *Hook, l *links.Link, e *Event, dec bool, limit time.Duration) replayed {
	body, meta := h.seal(l, e)
	if body == "" {
		return replayed{a: answer{push: "seal"}}
	}
	a := h.post(r.ctx, l, r.ev, body, limit)
	return replayed{a: a, nonce: e.Nonce, meta: meta, dec: dec}
}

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

// poll waits on a link that took the request to wait on.
func (r *request) poll(k *reqLink) {
	if !k.took || k.ans.push != "sent" || !k.dec {
		return
	}
	k.waiting = true
	l, rid, nonce, step := k.l, k.rid, k.nonce, r.h.pollWait()
	go func() { r.got <- gotVerdict{k, r.h.poll(r.ctx, l, rid, nonce, r.deadline, step)} }()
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
		waiting := false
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
// window (nothing to print: an allow of a question without its choice), bad, changed, or none.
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
		// No extension (an alert's quick action): the decision's default meaning for the
		// request.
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
		f := askFields{path: "questions", q: "question", label: "label", free: true}
		if h.Agent == "claude" {
			f.path, f.object = "tool_input.questions", true
		}
		if c.answers = answers(h.Facts, ext, f, m.Qs); c.answers == "" {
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
	s := wire.MakeSpec(h.Facts, h.AT, x)
	return &Event{Rid: wire.RandHex(8), Ev: "resolved", TS: itoa(time.Now().Unix()), Spec: &s, NoMsg: true,
		RRid: rrid, Applied: scope == "req" && out == "applied"}
}

// finish tells every link that took the request how it ended, in the background. from
// is the link whose decision applied.
func (r *request) finish(out string, from *reqLink, act string) {
	if out != "window" || r.id == "" || r.h.AwSid == "" {
		r.h.subGone(r.h.Rid)
	}
	if r.id == "" {
		return
	}
	// Handed back to the window: its relay copies stay on the phones until the session's
	// next ending hook (if/relay-wait-ends#window).
	if out == "window" {
		r.keep()
		if rec := inputFile(r.h.TPath); rec != "" && r.h.Agent == "codex" && r.h.SubID != "" {
			if st, err := sys.Stat(rec); err == nil {
				r.h.later(Job{Kind: "cxwatch", A: []string{rec, itoa(int64(r.w.pid))}, N: st.Size()})
			}
		}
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
	case k.took && k.ans.ok(), k.inflight, k.again:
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
// link's wait ends; a tunnel hears it at once and gets the request again under a new rid,
// 3 times at most.
func (r *request) reject(k *reqLink, why string) {
	h := r.h
	h.log("decision link="+k.l.Short(), "dropped:", why)
	if !k.l.Tunnel {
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
