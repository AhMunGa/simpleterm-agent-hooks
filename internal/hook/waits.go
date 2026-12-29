package hook

import (
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/AhMunGa/simpleterm-agent-hooks/internal/links"
	"github.com/AhMunGa/simpleterm-agent-hooks/internal/sys"
	"github.com/AhMunGa/simpleterm-agent-hooks/internal/wire"
)

// Waits a phone can only show (if/relay-wait-ends#alert-only, #window), and those whose hook still waits for the
// answer (hold): the session's next ending hook tells that they are over. Record
// run/aw.<agent>.<session>.<m|a<subagent>>.<rid>: line 1 the req.id, 2 how the waiting
// call's tool end is known, then "l <rid> <link file>" for each tunnel the wait went to,
// then for match t one "f <field> <digest>" per top-level field of the tool input, and "s ..." and
// "w ..." for what a sub-agent asks (subwait.go). The relays it went to are in run/rl.<rid> (bells.go).
// Written before anything goes out.

func cleanID(v string) string {
	b := make([]byte, 0, min(len(v), 200))
	for i := 0; i < len(v) && len(b) < 200; i++ {
		if wire.IsID(v[i : i+1]) {
			b = append(b, v[i])
		}
	}
	return string(b)
}

type waitLink struct{ rid, file string }

// keepAlert keeps the alert about to be sent (rid) to every link as a wait of this
// session, also where no link hears of it: an app that connects later asks what waits (Live). match: "c <call id>" (the asking tool's start), "r <request id>" (OpenCode:
// its answer events), "t" (the same tool with the same input), "n" (no tool end ends it).
func (h *Hook) keepAlert(rid, match string) {
	if h.AwSid == "" || h.Spec == nil {
		return
	}
	h.keepRelays(rid)
	// An alert without a request is named by its own rid (if/event-v2-request#res).
	id := h.Spec.S("req.id")
	first(&id, rid)
	h.writeWait(rid, id, match, h.tunnelWaits(rid))
}

// keepRelays writes down the relay links that alert rid, a question, is about to go to: those whose
// level lets it through. The send's own answer for this rid, never a second read of the file. false:
// there is none.
func (h *Hook) keepRelays(rid string) bool {
	hold := h.holdRelays("question", rid)
	o := owed{Rid: rid, Until: time.Now().Unix(), Later: true}
	for _, l := range h.relayLinks() {
		if !hold[l.ID] {
			o.To = append(o.To, owe{File: l.File, ID: l.ID, Rid: rid})
		}
	}
	if len(o.To) > 0 {
		h.owes(o)
	}
	return len(o.To) > 0
}

// tunnelWaits are the tunnels, as a record of what rid goes to names them. None hears of a worker's request, nor of its end.
func (h *Hook) tunnelWaits(rid string) (to []waitLink) {
	if h.Worker {
		return nil
	}
	for _, f := range h.Links {
		if tunnelKind(f) {
			to = append(to, waitLink{rid, f})
		}
	}
	return to
}

// keep keeps the copies of a request that is handed back to the agent's window: each tunnel
// told it went there (its card stays), with the rid it carried there.
func (r *request) keep() {
	h := r.h
	if h.AwSid == "" {
		return
	}
	var to []waitLink
	for _, k := range r.links {
		if k.told() {
			to = append(to, waitLink{k.rid, k.l.File})
		}
	}
	h.writeWait(h.Rid, r.id, h.agent().handed(h), to)
}

func (h *Hook) writeWait(rid, id, match string, to []waitLink) {
	m, fields := h.matchLines(match)
	var b strings.Builder
	b.WriteString(cleanID(id) + "\n" + m + "\n")
	for _, l := range to {
		b.WriteString("l " + l.rid + " " + l.file + "\n")
	}
	b.WriteString(fields)
	if h.SubID != "" {
		h.stands(rid, b.String())
		return
	}
	// A request that this hook held and that is over meanwhile is not kept again.
	if h.heldEnded() {
		return
	}
	_ = sys.Write(h.waitFile(rid), b.String())
}

// matchLines are line 2 of a record and its field lines: how the end of the waiting call is known (toolEnds).
func (h *Hook) matchLines(match string) (m, fields string) {
	m = "n"
	switch kind, v, _ := strings.Cut(match, " "); kind {
	case "c", "r":
		if v = cleanID(v); v != "" {
			m = kind + " " + v
		}
	case "t":
		// Without a whole input or a field to tell the call by, no tool end ends it: late,
		// never early.
		if ds := h.inputDigests(); len(ds) > 0 && cleanID(h.Tool) != "" {
			m = "t " + cleanID(h.Tool)
			for _, d := range ds {
				fields += "f " + d.field + " " + d.sum + "\n"
			}
		}
	}
	return m, fields
}

type fieldDigest struct{ field, sum string }

// inputDigests are the top-level fields of this event's tool input, each with a digest
// of its values in the input's order (the agent writes one input the same way in both
// hooks). None for an input that is not whole (its container is a fact only when it was
// closed) and for more than 64 fields.
func (h *Hook) inputDigests() []fieldDigest {
	whole := false
	var names []string
	text := map[string]*strings.Builder{}
	for _, l := range h.facts() {
		if l.P == "tool_input" && l.T == 'j' {
			whole = true
		}
		r, ok := strings.CutPrefix(l.P, "tool_input.")
		if !ok || l.T == 'j' {
			continue
		}
		f, _, _ := strings.Cut(r, ".")
		if f = strings.NewReplacer(".", "", ":", "").Replace(cleanID(f)); f == "" {
			continue
		}
		b := text[f]
		if b == nil {
			b = &strings.Builder{}
			text[f] = b
			names = append(names, f)
		}
		b.WriteString(l.P + "\t" + string(l.T) + "\t" + l.V + "\n")
	}
	if !whole || len(names) > 64 {
		return nil
	}
	out := make([]fieldDigest, len(names))
	for k, f := range names {
		out[k] = fieldDigest{f, wire.Key(text[f].String())}
	}
	return out
}

// toolEnds tells whether this tool end is the end of a record's waiting call: the same
// call id, or the same tool name and the same digest in every field both inputs have
// (one at least).
func (h *Hook) toolEnds(rec string) bool {
	kind, v, _ := strings.Cut(sys.LineOf(rec, 2), " ")
	switch {
	case v == "":
		return false
	case kind == "c":
		return v == cleanID(h.ToolUseID)
	case kind != "t" || v != cleanID(h.Tool):
		return false
	}
	was := map[string]string{}
	sys.Lines(rec, func(l string) {
		if f := strings.Fields(l); len(f) == 3 && f[0] == "f" {
			was[f[1]] = f[2]
		}
	})
	n := 0
	for _, d := range h.inputDigests() {
		if s, ok := was[d.field]; ok {
			if s != d.sum {
				return false
			}
			n++
		}
	}
	return n > 0
}

// hasWaits tells whether a wait of an agent is kept, of any session.
func hasWaits(runDir, agent string) bool { return waitsAs(runDir, "aw."+agent+".") }

func (h *Hook) keptWaits(pre string) bool { return waitsAs(h.runDir(), pre) }

// waitsNow tells whether a request of the session, or of a sub-agent of it, is open.
func (h *Hook) waitsNow() bool {
	key, _ := h.session()
	return h.keptWaits("aw."+h.Agent+"."+h.AwSid+".") || len(h.subWaits(key)) > 0
}

func waitsAs(runDir, pre string) bool {
	es, _ := os.ReadDir(runDir)
	return slices.ContainsFunc(es, func(e os.DirEntry) bool { return strings.HasPrefix(e.Name(), pre) })
}

// endWaits ends the kept waits of this hook's session and sub-agent in the background
// (gone from the main session: every wait of the session; req: that request's waits in
// any session).
func (h *Hook) endWaits(out string, toolEnd bool, req string) {
	pre := "aw." + h.Agent + "."
	if req == "" {
		if h.AwSid == "" {
			return
		}
		pre += h.AwSid + "."
		if out != "gone" || h.AwWho != "m" {
			pre += h.AwWho + "."
		}
	}
	es, _ := os.ReadDir(h.runDir())
	var files []string
	for _, e := range es {
		name := e.Name()
		// One being ended by another hook (renamed) has no rid at its end.
		if !strings.HasPrefix(name, pre) || !wire.IsHex(name[strings.LastIndexByte(name, '.')+1:], 16) {
			continue
		}
		rec, err := sys.Head(h.run(name), 65536)
		if err != nil || (req != "" && sys.LineOf(rec, 2) != "r "+req) || (toolEnd && !h.toolEnds(rec)) {
			continue
		}
		files = append(files, h.run(name))
	}
	h.over(byForm, files, out)
}

// over ends the waits kept in files: each link they went to hears out, and what that rests on. Of
// several that end one, the first does. One older than anybody can be told of (owedLife) is dropped unsent.
func (h *Hook) over(on basis, files []string, out string) {
	var to []Addressed
	var c *Hook
	n, due, subs := 0, false, map[string]subGone{}
	for _, f := range files {
		rec, err := sys.Head(f, 65536)
		if err != nil {
			continue
		}
		w, sub := subOf(f, rec)
		unlock := func() {}
		if sub {
			unlock = h.subLock(w.key)
		}
		age, _ := sys.Age(f)
		mine := f + ".x" + strconv.Itoa(os.Getpid())
		if err = h.putAway(f, mine); err == nil {
			// As it is now: a request handed to its window got its links just before.
			rec, _ = sys.Head(mine, 65536)
			_ = sys.Remove(mine)
		}
		unlock()
		if err != nil {
			continue
		}
		if sub {
			if _, seen := subs[w.key]; !seen {
				subs[w.key] = subOld
			}
			if !w.w.Blind || age < subBlind {
				subs[w.key] = subJust
			}
		}
		if age > owedLife {
			continue
		}
		n++
		due = h.relayOver(f[strings.LastIndexByte(f, '.')+1:], out) || due
		if sub {
			// Its session's, though a hook of the sub-agent may end it.
			c = h.asSession(w.id)
		} else {
			// The common fields in a copy: this hook may still lift a sub-agent to its parent.
			cp := *h
			c = &cp
		}
		c.jobs = nil
		c.common()
		h.jobs = append(h.jobs, c.jobs...)
		to = append(to, c.results(on, rec, out)...)
	}
	if n > 0 {
		h.log("wait-end out="+out, "n="+strconv.Itoa(n))
	}
	switch h.Ev {
	case evPrompt, evStop, evFail, evCancel, evEnd: // (these say themselves what it does now)
	default:
		if n > 0 && h.Worker && h.turnGoesOn() {
			// Its app heard that it waits (workerTells), and hears of no request's end.
			w := h.fork()
			w.sendState("running", nil)
			h.adopt(w)
		}
	}
	if len(to) > 0 || due {
		c.jobs = nil
		c.later(Job{Kind: "results", To: to})
		h.jobs = append(h.jobs, c.jobs...)
	}
	for key, gone := range subs {
		h.settleAfter(key, "", gone)
	}
}

// results tell each tunnel of the wait in rec that it came to out.
func (h *Hook) results(on basis, rec, out string) (to []Addressed) {
	id := cleanID(sys.LineOf(rec, 1))
	sys.Lines(rec, func(l string) {
		p := strings.SplitN(l, " ", 3)
		if len(p) != 3 || p[0] != "l" || !wire.IsHex(p[1], 16) {
			return
		}
		// Tunnels too: a late hook (Antigravity's next model call) sends the app no state that
		// would close the card (AhMunGa/simple-term#1541).
		if l, _ := links.Load(p[2], h.runDir()); l != nil {
			to = append(to, Addressed{p[2], h.resultEvent(on, "req", id, p[1], out, "")})
		}
	})
	return to
}

// waitEnds: what this event ends (agent.ends): waits that are kept, and calls that may ask.
func (h *Hook) waitEnds() {
	switch e := h.agent().ends(h); e.what {
	case endCall:
		h.callsOver(h.AwSid+"."+h.AwWho+".", true)
		h.endWaits(e.out, true, "")
	case endTurn:
		h.callsOver(h.AwSid+"."+h.AwWho+".", false)
		h.endWaits(e.out, false, "")
	case endRequest:
		h.endWaits(e.out, false, e.req)
	case endSession:
		if h.SubID == "" {
			h.callsOver(h.AwSid+".", false)
			h.subsEnd()
		}
		h.endWaits(e.out, false, "")
	}
	// What went with a sub-agent's request, or was to tell of it, may have been killed.
	if key, _ := h.session(); key != "" && (sys.IsFile(h.run("sh."+key)) || len(h.subWaits(key)) > 0) {
		h.settle(key, "")
	}
}
