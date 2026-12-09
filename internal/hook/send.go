package hook

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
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
}

func (h *Hook) newEvent(ev, rid string) *Event {
	return &Event{Rid: rid, Ev: ev, TS: itoa(h.TS), Spec: h.Spec, MsgF: h.MsgF, TitleF: h.TitleF, NoMsg: h.NoMsg,
		XFlags: h.XFlags, UsageV1: h.UsageV1, UsageV2: h.UsageV2, WaitOv: h.WaitOv}
}

// plain is the event's plaintext for one link: the v1 fields only
// (if/event-envelope#fields) for notify and test, the v2 fields too for others.
func (h *Hook) plain(l *links.Link, e *Event) (string, wire.Meta) {
	if e.Spec != nil && e.Ev != "notify" && e.Ev != "test" {
		w := wire.Event{Rid: e.Rid, Ev: e.Ev, App: h.App, Nonce: e.Nonce, Host: jsonx.TextAll(l.Label), Cwd: h.CwdF,
			Msg: e.MsgF, HasMsg: !e.NoMsg, TS: e.TS, Spec: e.Spec, Tunnel: l.Tunnel, Fmt2: l.Fmt2,
			Decide: e.Nonce != "", WaitOv: e.WaitOv, Replay: e.Replay}
		if e.Ev == "usage" {
			w.UsageV1, w.UsageV2 = e.UsageV1, e.UsageV2
		}
		if e.Ev == "done" {
			w.XFlags = e.XFlags
		}
		return wire.Build(&w)
	}
	p := "{\"v\":1,\"rid\":\"" + e.Rid + "\",\"ev\":\"" + e.Ev + "\",\"app\":\"" + h.App + "\",\"host\":\"" +
		jsonx.Text(l.Label, 64, 256) + "\",\"cwd\":\"" + jsonx.Trim(h.CwdF, 64, 256) + "\""
	if e.Ev == "usage" {
		p += e.UsageV1
	} else {
		if e.Ev == "notify" {
			p += ",\"title\":\"" + e.TitleF + "\""
		}
		p += ",\"msg\":\"" + jsonx.Trim(e.MsgF, 200, 800) + "\""
	}
	if e.Ev == "done" {
		p += e.XFlags
	}
	if e.Nonce != "" {
		p += ",\"nonce\":\"" + e.Nonce + "\""
	}
	return p + ",\"ts\":" + e.TS + "}", wire.Meta{}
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
	return b + ",\"env\":" + env + "}", m
}

// answer is what a link said to an event.
type answer struct {
	push string // the push result, http<code> without one, seal
	code int
	err  string // the error code of a 400
	held bool   // the app holds the request back for a wait the user is looking at
}

func (a answer) ok() bool { return a.code == 200 }

func keep(s, set string) string {
	return strings.Map(func(r rune) rune {
		if strings.ContainsRune(set, r) {
			return r
		}
		return -1
	}, s)
}

const lower = "abcdefghijklmnopqrstuvwxyz-"

// post sends a sealed body. A tunnel answers at once or not at all (a dead port may
// belong to something else by now); a relay may hold the request a few seconds.
func (h *Hook) post(ctx context.Context, l *links.Link, ev, body string, limit time.Duration) answer {
	if limit <= 0 || limit > 20*time.Second {
		limit = 20 * time.Second
	}
	if l.Tunnel {
		limit = min(limit, 5*time.Second)
	}
	code, resp := l.Do(ctx, "POST", "/v1/ingest", body, limit, 4096)
	a := answer{code: code, push: "http" + code3(code)}
	push := ""
	switch code {
	case 200:
		g := jsonx.GetMap(resp, "push", "held")
		if push = keep(g["push"], lower); push != "" {
			a.push = push
		}
		a.held = g["held"] == "true"
	case 410:
		_ = sys.Write(links.Revoked(h.runDir(), l.ID), "")
	case 400:
		a.err = keep(jsonx.GetMap(resp, "error")["error"], lower+strings.ToUpper(lower))
	}
	// The last event to a tunnel and its answer: a usage ask needs the app connected
	// (if/usage-ask#conditions).
	if l.Tunnel {
		links.Sent(h.runDir(), l.ID, code3(code))
	}
	if push == "" {
		push = "-"
	}
	h.log("ingest ev="+ev, "link="+l.Short(), "http="+code3(code), "push="+push)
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
	return l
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
	hold := scope != "tunnel" && h.hasRelay() && h.holdRelays(ev, rid)
	h.later(Job{Kind: "send", Ev: h.newEvent(ev, rid), Scope: scope, NoRelay: hold, File: file, Text: text})
}

// deliver sends a job's event. Tunnels go first: the app reports a shown event to
// the relay ("seen"), which holds a push for a few seconds to hear that, so a device
// that is connected gets no second alert.
func (h *Hook) deliver(j *Job) {
	tunnels, relays := h.loadLinks()
	var mu sync.Mutex
	var held []*links.Link
	each := func(ls []*links.Link) {
		var wg sync.WaitGroup
		for _, l := range ls {
			wg.Go(func() {
				a := h.ingest(context.Background(), l, j.Ev, 0)
				mu.Lock()
				defer mu.Unlock()
				if a.ok() && j.File != "" {
					_ = sys.Write(j.File, j.Text+"\n")
				}
				if a.held && l.Tunnel && l.Fmt2 {
					held = append(held, l)
				}
			})
		}
		wg.Wait()
	}
	if j.Scope != "relay" {
		each(tunnels)
	}
	if j.Scope != "tunnel" && !j.NoRelay {
		each(relays)
	}
	// An undecidable request that a tunnel holds back for a wait the user is looking
	// at is told again while it is open (if/ssh-tunnel-wait#held-undecidable).
	if len(held) > 0 && j.Ev.Spec != nil && (j.Ev.Spec.Has("req.wait", "none") || h.Hb.Kind == "claude_ask") {
		h.heldWait(j.Ev, held)
	}
}

// --- states ---------------------------------------------------------------------

// sendState sends a state (if/event-v2-turn#state) to the tunnels when the
// session's state changed, one a second at most: a change within the second goes a
// second later unless another replaced it. A turn's end starts the comparison over:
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
	if len(was) > 1 && was[1] == itoa(h.Now) {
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
	hold := scope != "tunnel" && h.hasRelay() && h.holdRelays(ev, h.Rid)
	h.deliver(&Job{Ev: h.newEvent(ev, h.Rid), Scope: scope, NoRelay: hold})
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
