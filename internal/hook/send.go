package hook

import (
	"context"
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
	Replay             bool   // a request sent again to a connection that opened while it waits
	Waited             int64  // on a replay: the seconds its hook has waited already
	Fast               bool   // to a relay: the tunnels were asked first and this link needs the push now (if/relay-http#fast)
	NoTunnel           bool   // to a relay: no tunnel link was there to ask; a link with tunnel_routing=1 needs the push now
	WaitSec            int64  // a copy with a nonce: the seconds from its ts until the hook stops waiting (wait_sec)
	Bell               string // to a relay, with a nonce: where its answer is left (if/relay-bell)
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
	if !l.Tunnel {
		w.Bell = e.Bell
	}
	if e.Ev == "usage" {
		w.UsageV1, w.UsageV2 = e.UsageV1, e.UsageV2
	}
	if e.Ev == "done" {
		w.XFlags = e.XFlags
	}
	return wire.Build(&w)
}

// sealEnv is event e sealed for link l, "" when it cannot be.
func (h *Hook) sealEnv(l *links.Link, e *Event) (string, wire.Meta) {
	p, m := h.plain(l, e)
	// Tests compare the plaintext byte for byte: one file per event and link.
	if d := sys.TestEnv("PLAIN"); d != "" && sys.IsDir(d) {
		_ = sys.Write(filepath.Join(d, l.Short()+"."+e.Ev+"."+e.Rid+"."+strconv.Itoa(os.Getpid())), p)
	}
	env := wire.Seal(p, l.Enc, l.Mac, sys.TestEnv("IV"))
	if env == "" {
		h.log("seal-failed link=" + l.Short())
	}
	return env, m
}

// seal is the request body of an event for a tunnel, "" when it cannot be sealed.
func (h *Hook) seal(l *links.Link, e *Event) (string, wire.Meta) {
	env, m := h.sealEnv(l, e)
	if env == "" {
		return "", m
	}
	b := "{\"v\":1,\"rid\":\"" + e.Rid + "\",\"ev\":\"" + e.Ev + "\""
	if e.Nonce != "" {
		b += ",\"nh\":\"" + wire.Sha256(e.Nonce) + "\""
	}
	return b + ",\"env\":" + env + "}", m
}

// answer is what a link said to an event.
type answer struct {
	push  string // the push result, http<code> without one, seal
	code  int
	err   string // the error code of a 400
	tries int    // the tries it took (toRelay)
	off   bool   // a relay whose operator switched it off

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

// retryOK tells whether a call to a relay that got code is worth sending again: no answer (a connection that failed or
// broke, a time limit), a 408 (a proxy's, never the relay's) or a 5xx.
//
// What /v1/ingest answers (if/relay-http) and what the hook does:
//
//	200                    taken; links says what became of it on each: failed and limited are tried again, revoked
//	                       marks the link (run/<id>.revoked)
//	400, 401, 403, 404,
//	405, 413               refused for good: not tried again
//	410 revoked            the same, and every link of the call is marked
//	429 rate-limited       tried again
//	503 service-disabled   the links get nothing for relayPause (run/<id>.paused); a request whose window asks meanwhile
//	                       goes to them after that
//	503 status-disabled    not tried again; the links get no status push for relayPause (run/<id>.status-paused), what
//	                       waits for the person still goes
//	no answer, 408, 5xx    tried again
//
// The background child and notify --strict try 3 times at most, a hook that waits for the answer until its time is over.
func retryOK(code int) bool { return code == 0 || code == 408 || code >= 500 }

// leaveWait is how long the exit of an agent is held for a tunnel that does not answer: the SSH
// connection of a device that is asleep stays open for a while, and its port takes a request and
// says nothing.
const leaveWait = 2 * time.Second

func (h *Hook) leaving() bool { return !h.leaveBy.IsZero() }

// inTime is limit, but no longer than an agent that exits is held.
func (h *Hook) inTime(limit time.Duration) time.Duration {
	if h.leaving() {
		return min(limit, max(time.Until(h.leaveBy), time.Second))
	}
	return limit
}

// retryMin is the least time a retry needs left before the post's limit to be worth trying.
const retryMin = time.Second

// post sends a sealed body to a tunnel. It answers at once or not at all, and is never tried again: its port may be
// another program's by now.
func (h *Hook) post(ctx context.Context, l *links.Link, ev, body string, limit time.Duration) answer {
	if limit <= 0 || limit > 5*time.Second {
		limit = 5 * time.Second
	}
	if h.leaving() {
		limit = min(limit, leaveWait)
	}
	code, resp := l.Do(ctx, "POST", "/v1/ingest", body, limit, 4096)
	a := answer{code: code, push: "http" + code3(code), tries: 1}
	push := ""
	switch code {
	case 200:
		// It answers sent or suppressed and asks for nothing more (if/ssh-tunnel-http#push).
		if push = keep(jsonx.GetMap(resp, "push")["push"], lower); push != "" {
			a.push = push
		}
		a.readRoute(resp)
	case 410:
		_ = sys.Write(links.Revoked(h.runDir(), l.ID), "")
	case 400:
		a.err = keep(jsonx.GetMap(resp, "error")["error"], lower+strings.ToUpper(lower))
	}
	// The last event to a tunnel and its answer: a usage ask needs the app connected
	// (if/usage-ask#conditions).
	links.Sent(h.runDir(), l.ID, code3(code))
	if push == "" {
		push = "-"
	}
	words := []string{"ingest ev=" + ev, "link=" + l.Short(), "http=" + code3(code), "push=" + push}
	if a.routed {
		words = append(words, "route=skip"+strconv.Itoa(len(a.skipIDs)))
	}
	h.log(words...)
	return a
}

func code3(c int) string {
	s := strconv.Itoa(c)
	return "000"[:3-min(len(s), 3)] + s
}

// ingest sends event e to one link.
func (h *Hook) ingest(ctx context.Context, l *links.Link, e *Event, limit time.Duration) answer {
	if !l.Tunnel {
		return h.toRelays(ctx, e, []*links.Link{l}, asking{}, limit)[l.ID].answer
	}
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
var relayPause = 60 * time.Second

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
func (h *Hook) relayIsOff(l *links.Link) bool { return h.offFor(l) > 0 }

// offFor is how long it is still left alone for that.
func (h *Hook) offFor(l *links.Link) time.Duration {
	if l.Tunnel {
		return 0
	}
	a, ok := sys.Age(h.run(l.ID + ".paused"))
	if !ok || a <= -time.Minute || a >= relayPause {
		return 0
	}
	return min(relayPause-a, relayPause)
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
	if h.Worker && ev != "state" {
		h.workerTells(ev)
		return
	}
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
// A relay link left gets it at once and with fast where nothing would tell the relay it was seen; otherwise a few
// seconds later, when the app has told the relay that it showed it, so a device that is connected gets no second
// alert (relayAlert).
//
// It gives the number of links that took the event (HTTP 200), for a caller that waits for it
// (sendNow: simpleterm notify --strict).
func (h *Hook) deliver(j *Job) (took int) {
	if h.Worker && j.Ev.Ev != "state" {
		h.workerTells(j.Ev.Ev)
		return 0
	}
	tunnels, relays := h.loadLinks()
	var mu sync.Mutex
	var told []answer
	if j.Scope != "relay" {
		var wg sync.WaitGroup
		for _, l := range tunnels {
			wg.Go(func() {
				a := h.ingest(context.Background(), l, j.Ev, 0)
				mu.Lock()
				defer mu.Unlock()
				if a.ok() {
					took++
				}
				told = append(told, a)
			})
		}
		wg.Wait()
	}
	taken := func() {
		if took > 0 && j.File != "" {
			_ = sys.Write(j.File, j.Text+"\n")
		}
	}
	taken()
	if j.Scope == "tunnel" {
		return took
	}
	// The relay links, but those the levels keep the event from (holdRelays) and those the route leaves out.
	rt := j.route()
	if j.Scope != "relay" {
		rt = routeOf(told)
	}
	relays = slices.DeleteFunc(relays, func(l *links.Link) bool {
		if j.Hold[l.ID] {
			return true
		}
		if rt.skip[l.ID] {
			h.log("route ev="+j.Ev.Ev, "skip link="+l.Short())
		}
		return rt.skip[l.ID]
	})
	if len(relays) == 0 {
		h.mayAlert(j.Ev.Rid, nil)
		return took
	}
	e := *j.Ev
	e.Fast, e.NoTunnel = rt.fast, rt.away
	if n := h.relayAlert(&e, relays); n > 0 {
		took += n
		taken()
	}
	return took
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

// stNotified is no state of the session: its agent runs its Notification hook now, at the moment when it puts its own
// notice into the terminal (OSC 9, 99, 777). By it the app tells that notice from another program's.
// stRetry is none either: a call of its model failed (try: which one in a row), and the agent asks again or gives up, which its
// next event tells.
const stNotified, stRetry = "notified", "retry"

// sendState sends a state (if/event-v2-turn#state) to the tunnels when the
// session's state changed, one a second at most: a change within the second goes a
// second later unless another replaced it, but for the session's end, which goes at once. A turn's end starts the comparison over:
// a state that ends a turn (turn: its fields) is followed by whatever state comes
// next. A subagent's start or stop is an event of its own, and so are notified and retry: sent each time, at once.
func (h *Hook) sendState(st string, turn []wire.Param) {
	if !h.hasTunnel() {
		return
	}
	file, sub := h.run(h.Sid+".st"), st == "sub_start" || st == "sub_stop" || st == stNotified || st == stRetry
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
	h.prep(byForm, append(append(turn[:len(turn):len(turn)], wire.Param{K: "st", V: st}), h.alertParams()...))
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

// sendAgain sends event ev from a child, with a new rid and the time it is now, to the links as they are now: the app
// that was there when the child began may have come back with another (a phone does so all day).
func (h *Hook) sendAgain(ev, scope string) {
	h.refreshLinks()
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
// state sent, and a state still waiting for its second is dropped: not a worker's, which is what tells of the end (workerTells).
func (h *Hook) turnEnded() {
	f := h.run(h.Sid + ".st")
	if w := strings.Fields(sys.Line(f, 1)); len(w) > 1 {
		waits := "-"
		if h.Worker && len(w) > 2 {
			waits = w[2]
		}
		_ = sys.Write(f, "- "+w[1]+" "+waits+"\n")
	}
}

// workerTells is what goes out in the place of event ev of a worker, on every path that sends one (send, deliver): its app
// hears that it waits, or that its turn is over, and nobody is asked or alerted (if/event-v2-turn#subordinate).
func (h *Hook) workerTells(ev string) {
	switch asks := h.Spec.S("req.id") != ""; {
	case ev == "permission", ev == "question" && asks:
		h.sendState("waiting", nil)
	case ev == "question" && h.Spec.S("turn.end") == "background":
		// Its turn ended on a question, beside work that goes on.
		h.sendState("background", []wire.Param{{K: "turn", V: "1"}, {K: "end", V: "background"}})
	case ev == "question", ev == "done", ev == "error", ev == "auth":
		h.sendState("idle", []wire.Param{{K: "turn", V: "1"}, {K: "end", V: "idle"}})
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
