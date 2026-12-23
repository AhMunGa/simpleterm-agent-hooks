package hook

import (
	"context"
	"math/rand/v2"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/AhMunGa/simpleterm-agent-hooks/internal/jsonx"
	"github.com/AhMunGa/simpleterm-agent-hooks/internal/links"
	"github.com/AhMunGa/simpleterm-agent-hooks/internal/sys"
	"github.com/AhMunGa/simpleterm-agent-hooks/internal/wire"
)

// Event is one event as it goes to the links: a copy, so that a send does not see
// what the run does next.
type Event struct {
	Rid, Ev, Nonce, TS string
	Spec               *wire.Spec // nil: the v1 fields only
	MsgF, TitleF       string
	NoMsg              bool
	XFlags             string
	UsageV1, UsageV2   string
	WaitOv             string
	RRid               string // resolved: the request it ends, named to a relay in plain text
	Applied            bool   // resolved: to the relay link whose decision was printed
	Replay             bool   // a request sent again to a connection that opened while it waits
	Waited             int64  // on a replay: the seconds its hook has waited already
	Fast               bool   // to a relay: the tunnels were asked first and this link needs the push now (if/relay-http#fast)
	NoTunnel           bool   // to a relay: no tunnel link was there to ask; a link with tunnel_routing=1 needs the push now
	WaitSec            int64  // a copy with a nonce: the seconds from its ts until the hook stops waiting (wait_sec)
}

func (h *Hook) newEvent(ev, rid string) *Event {
	return &Event{Rid: rid, Ev: ev, TS: itoa(h.TS), Spec: h.Spec, MsgF: h.MsgF, TitleF: h.TitleF, NoMsg: h.NoMsg,
		XFlags: h.XFlags, UsageV1: h.UsageV1, UsageV2: h.UsageV2, WaitOv: h.WaitOv}
}

// plain is the event's plaintext for one link, every event made by wire.Build: the v1 fields
// (if/event-envelope#fields), then the v2 fields of its spec (if/event-v2#fields) with the
// link's limits and cuts. notify, ask and test carry the place fields too (if/event-v2#script).
// An event made without a spec (every sent one has one) gets the v1 fields alone.
func (h *Hook) plain(l *links.Link, e *Event) (string, wire.Meta) {
	spec := e.Spec
	if spec == nil {
		spec = &wire.Spec{}
	}
	w := wire.Event{Rid: e.Rid, Ev: e.Ev, App: h.App, Nonce: e.Nonce, Host: jsonx.TextAll(l.Label), Cwd: h.CwdF,
		Title: e.TitleF, HasTitle: e.Ev == "notify", Msg: e.MsgF, HasMsg: !e.NoMsg, TS: e.TS,
		Spec: spec, Tunnel: l.Tunnel, Decide: e.Nonce != "", WaitOv: e.WaitOv, Replay: e.Replay, Waited: e.Waited, WaitSec: e.WaitSec}
	if e.Ev == "usage" {
		w.UsageV1, w.UsageV2 = e.UsageV1, e.UsageV2
	}
	if e.Ev == "done" {
		w.XFlags = e.XFlags
	}
	return wire.Build(&w)
}

// seal is the request body of an event for one link, "" when it cannot be sealed.
func (h *Hook) seal(l *links.Link, e *Event) (string, wire.Meta) {
	p, m := h.plain(l, e)
	// Tests compare the plaintext byte for byte: one file per event and link.
	if d := sys.TestEnv("PLAIN"); d != "" && sys.IsDir(d) {
		_ = sys.Write(filepath.Join(d, l.Short()+"."+e.Ev+"."+e.Rid+"."+strconv.Itoa(os.Getpid())), p)
	}
	env := wire.Seal(p, l.Enc, l.Mac, sys.TestEnv("IV"))
	if env == "" {
		h.log("seal-failed link=" + l.Short())
		return "", m
	}
	b := "{\"v\":1,\"rid\":\"" + e.Rid + "\",\"ev\":\"" + e.Ev + "\""
	if e.Ev == "resolved" && !l.Tunnel {
		if e.RRid != "" {
			b += ",\"rrid\":\"" + e.RRid + "\""
		}
		// So that it sends no closing push there (if/relay-resolved#fields).
		if e.Applied {
			b += ",\"applied\":true"
		}
	}
	if e.Nonce != "" {
		b += ",\"nh\":\"" + wire.Sha256(e.Nonce) + "\""
	}
	// No seen wait at the relay (if/relay-http#fast): an end and a usage report push nothing to wait for.
	// A link whose device reaches this host over a tunnel whenever its app is connected
	// (tunnel_routing=1) needs the push now when there is no tunnel: its app is away.
	if (e.Fast || (e.NoTunnel && l.TunnelRouting)) && !l.Tunnel && e.Ev != "resolved" && e.Ev != "usage" {
		b += ",\"fast\":true"
	}
	return b + ",\"env\":" + env + "}", m
}

// answer is what a link said to an event.
type answer struct {
	push  string // the push result, http<code> without one, seal
	code  int
	err   string // the error code of a 400
	tries int    // the tries it took (post)

	// A tunnel's routing field (if/ssh-tunnel-http#routing): skip_relay_links, this device's own
	// relay links, which have the event already.
	skipIDs []string
	routed  bool // the answer carried it: the tunnel routes this event
}

func (a answer) ok() bool { return a.code == 200 }

// readRoute takes the routing field of a tunnel's 200 answer, skip_relay_links: ids of 32
// lowercase hex, each once, links.Max at most. One not in its form is left out, as absent; the
// first of a key given twice counts. No other field is read: an app's answer leaves out only the
// relay links of the device that has the event, and every other relay link gets it (a duplicate,
// never a missed alert).
func (a *answer) readRoute(resp string) {
	seen := map[string]bool{}
	for _, f := range jsonx.Facts(resp) {
		if seen[f.P] {
			continue
		}
		seen[f.P] = true
		if n, ok := strings.CutPrefix(f.P, "skip_relay_links."); ok && jsonx.IsDigits(n) && f.T == 's' &&
			wire.IsHex(f.V, 32) && len(a.skipIDs) < links.Max && !slices.Contains(a.skipIDs, f.V) {
			a.skipIDs = append(a.skipIDs, f.V)
		}
	}
	a.routed = len(a.skipIDs) > 0
}

// route is what the tunnels' answers to one event say of its relay links
// (if/ssh-tunnel-http#routing).
type route struct {
	skip map[string]bool // relay link ids left out
	fast bool            // a relay link left needs the push now (if/relay-http#fast)
	away bool            // no tunnel was asked: a relay link with tunnel_routing=1 needs the push now
}

// routeOf reads the answers of the tunnels the event went to. A relay link left gets it with
// fast (if/relay-http#fast: the hook asked the device over its tunnel first) when tunnels were
// asked and none took the event (the app is away: nobody will tell the relay it was seen) or
// when every tunnel that took it routes it (the devices connected have left themselves out).
// Without a tunnel to ask, or after an app that took it without a word of routing, the app may
// still tell the relay it showed it (seen, also from the terminal's own alerts), so the relay
// waits for that as before, except to a relay link whose app would have a tunnel here if it were
// connected (tunnel_routing=1, away). told are the answers of the tunnels asked.
func routeOf(told []answer) route {
	rt := route{skip: map[string]bool{}, away: len(told) == 0}
	took, routed := 0, 0
	for _, a := range told {
		if !a.ok() {
			continue
		}
		took++
		if a.routed {
			routed++
		}
		for _, id := range a.skipIDs {
			rt.skip[id] = true
		}
	}
	rt.fast = (len(told) > 0 && took == 0) || (took > 0 && routed == took)
	return rt
}

// ids are the relay link ids a route leaves out, in a stable order.
func (rt route) ids() []string {
	var s []string
	for id := range rt.skip {
		s = append(s, id)
	}
	slices.Sort(s)
	return s
}

func keep(s, set string) string {
	return strings.Map(func(r rune) rune {
		if strings.ContainsRune(set, r) {
			return r
		}
		return -1
	}, s)
}

const lower = "abcdefghijklmnopqrstuvwxyz-"

// retryWaits are the pauses before the second and the third try of a relay link's ingest
// (retryOK): about 0.5 and 1.5 seconds, each a random 0.75 to 1.25 of it, so 2.5 seconds at
// most in all.
var retryWaits = [...]time.Duration{500 * time.Millisecond, 1500 * time.Millisecond}

// retryJitter is a pause as it is waited: a random 0.75 to 1.25 of d, so that the hooks of
// many hosts do not come back to a relay in step. A variable: tests wait no random time.
var retryJitter = func(d time.Duration) time.Duration { return d*3/4 + rand.N(d/2+1) }

// retrySleep waits d; false when ctx ended first. A variable: tests do not wait.
var retrySleep = func(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return true
	case <-ctx.Done():
		return false
	}
}

// retryOK tells whether an ingest that got code is tried again: no answer (a connection that
// failed or broke, a time limit) or a 5xx, such as Cloud Run's 502 and 503 while an instance
// starts or goes. Never another answer: a 4xx (400, 401, 403, 404, 405, 409, 410, 413, 429) says
// the same again, and a 429 asks for less.
//
// What /v1/ingest answers (if/relay-http) and what the hook does:
//
//	200                    taken (push says what the relay did)
//	400, 401, 403, 404,
//	405, 409, 413          refused for good: not tried again
//	410 revoked            refused for good, and the link is marked revoked (run/<id>.revoked)
//	429 rate-limited       not tried again
//	503 service-disabled   not tried again; the link gets nothing for relayPause (run/<id>.paused)
//	503 status-disabled    not tried again; the link gets no status push for relayPause
//	                       (run/<id>.status-paused), its input waits still go
//	no answer, 408, 5xx    tried again (the background child, notify --strict): 3 tries at most (a
//	                       408 comes from a proxy, never the relay)
func retryOK(code int) bool { return code == 0 || code == 408 || code >= 500 }

// leaveWait is how long the exit of an agent is held for a tunnel that does not answer: the SSH
// connection of a device that is asleep stays open for a while, and its port takes a request and
// says nothing.
const leaveWait = 2 * time.Second

// retryMin is the least time a retry needs left before the post's limit to be worth trying.
const retryMin = time.Second

// post sends a sealed body. A tunnel answers at once or not at all (a dead port may
// belong to something else by now); a relay may hold the request a few seconds.
//
// Where h.retry is on (the background child, simpleterm notify --strict), a relay link is
// tried again after no answer or a 5xx: 3 tries at most, the pauses of retryWaits between
// them, all within limit and ctx. Each try sends the same body, so the same rid: the relay
// takes a repeated rid once (if/relay-http#ingest-order step 1), and a try that reached it
// though its answer was lost pushes nothing twice. A tunnel is never tried again: its port
// may be another program's by now.
func (h *Hook) post(ctx context.Context, l *links.Link, ev, body string, limit time.Duration) answer {
	// A relay that refused a status push (503 status-disabled) within relayPause gets none: it
	// would refuse it again. Its approvals, questions and sign-ins still go.
	if !l.Tunnel && statusEvent(ev) && h.statusIsOff(l) {
		h.log("ingest ev="+ev, "link="+l.Short(), "status-disabled: skipped")
		return answer{push: "status-paused"}
	}
	if limit <= 0 || limit > 20*time.Second {
		limit = 20 * time.Second
	}
	if l.Tunnel {
		limit = min(limit, 5*time.Second)
		if h.leaving {
			limit = min(limit, leaveWait)
		}
	}
	end := time.Now().Add(limit)
	code, resp := l.Do(ctx, "POST", "/v1/ingest", body, limit, 4096)
	tries := 1
	for h.retry && !l.Tunnel && retryOK(code) && !disabled(code, resp) && !statusOff(code, resp) && tries <= len(retryWaits) {
		d := retryJitter(retryWaits[tries-1])
		if time.Until(end)-d < retryMin || ctx.Err() != nil {
			break
		}
		h.log("ingest ev="+ev, "link="+l.Short(), "http="+code3(code), "retry="+strconv.Itoa(tries), "in="+strconv.FormatInt(d.Milliseconds(), 10)+"ms")
		if !retrySleep(ctx, d) {
			break
		}
		code, resp = l.Do(ctx, "POST", "/v1/ingest", body, time.Until(end), 4096)
		tries++
	}
	a := answer{code: code, push: "http" + code3(code), tries: tries}
	push := ""
	switch code {
	case 200:
		// A tunnel answers sent or suppressed and asks for nothing more (if/ssh-tunnel-http#push).
		if push = keep(jsonx.GetMap(resp, "push")["push"], lower); push != "" {
			a.push = push
		}
		if l.Tunnel {
			a.readRoute(resp)
		}
	case 410:
		_ = sys.Write(links.Revoked(h.runDir(), l.ID), "")
	case 400:
		a.err = keep(jsonx.GetMap(resp, "error")["error"], lower+strings.ToUpper(lower))
	case 503:
		switch {
		case l.Tunnel:
		case disabled(code, resp):
			h.relayOff(l)
		case statusOff(code, resp):
			// The relay takes no status push now (done, error, info, notify): no status push goes
			// to this link for relayPause, while its approvals, questions and sign-ins still do.
			// The log says push=status-disabled.
			push = "status-disabled"
			a.push = push
			h.statusPause(l)
		}
	}
	// The last event to a tunnel and its answer: a usage ask needs the app connected
	// (if/usage-ask#conditions).
	if l.Tunnel {
		links.Sent(h.runDir(), l.ID, code3(code))
	}
	if push == "" {
		push = "-"
	}
	words := []string{"ingest ev=" + ev, "link=" + l.Short(), "http=" + code3(code), "push=" + push}
	if a.routed {
		words = append(words, "route=skip"+strconv.Itoa(len(a.skipIDs)))
	}
	if tries > 1 {
		words = append(words, "tries="+strconv.Itoa(tries))
	}
	h.log(words...)
	return a
}

func code3(c int) string {
	s := strconv.Itoa(c)
	return "000"[:3-min(len(s), 3)] + s
}

func (h *Hook) ingest(ctx context.Context, l *links.Link, e *Event, limit time.Duration) answer {
	b, _ := h.seal(l, e)
	if b == "" {
		return answer{push: "seal"}
	}
	return h.post(ctx, l, e.Ev, b, limit)
}

// loadLink reads a link file and logs what is wrong with it.
func (h *Hook) loadLink(file string) *links.Link {
	l, why := links.Load(file, h.runDir())
	if why != "" {
		h.log("link-skip", why)
	}
	if l != nil && h.relayIsOff(l) {
		h.log("link-skip link="+l.Short(), "service-disabled")
		return nil
	}
	return l
}

// relayPause is how long a relay link that answered 503 service_disabled is not sent to: its
// operator turned relay pushes off, and an event meanwhile would only be refused again. The
// relay reads that switch about a minute late.
const relayPause = 60 * time.Second

// disabled tells whether an answer is a relay's 503 service_disabled (if/relay-http): trying
// again, or polling on, would only be refused again.
func disabled(code int, resp string) bool {
	if code != 503 {
		return false
	}
	e := jsonx.GetMap(resp, "error")["error"]
	return e == "service_disabled" || e == "service-disabled"
}

// statusOff tells whether an answer is a relay's 503 status-disabled (if/relay-http#switches): its
// operator turned the status pushes off (done, error, info, notify). It is never tried again,
// and the link's status pushes stop for relayPause (statusPause), the time the relay takes to
// read the switch again; its input waits (permission, question, auth), test, resolved and usage
// still go.
func statusOff(code int, resp string) bool {
	return code == 503 && jsonx.GetMap(resp, "error")["error"] == "status-disabled"
}

// statusEvent tells whether a relay's status switch refuses event ev: the kinds a device may
// mute.
func statusEvent(ev string) bool {
	return ev == "done" || ev == "error" || ev == "info" || ev == "notify"
}

// statusPause marks relay link l as taking no status push for relayPause:
// run/<link id>.status-paused.
func (h *Hook) statusPause(l *links.Link) {
	h.log("link="+l.Short(), "status-disabled: no status push for "+strconv.Itoa(int(relayPause/time.Second))+"s")
	_ = sys.Write(h.run(l.ID+".status-paused"), itoa(time.Now().Unix())+"\n")
}

// statusIsOff tells whether relay link l answered status-disabled within relayPause.
func (h *Hook) statusIsOff(l *links.Link) bool {
	if l.Tunnel {
		return false
	}
	a, ok := sys.Age(h.run(l.ID + ".status-paused"))
	return ok && a > -time.Minute && a < relayPause
}

// relayOff marks relay link l as off for relayPause: run/<link id>.paused.
func (h *Hook) relayOff(l *links.Link) {
	h.log("link="+l.Short(), "service-disabled: not sent to for "+strconv.Itoa(int(relayPause/time.Second))+"s")
	_ = sys.Write(h.run(l.ID+".paused"), itoa(time.Now().Unix())+"\n")
}

// relayIsOff tells whether relay link l answered service_disabled within relayPause.
func (h *Hook) relayIsOff(l *links.Link) bool {
	if l.Tunnel {
		return false
	}
	a, ok := sys.Age(h.run(l.ID + ".paused"))
	return ok && a > -time.Minute && a < relayPause
}

func (h *Hook) loadLinks() (tunnels, relays []*links.Link) {
	for _, f := range h.Links {
		if l := h.loadLink(f); l == nil {
			continue
		} else if l.Tunnel {
			tunnels = append(tunnels, l)
		} else {
			relays = append(relays, l)
		}
	}
	return tunnels, relays
}

// send hands event ev to the background child (scope all, tunnel or relay); once a
// link took it, text is written to file.
func (h *Hook) send(ev, rid, scope, file, text string) {
	if len(h.Links) == 0 || rid == "" {
		return
	}
	// One rid per event: a receiver shows a rid once.
	if rid == h.Rid {
		h.RidUsed = true
	}
	// Decided now, so that the run's later steps read it.
	var hold holds
	if scope != "tunnel" {
		hold = h.holdRelays(ev, rid)
	}
	h.later(Job{Kind: "send", Ev: h.newEvent(ev, rid), Scope: scope, Hold: hold, File: file, Text: text})
}

// sendNow sends event ev to every link while the caller waits (simpleterm notify --strict),
// and gives the number of links that took it.
func (h *Hook) sendNow(ev string) int {
	if len(h.Links) == 0 {
		return 0
	}
	h.RidUsed = true
	return h.deliver(&Job{Kind: "send", Ev: h.newEvent(ev, h.Rid), Scope: "all", Hold: h.holdRelays(ev, h.Rid)})
}

// deliver sends a job's event. Tunnels go first, and their answers say which relay links
// still get it (if/ssh-tunnel-http#routing): not the relay links of a device that has it there.
// A relay link left gets it with fast where nothing would tell the relay it was seen; otherwise
// the relay holds the push a few seconds to hear the app's seen, so a device that is connected
// gets no second alert.
//
// It gives the number of links that took the event (HTTP 200), for a caller that waits for it
// (sendNow: simpleterm notify --strict).
func (h *Hook) deliver(j *Job) int {
	tunnels, relays := h.loadLinks()
	var mu sync.Mutex
	var told []answer
	took := 0
	each := func(ls []*links.Link, e *Event) (n int) {
		var wg sync.WaitGroup
		for _, l := range ls {
			wg.Go(func() {
				a := h.ingest(context.Background(), l, e, 0)
				mu.Lock()
				defer mu.Unlock()
				if a.ok() {
					took++
					n++
				}
				if a.ok() && j.File != "" {
					_ = sys.Write(j.File, j.Text+"\n")
				}
				if l.Tunnel {
					told = append(told, a)
				}
			})
		}
		wg.Wait()
		return n
	}
	if j.Scope != "relay" {
		each(tunnels, j.Ev)
	}
	// The relay links, but those the levels keep the event from (holdRelays).
	relays = slices.DeleteFunc(relays, func(l *links.Link) bool { return j.Hold[l.ID] })
	if j.Scope != "tunnel" && len(relays) > 0 {
		rt := j.route()
		if j.Scope != "relay" {
			rt = routeOf(told)
		}
		h.toRelays(j.Ev, relays, rt, each)
	}
	mu.Lock()
	defer mu.Unlock()
	return took
}

// toRelays sends event e to the relay links route rt leaves.
func (h *Hook) toRelays(e *Event, relays []*links.Link, rt route, each func([]*links.Link, *Event) int) {
	var left []*links.Link
	for _, l := range relays {
		if rt.skip[l.ID] {
			h.log("route ev="+e.Ev, "skip link="+l.Short())
			continue
		}
		left = append(left, l)
	}
	if len(left) == 0 {
		return
	}
	c := *e
	c.Fast, c.NoTunnel = rt.fast, rt.away
	// The relay cooldown starts before the relay answers (it may wait seconds for a seen), and is
	// put back when no relay link took the event.
	undo := h.cooled(&c)
	if each(left, &c) == 0 {
		undo()
	}
}

// testInt is test-only number SIMPLETERM_HOOK_TEST_<name>, def outside tests.
func testInt(name string, def int64) int64 {
	if n, ok := sys.Uint(sys.TestEnv(name)); ok {
		return n
	}
	return def
}

// tunnelProbe is true if a tunnel answered (if/ssh-tunnel-http#probe): HTTP 404 with
// error unknown, and not shown:false, to a decision poll of an unknown rid.
func (h *Hook) tunnelProbe() bool {
	h.allow(5*time.Second + runLimit)
	tunnels, _ := h.loadLinks()
	got := make([]bool, len(tunnels))
	var wg sync.WaitGroup
	for k, l := range tunnels {
		wg.Go(func() {
			code, resp := l.Do(context.Background(), "GET", "/v1/decision?rid="+wire.RandHex(8)+"&wait=0", "", 5*time.Second, 4096)
			h.log("probe link="+l.Short(), "http="+code3(code))
			g := jsonx.GetMap(resp, "error", "shown")
			got[k] = code == 404 && g["error"] == "unknown" && g["shown"] != "false"
		})
	}
	wg.Wait()
	for _, g := range got {
		if g {
			return true
		}
	}
	return false
}

// --- states ---------------------------------------------------------------------

// sendState sends a state (if/event-v2-turn#state) to the tunnels when the
// session's state changed, one a second at most: a change within the second goes a
// second later unless another replaced it, but for the session's end, which goes at once. A turn's end starts the comparison over:
// a state that ends a turn (turn: its fields) is followed by whatever state comes
// next. A subagent's start or stop is an event of its own: sent each time, at once.
func (h *Hook) sendState(st string, turn []wire.Param) {
	if len(h.Links) == 0 || !h.hasTunnel() {
		return
	}
	file, sub := h.run(h.Sid+".st"), st == "sub_start" || st == "sub_stop"
	was := strings.Fields(sys.Line(file, 1))
	if !sub && !h.StForce && len(was) > 0 && was[0] == st {
		return
	}
	rid := h.Rid
	if h.RidUsed {
		rid = wire.RandHex(8)
	}
	spec, x, nomsg := h.Spec, h.X, h.NoMsg
	defer func() { h.Spec, h.X, h.NoMsg = spec, x, nomsg }()
	// The level and what it kept back, read now.
	h.prep(append(append(turn[:len(turn):len(turn)], wire.Param{K: "st", V: st}), h.alertParams()...))
	h.NoMsg = true
	if sub {
		h.send("state", rid, "tunnel", "", "")
		return
	}
	// Line: the state to compare with (- after a turn's end), its second, its rid (a
	// state waiting for its second goes only while this is its rid).
	cmp := st
	if len(turn) > 0 {
		cmp = "-"
	}
	_ = sys.Write(file, cmp+" "+itoa(h.Now)+" "+rid+"\n")
	// (Not the session's end: no other state follows it, and the agent waits for this run.)
	if st != "ended" && len(was) > 1 && was[1] == itoa(h.Now) {
		h.later(Job{Kind: "state", A: []string{rid}})
		return
	}
	h.send("state", rid, "tunnel", "", "")
}

func (h *Hook) lateState(j *Job) {
	time.Sleep(time.Second)
	if f := strings.Fields(sys.Line(h.run(h.Sid+".st"), 1)); len(f) < 3 || f[2] != j.A[0] {
		return
	}
	h.sendAgain("state", "tunnel")
}

// sendAgain sends event ev from a child, with a new rid and the time it is now.
func (h *Hook) sendAgain(ev, scope string) {
	h.Now = time.Now().Unix()
	h.TS = h.Now
	h.Rid = wire.RandHex(8)
	if h.Spec != nil {
		h.respec()
	}
	var hold holds
	if scope != "tunnel" {
		hold = h.holdRelays(ev, h.Rid)
	}
	h.deliver(&Job{Ev: h.newEvent(ev, h.Rid), Scope: scope, Hold: hold})
}

// turnEnded: a turn ended without a state event (done, a question, error, auth). The
// comparison starts over, so the next turn's running goes though it was the last
// state sent, and a state still waiting for its second is dropped.
func (h *Hook) turnEnded() {
	f := h.run(h.Sid + ".st")
	if w := strings.Fields(sys.Line(f, 1)); len(w) > 1 {
		_ = sys.Write(f, "- "+w[1]+" -\n")
	}
}

// --- the agent as a program -------------------------------------------------------

// probeUnset are the session's variables an agent run by the hook must not see.
var probeUnset = []string{"CLAUDECODE", "CLAUDE_CODE_ENTRYPOINT", "CLAUDE_CODE_SESSION_ID", "CLAUDE_CODE_CHILD_SESSION",
	"CLAUDE_CODE_EXECPATH", "CLAUDE_CODE_SESSION_ATTENDED", "CLAUDE_CODE_MESSAGING_SOCKET", "CLAUDE_CODE_MESSAGING_TOKEN",
	"CLAUDE_CODE_EXPERIMENTAL_AGENT_TEAMS", "CLAUDE_EFFORT", "CLAUDE_PID", "CLAUDE_ENV_FILE", "AI_AGENT",
	"GROK_HOOK_EVENT", "LC_SIMPLETERM_TAB", "SIMPLETERM"}

// probeCmd is an agent's executable as the hook runs it: in ~/.simpleterm/probe, a
// folder without project settings, with SIMPLETERM_PROBE=1, which makes every hook
// the agent runs do nothing (if/usage-ask#run).
func probeCmd(h *Hook, exe string, args ...string) (*exec.Cmd, error) {
	dir := filepath.Join(h.StDir, "probe")
	if err := sys.MkPrivate(dir); err != nil {
		return nil, err
	}
	c := exec.Command(exe, args...)
	c.Dir = dir
	c.Env = sys.EnvWithout(os.Environ(), append([]string{"SIMPLETERM_PROBE", "PWD"}, probeUnset...),
		"SIMPLETERM_PROBE=1", "PWD="+dir, "AGY_CLI_DISABLE_AUTO_UPDATE=true")
	sys.OwnGroup(c)
	return c, nil
}

func probeOutput(h *Hook, exe string, args ...string) (string, error) {
	c, err := probeCmd(h, exe, args...)
	if err != nil {
		return "", err
	}
	var b strings.Builder
	c.Stdout = &b
	c.WaitDelay = time.Second
	if err = c.Start(); err != nil {
		return "", err
	}
	g := sys.GroupOf(c)
	t := time.AfterFunc(15*time.Second, g.Kill)
	err = c.Wait()
	t.Stop()
	return b.String(), err
}
