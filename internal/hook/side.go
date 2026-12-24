package hook

import (
	"context"
	"os"
	"slices"
	"strconv"
	"sync"
	"time"

	"github.com/AhMunGa/simpleterm-agent-hooks/internal/links"
	"github.com/AhMunGa/simpleterm-agent-hooks/internal/relay"
	"github.com/AhMunGa/simpleterm-agent-hooks/internal/sys"
	"github.com/AhMunGa/simpleterm-agent-hooks/internal/wire"
)

// The way to the relays (if/relay-http#host-endpoints): one call for one event and all links of a relay that want it
// alike. A tunnel is a device of its own and is asked by itself (send.go).

// told is what a relay said of an event for one link, and what the request looked like there.
type told struct {
	answer
	meta wire.Meta
}

// asking is what goes with an event that a hook waits on: how long, and the answer it refused.
type asking struct {
	wait int64
	drop *relay.Drop
}

// toRelays sends event e to relay links, those of one relay in one call, all relays side by side, and gives what became
// of it on each. Where h.retry is on (the background child, notify --strict) what no link took goes again, to those links
// alone: 3 tries at most within limit. Each try has the same rid, which a relay takes once (if/relay-http#ingest-order).
func (h *Hook) toRelays(ctx context.Context, e *Event, ls []*links.Link, q asking, limit time.Duration) map[string]told {
	type one struct {
		relay.Env
		fast bool
	}
	out := map[string]told{}
	var all []one
	for _, l := range ls {
		// A relay that refused a status push (503 status-disabled) within relayPause gets none: it would refuse it again.
		// Its approvals, questions and sign-ins still go.
		if statusEvent(e.Ev) && h.statusIsOff(l) {
			h.log("ingest ev="+e.Ev, "link="+l.Short(), "status-disabled: skipped")
			out[l.ID] = told{answer: answer{push: "status-paused"}}
			continue
		}
		env, meta := h.sealEnv(l, e)
		out[l.ID] = told{answer{push: "seal"}, meta}
		if env != "" {
			all = append(all, one{relay.Env{Link: l, Env: env}, e.needsNow(l)})
		}
	}
	if limit <= 0 || limit > 20*time.Second {
		limit = 20 * time.Second
	}
	limit = h.inTime(limit)
	var mu sync.Mutex
	var wg sync.WaitGroup
	var seats *relay.Seats
	if len(all) > 0 {
		seats = h.seatsOf(e)
	}
	for _, same := range relay.By(all, func(o one) *links.Link { return o.Link }) {
		for _, fast := range [...]bool{true, false} {
			var to []relay.Env
			for _, o := range same {
				if o.fast == fast {
					to = append(to, o.Env)
				}
			}
			if len(to) == 0 {
				continue
			}
			wg.Go(func() {
				got := h.toRelay(ctx, relay.Event{Rid: e.Rid, Ev: e.Ev, Wait: q.wait, Fast: fast, Drop: q.drop, Seats: seats, To: to}, limit)
				mu.Lock()
				defer mu.Unlock()
				for id, a := range got {
					out[id] = told{a, out[id].meta}
				}
			})
		}
	}
	wg.Wait()
	return out
}

// toRelay is one call to one relay, and the same again to the links that did not take it.
func (h *Hook) toRelay(ctx context.Context, e relay.Event, limit time.Duration) map[string]answer {
	out := map[string]answer{}
	end := time.Now().Add(limit)
	for try := 1; ; try++ {
		r := relay.Ingest(ctx, e, time.Until(end))
		if tookSeats(r) {
			h.heard(e.To[0].Link.URL, e.Seats)
		}
		var again []relay.Env
		for _, t := range e.To {
			a := h.saidOf(t.Link, r)
			a.tries = try
			out[t.Link.ID] = a
			if a.again() {
				again = append(again, t)
			}
			words := []string{"ingest ev=" + e.Ev, "link=" + t.Link.Short(), "http=" + code3(a.code), "push=" + a.push}
			if try > 1 {
				words = append(words, "tries="+strconv.Itoa(try))
			}
			h.log(words...)
		}
		if !h.retry || len(again) == 0 || try > len(retryWaits) {
			return out
		}
		d := links.Jitter(retryWaits[try-1])
		if time.Until(end)-d < retryMin || ctx.Err() != nil || !retrySleep(ctx, d) {
			return out
		}
		e.To = again
	}
}

// saidOf is what reply r says of link l, and keeps what lasts: a link that was cut, a switch that is off.
func (h *Hook) saidOf(l *links.Link, r relay.Reply) answer {
	a := answer{code: r.Code, push: "http" + code3(r.Code)}
	switch {
	case r.Code == 200:
		switch a.push = keep(r.Links[l.ID], lower); a.push {
		case "":
			a.push = "-"
		case "revoked":
			a.code = 410
		case "unauthorized":
			a.code = 401
		}
	case r.Code == 400:
		a.err = keep(r.Err, lower)
	case r.Off() && r.Err == "status-disabled":
		a.push = r.Err
		h.statusPause(l)
	case r.Off():
		a.off = true
		h.relayOff(l)
	}
	if a.code == 410 {
		_ = sys.Write(links.Revoked(h.runDir(), l.ID), "")
	}
	return a
}

// relayAlert sends event e, which nobody can answer over a relay, to relay links (deliver): at once to those whose device
// needs the push now (needsNow), to the others when the app had its time to say that it showed it. One that was over
// before goes to nobody.
func (h *Hook) relayAlert(e *Event, ls []*links.Link) (took int) {
	undo := h.cooled(e)
	said := map[string]told{}
	send := func(some []*links.Link) {
		if len(some) == 0 || !h.mayAlert(e.Rid, ls) {
			return
		}
		for id, a := range h.toRelays(context.Background(), e, some, asking{}, 0) {
			if said[id] = a; a.ok() && a.push != "no-seat" {
				took++
			}
		}
	}
	var now, later []*links.Link
	d := h.seenWait(e)
	for _, l := range ls {
		if d <= 0 || e.needsNow(l) {
			now = append(now, l)
		} else {
			later = append(later, l)
		}
	}
	send(now)
	if len(later) > 0 && retrySleep(context.Background(), max(h.seenWait(e), 0)) {
		send(later)
	}
	h.alerted(e.Rid, said)
	if took == 0 {
		undo()
	}
	return took
}

// needsNow tells whether the device of relay link l needs the push of e now (if/relay-http#fast): the tunnels were asked
// first, or none is there though the app would have one if it were connected (tunnel_routing=1).
func (e *Event) needsNow(l *links.Link) bool { return e.Fast || (e.NoTunnel && l.TunnelRouting) }

// again tells whether an event is worth sending to this link once more (if/relay-http#push-values, retryOK).
func (a answer) again() bool {
	switch {
	case a.off, a.push == "status-disabled", a.push == "seal", a.push == "status-paused":
		return false
	case a.code == 200:
		return a.push == "failed" || a.push == "limited"
	}
	return retryOK(a.code) || a.code == 429
}

// mayShow tells whether a link that said this may show the event: it took it, or nobody knows (no answer, a 5xx).
func (a answer) mayShow() bool {
	return a.push == "sent" || (retryOK(a.code) && !a.off && a.push != "seal" && a.push != "status-paused" && a.push != "status-disabled")
}

// seenMs is 4 seconds. The tests' own is read in a run without SIMPLETERM_HOOK_TEST=1 too, as pollWait.
func seenMs() time.Duration {
	if n, ok := sys.Uint(os.Getenv("SIMPLETERM_HOOK_TEST_SEEN")); sys.Testing && ok {
		return time.Duration(n)
	}
	return 4000
}

// seenWait is how long after it happened an event goes to the relays, so that the app can tell them first that it showed
// it (if/relay-seen#seen): not a permission, a test or a usage report.
func (h *Hook) seenWait(e *Event) time.Duration {
	if e.Ev == "permission" || e.Ev == "test" || e.Ev == "usage" {
		return 0
	}
	s, _ := sys.Uint(e.TS)
	at := time.Unix(s, 0)
	// The second it is told by, or the moment itself where this run saw it.
	if d := h.T0.Sub(at); d > 0 && d < time.Second {
		at = h.T0
	}
	return min(time.Until(at.Add(seenMs()*time.Millisecond)), 4*time.Second)
}

// --- a request at its relays (if/relay-bell#hook)

// rang is what was read at relay base: the bell of the request, or that nobody can answer there any more.
type rang struct {
	base string
	bell relay.Bell
	gone bool
}

func newBell() string {
	if b := sys.TestEnv("BELL"); b != "" {
		return b
	}
	return wire.RandHex(32)
}

// ready is a request before anything is sent.
func (r *request) ready() {
	r.began, r.hears = time.Now(), map[string]bool{}
	r.rung = make(chan rang)
	// One answer at most of every link, those of tunnels that open among them: no send waits for the loop.
	r.replays = make(chan replayed, 2*links.Max)
}

// askRelays has the relay links asked that the levels and route rt leave, beside the loop, which takes what they say as
// it comes (replayDone). What is asked is written down first. A link that is left out is not the request's: no send, no
// wait, no end.
func (r *request) askRelays(rt route, waitOv string) {
	h := r.h
	left := r.relays(rt, r.holds())
	if len(left) == 0 {
		return
	}
	r.bell = newBell()
	e := r.event(h.Rid, true, waitOv, rt.fast)
	o := owed{Rid: h.Rid, Bell: r.bell, Until: r.deadline.Unix(), Sender: selfPid(), Agent: r.pid, Host: hostName()}
	for _, k := range left {
		k.ask(e, h.offFor(k.l))
		o.To = append(o.To, owe{File: k.l.File, ID: k.l.ID, Rid: k.rid})
		// The guard of simpleterm ask hears of it before it goes.
		if r.added != nil {
			r.added(k)
		}
	}
	r.rec, r.unwritten = o, h.owes(o) != nil
	r.askAgain()
}

// ask: the link is to be asked with e now, or once its relay is tried again (offFor).
func (k *reqLink) ask(e *Event, off time.Duration) {
	k.ev, k.rid, k.nonce, k.dec, k.took, k.tries, k.next = e, e.Rid, e.Nonce, true, false, 0, time.Now().Add(off)
	k.unasked = off > 0
}

// askAgain asks the relay links whose time has come: those of one relay in one call.
func (r *request) askAgain() {
	now := time.Now()
	if !now.Before(r.deadline) {
		return
	}
	var due []*reqLink
	for _, k := range r.links {
		if k.ev != nil && !k.inflight && !k.next.IsZero() && !now.Before(k.next) {
			due = append(due, k)
		}
	}
	for len(due) > 0 {
		var same, rest []*reqLink
		var ls []*links.Link
		for _, k := range due {
			if k.ev != due[0].ev || k.l.URL != due[0].l.URL {
				rest = append(rest, k)
				continue
			}
			k.inflight, k.unasked, k.next = true, false, time.Time{}
			same, ls = append(same, k), append(ls, k.l)
		}
		// The send gets a copy of the run: the loop's goes on (a replay's new time).
		c := *r.h
		c.jobs = nil
		e, limit := due[0].ev, r.left()
		q := asking{wait: max(int64(time.Until(r.deadline)/time.Second), 1), drop: due[0].drop}
		go func() {
			said := c.toRelays(r.ctx, e, ls, q, limit)
			for _, k := range same {
				a := said[k.l.ID]
				r.replays <- replayed{k, a.answer, e.Nonce, a.meta, true}
			}
		}()
		due = rest
	}
}

// relaySaid takes what a relay said to the request for link k: it waits there, or the link is asked again, later each
// time.
func (r *request) relaySaid(k *reqLink) {
	k.lost = k.lost || (k.ans.mayShow() && k.ans.push != "sent")
	switch {
	case k.ans.push == "sent":
		k.waiting = true
	case k.ans.off && r.patient():
		// Its operator switched it off, maybe for minutes, and the window asks all along.
		if at := time.Now().Add(relayPause + links.Jitter(time.Second)); at.Before(r.deadline) {
			k.next = at
		}
	case k.ans.again():
		k.tries++
		if at := time.Now().Add(links.Jitter(min(time.Second<<min(k.tries, 4), pollBackoffMax))); at.Before(r.deadline) {
			k.next = at
		}
	}
	if k.waiting || k.lost {
		r.listen(k)
	}
}

// listen reads the request's bell at the relay of link k until the wait ends.
func (r *request) listen(k *reqLink) {
	base := k.l.URL
	if r.hears[base] {
		return
	}
	r.hears[base] = true
	say := func(x rang) {
		select {
		case r.rung <- x:
		case <-r.ctx.Done():
		}
	}
	w := relay.Watch{Base: base, Bell: r.bell, Say: func(b relay.Bell) { say(rang{base: base, bell: b}) }}
	if relay.Listens(k.l) {
		w.Link = k.l
	}
	go func() {
		if relay.Hear(r.ctx, w) {
			say(rang{base: base, gone: true})
		}
	}()
}

// hear takes what was read there.
func (r *request) hear(b rang) {
	if !b.gone {
		r.answers(b.bell.Answers)
		return
	}
	for _, k := range r.links {
		if k.ev != nil && k.l.URL == b.base {
			r.h.log("link="+k.l.Short(), "bell gone")
			k.waiting, k.next = false, time.Time{}
		}
	}
}

// answers hands on those that nobody has judged yet, in the order they came.
func (r *request) answers(all []relay.Answer) {
	for _, a := range all {
		if slices.Contains(r.read, a.ID) {
			continue
		}
		r.read = append(r.read, a.ID)
		for _, k := range r.links {
			if k.ev != nil && k.l.ID == a.Link {
				d := relay.Dext{}
				if a.Dext != nil {
					d = *a.Dext
				}
				r.queue = append(r.queue, gotVerdict{k, r.h.decided(k.l, k.rid, k.nonce, a.Decision, a.DMAC, d.V.String(), d.IV, d.CT, d.MAC), a.ID})
			}
		}
	}
}

// askAnew asks a relay link again whose answer id does not fit any more (reject): under a rid of its own from now on,
// which is written down before.
func (r *request) askAnew(k *reqLink, id string) {
	k.ask(r.event(wire.RandHex(8), true, k.ev.WaitOv, false), 0)
	k.drop = &relay.Drop{Bell: r.bell, Link: k.l.ID, ID: id}
	r.h.owing(r.h.Rid, func(o *owed) bool {
		for n := range o.To {
			if o.To[n].ID == k.l.ID {
				o.To[n].Rid, o.To[n].May = k.rid, true
			}
		}
		return true
	})
	r.askAgain()
}

// lastWait is how long the relays are told that the time is over before the background goes on with it; lastShort, where
// none said that it sent the request: nobody has an answer for it, and an agent may stand still meanwhile (hidden).
var lastWait, lastShort = 8 * time.Second, 2 * time.Second

// lastCall tells the relays that the time is over, and hands use every answer that was given until then: one that use
// takes ends it.
func (r *request) lastCall(use func(gotVerdict) bool) {
	if r.bell == "" {
		return
	}
	limit := lastWait
	if !slices.ContainsFunc(r.links, func(k *reqLink) bool { return k.ev != nil && (k.waiting || k.ans.push == "sent") }) {
		limit = min(limit, lastShort)
	}
	for end := time.Now().Add(limit); ; {
		for g, ok := r.verdict(); ok; g, ok = r.verdict() {
			if use(g) {
				return
			}
		}
		var to []relay.Shown
		for _, k := range r.links {
			if k.mayShow() && !slices.Contains(r.told, k.l.URL) {
				to = append(to, relay.Shown{Link: k.l, Rid: k.rid})
			}
		}
		if len(to) == 0 || r.ctx.Err() != nil || !time.Now().Before(end) {
			return
		}
		all := relay.By(to, func(s relay.Shown) *links.Link { return s.Link })
		said := make([]relay.Reply, len(all))
		o := owed{Rid: r.h.Rid, Bell: r.bell, Why: inWindow, Read: r.read}
		var wg sync.WaitGroup
		for n, same := range all {
			wg.Go(func() { said[n] = r.h.sayEnd(r.ctx, &o, same, time.Until(end)) })
		}
		wg.Wait()
		wait := false
		for n, same := range all {
			switch a := said[n]; {
			case a.Again() || a.Off() || failed(a):
				wait = true
			case len(a.Unread) > 0:
				r.answers(a.Unread)
			default:
				r.told = append(r.told, same[0].Link.URL)
			}
		}
		if wait && len(r.queue) == 0 && !retrySleep(r.ctx, min(time.Second, max(time.Until(end), 0))) {
			return
		}
	}
}

// mayShow tells whether relay link k may show the request (if/relay-bell#ends).
func (k *reqLink) mayShow() bool {
	return k.ev != nil && !k.unasked && (k.inflight || !k.took || k.lost || k.rejects > 0 || k.ans.mayShow())
}

// relaysOver writes down how the request ended for its relays, "": another hook does, with who may show it and what was
// judged, and tells whether something is still to be said. For an answer that was used it is called before the agent
// gets it (if/relay-bell#hook).
func (r *request) relaysOver(out string, from *reqLink) (due bool) {
	h := r.h
	if r.bell == "" {
		// An alert, which stays while the agent's window asks.
		return out != "" && out != inWindow && h.relayOver(h.Rid, out)
	}
	is := func(o *owed) bool {
		due = false
		o.Read, o.Sender = r.read, 0
		if out == "applied" && !r.given {
			o.Sender = selfPid() // nobody says so before the agent has it (print)
		}
		if out != "" && (o.Why == "" || o.Why == inWindow) {
			o.Why, o.Told = out, nil
			switch {
			case out == inWindow:
				o.Told = r.told
			case out == "applied" && from != nil && !from.l.Tunnel:
				o.By, o.ID = from.l.ID, r.usedID
			}
		}
		may := false
		for _, k := range r.links {
			for n := range o.To {
				if o.To[n].ID == k.l.ID {
					o.To[n].Rid, o.To[n].May = k.rid, k.mayShow()
					may = may || o.To[n].May
					due = due || (o.To[n].May && !slices.Contains(o.Told, k.l.URL))
				}
			}
		}
		if due = due && o.Why != ""; !due {
			o.Said = o.Why
		}
		if !may && o.Why != "" && o.Why != inWindow {
			o.Rid = "" // nobody has it
		}
		return true
	}
	if _, ok := h.owing(h.Rid, is); !ok && (r.unwritten || sys.IsFile(h.owedFile(h.Rid))) {
		// No later hook can read how it ended: this run says it (finish).
		rid := r.rec.Rid
		is(&r.rec)
		r.rec.Rid, r.bare = rid, due
	}
	return due
}

// relaysUnused takes back that an answer was used: the agent did not get it.
func (r *request) relaysUnused() {
	was := func(o *owed) bool {
		o.Why, o.By, o.ID, o.Told, o.Said = "", "", "", nil, ""
		return true
	}
	was(&r.rec)
	r.h.owing(r.h.Rid, was)
}
