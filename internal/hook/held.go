package hook

import (
	"context"
	"os"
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

// Held undecidable requests (if/ssh-tunnel-wait#held-undecidable). The hook does not
// wait on an undecidable request: a waiting hook would delay or hide the agent's own
// window. When a tunnel answers held, the background child that sent the event stays:
// every 5 seconds it checks the agent's own record of the window and sends the same
// request again (new rid, no nonce) to the tunnels that held it.

// heldInfo is what only the hook itself can know: the agent's pid (the hook's parents
// are gone later) and the notes of terminal answers there were. Kind names the
// agent's record of the window: claude_ask, claude_form, agy_ask, grok_call (question,
// plan review), grok_perm; "" when there is none.
type heldInfo struct {
	Kind string
	Pid  int
	Base string
}

func (h *Hook) heldPrep(kind string) {
	h.Hb = heldInfo{Kind: kind}
	// A Claude Code subagent's request is never told from the session file.
	if kind == "" || !h.hasTunnel() || (strings.HasPrefix(kind, "claude_") && h.AgentID != "") {
		return
	}
	h.Hb.Pid, _ = agentPid()
	h.Hb.Base = h.resNotes()
}

func testInt(name string, def int64) int64 {
	if n, ok := sys.Uint(sys.TestEnv(name)); ok {
		return n
	}
	return def
}

func fileKey(v string) string {
	b := []byte(v[:min(len(v), 80)])
	for i, c := range b {
		if (c < '0' || c > '9') && (c < 'A' || c > 'Z') && (c < 'a' || c > 'z') && strings.IndexByte("_.-", c) < 0 {
			b[i] = '_'
		}
	}
	return string(b)
}

// heldWait tells the tunnels again until the window closes, 9 minutes at most. One
// sender per request (run/held.<session>.<key> holds its pid), 8 per user.
func (h *Hook) heldWait(e *Event, held []*links.Link) {
	id, nid := e.Spec.S("req.id"), e.Spec.S("req.nid")
	ok := h.Hb.Pid > 0
	key := id
	switch h.Hb.Kind {
	case "claude_ask", "claude_form":
	case "agy_ask":
		// Its req.id is new at every hook run.
		key = nid
		ok = ok && jsonx.IsDigits(nid) && inputFile(h.TPath) != ""
	case "grok_call", "grok_perm":
		ok = ok && id != "" && !strings.HasPrefix(id, "st-") && inputFile(h.TPath) != ""
	default:
		ok = false
	}
	if !ok {
		h.log("held: no record of " + h.Agent + "'s window to tell it by (stop)")
		return
	}
	mark, me := h.run("held."+h.Sid+"."+fileKey(key)), strconv.Itoa(os.Getpid())+"\n"
	alive := func(f string) bool {
		p, ok := sys.Uint(sys.Line(f, 1))
		return ok && sys.Alive(int(p))
	}
	if !sys.Claim(mark, me) {
		if alive(mark) {
			h.log("held: another sender has it (stop)")
			return
		}
		// A mark whose sender is gone does not count.
		if sys.Write(mark, me) != nil {
			return
		}
	}
	w := &claudeWindow{h: h, pid: h.Hb.Pid}
	clean := func() { _ = os.Remove(mark); w.dropMark() }
	defer clean()
	stop := sys.OnEnd(func() { clean(); os.Exit(0) })
	defer stop()
	n := 0
	ms, _ := filepath.Glob(h.run("held.*"))
	for _, m := range ms {
		if m != mark && alive(m) {
			n++
		}
	}
	if n >= 8 {
		h.log("held: too many senders (stop)")
		return
	}
	limit, every := testInt("HELD_CAP", 540), max(testInt("HELD_EVERY", 5), 1)
	first, t0 := time.Now(), h.Start
	seen, miss := false, 0
	for {
		time.Sleep(time.Duration(every) * time.Second)
		switch {
		case time.Now().Unix()-t0 >= limit:
			h.log("held: limit (stop)")
			return
		case !sys.Alive(h.Hb.Pid):
			h.log("held: agent gone (stop)")
			return
		}
		// A link gone or revoked (its tab closed): nothing left to tell there.
		live := held[:0]
		for _, l := range held {
			if l, _ := links.Load(l.File, h.runDir()); l != nil {
				live = append(live, l)
			}
		}
		if held = live; len(held) == 0 {
			return
		}
		if h.answeredLocally(h.Hb.Base, t0, h.FP) {
			h.log("held: answered at the terminal (stop)")
			return
		}
		switch w.lookHeld(id, nid) {
		case winOpen:
			seen, miss = true, 0
		case winOther:
			what := h.Tool
			if what == "" {
				what = h.NType
			}
			h.log("held: unknown waitingFor \"" + w.unk + "\" for " + what + " (stop)")
			return
		case winUnknown:
			// Not read: the first check within 5 s of the first send, later 3 in a row.
			if !seen && time.Since(first) < 5*time.Second {
				continue
			}
			if miss++; seen && miss < 3 {
				continue
			}
			fallthrough
		default:
			h.log("held: the window is not open (stop)")
			return
		}
		// One round: one new rid for every tunnel, a fresh time.
		h.Now = time.Now().Unix()
		h.TS = h.Now
		h.respec()
		again := h.newEvent(e.Ev, wire.RandHex(8))
		again.MsgF, again.NoMsg, again.WaitOv = e.MsgF, e.NoMsg, e.WaitOv
		still := make([]bool, len(held))
		var wg sync.WaitGroup
		for k, l := range held {
			wg.Go(func() {
				h.log("held-bg link="+l.Short(), "again")
				still[k] = h.ingest(context.Background(), l, again, 5*time.Second).held
			})
		}
		wg.Wait()
		live = held[:0]
		for k, l := range held {
			if still[k] {
				live = append(live, l)
			}
		}
		if held = live; len(held) == 0 {
			return
		}
	}
}

// tunnelProbe is true if a tunnel answered (if/ssh-tunnel-http#probe): HTTP 404 with
// error unknown, and not shown:false, to a decision poll of an unknown rid.
func (h *Hook) tunnelProbe() bool {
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
