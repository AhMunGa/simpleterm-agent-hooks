package hook

import (
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/AhMunGa/simpleterm-agent-hooks/internal/links"
	"github.com/AhMunGa/simpleterm-agent-hooks/internal/sys"
	"github.com/AhMunGa/simpleterm-agent-hooks/internal/wire"
)

// Waits a phone can only show (if/relay-wait-ends#alert-only, #window): the session's
// next ending hook tells the links (tunnels and relays) that they are over. Record
// run/aw.<agent>.<session>.<m|a<subagent>>.<rid>: line 1 the req.id, 2 how the waiting
// call's tool end is known, then "l <rid> <link file>" for each link the wait went to,
// then for match t one "f <field> <digest>" per top-level field of the tool input.
// Written before the alert goes out, never after its answer: an end that overtakes the
// alert is kept by the relay (if/relay-resolved#relay).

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
// session. match: "c <call id>" (the asking tool's start), "r <request id>" (OpenCode:
// its answer events), "t" (the same tool with the same input), "n" (no tool end ends it).
func (h *Hook) keepAlert(rid, match string) {
	if h.AwSid == "" || len(h.Links) == 0 || h.Spec == nil {
		return
	}
	// Only the links the alert goes to are kept: the tunnels, and the relay links whose level
	// lets it through. The send's own answer for this rid, never a second read of the file.
	// Every alert kept here is a question.
	hold := h.holdRelays("question", rid)
	var to []waitLink
	for _, f := range h.Links {
		if l, _ := links.Load(f, h.runDir()); l == nil || !hold[l.ID] {
			to = append(to, waitLink{rid, f})
		}
	}
	// A sub-agent's is kept with no link too: its end takes its session's alert back.
	if len(to) > 0 || h.SubID != "" {
		// An alert without a request is named by its own rid (if/event-v2-request#res).
		id := h.Spec.S("req.id")
		first(&id, rid)
		h.writeWait(rid, id, match, to)
	}
}

// keep keeps the copies of a request that is handed back to the agent's window: each link
// told it went there (the tunnels' cards stay too), with the rid it carried there.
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
	if len(to) == 0 && h.SubID == "" {
		return
	}
	match := "n"
	switch {
	case h.Agent == "opencode":
		match = "r " + h.ReqIn
	case (h.Agent == "claude" || h.Agent == "codex") && h.Event == "PermissionRequest":
		match = "t"
	}
	h.writeWait(h.Rid, r.id, match, to)
}

func (h *Hook) writeWait(rid, id, match string, to []waitLink) {
	var digests []fieldDigest
	m := "n"
	switch kind, v, _ := strings.Cut(match, " "); kind {
	case "c", "r":
		if v = cleanID(v); v != "" {
			m = kind + " " + v
		}
	case "t":
		// Without a whole input or a field to tell the call by, no tool end ends it: late,
		// never early.
		if digests = h.inputDigests(); len(digests) > 0 && cleanID(h.Tool) != "" {
			m = "t " + cleanID(h.Tool)
		} else {
			digests = nil
		}
	}
	var b strings.Builder
	b.WriteString(cleanID(id) + "\n" + m + "\n")
	for _, l := range to {
		b.WriteString("l " + l.rid + " " + l.file + "\n")
	}
	for _, d := range digests {
		b.WriteString("f " + d.field + " " + d.sum + "\n")
	}
	_ = sys.Write(h.run("aw."+h.Agent+"."+h.AwSid+"."+h.AwWho+"."+rid), b.String())
	if h.SubID != "" {
		h.subStands(rid, h.Follows)
	}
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
func hasWaits(runDir, agent string) bool {
	es, _ := os.ReadDir(runDir)
	for _, e := range es {
		if strings.HasPrefix(e.Name(), "aw."+agent+".") {
			return true
		}
	}
	return false
}

// endWaits ends the kept waits of this hook's session and sub-agent in the background
// (gone from the main session: every wait of the session; req: that request's waits in
// any session). One older than the relay keeps a request (1 hour) is dropped unsent.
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
	var to []Addressed
	var c *Hook
	n := 0
	for _, e := range es {
		name := e.Name()
		// One being ended by another hook (renamed) has no rid at its end.
		if !strings.HasPrefix(name, pre) || !wire.IsHex(name[strings.LastIndexByte(name, '.')+1:], 16) {
			continue
		}
		f := h.run(name)
		rec, err := sys.Head(f, 65536)
		if err != nil || (req != "" && sys.LineOf(rec, 2) != "r "+req) || (toolEnd && !h.toolEnds(rec)) {
			continue
		}
		age, _ := sys.Age(f)
		mine := f + ".x" + strconv.Itoa(os.Getpid())
		if os.Rename(f, mine) != nil {
			continue
		}
		_ = os.Remove(mine)
		h.subGone(name[strings.LastIndexByte(name, '.')+1:])
		if age > time.Hour {
			continue
		}
		n++
		if c == nil {
			// The common fields in a copy: this hook may still lift a sub-agent to its parent.
			cp := *h
			cp.jobs = nil
			cp.common()
			h.jobs = append(h.jobs, cp.jobs...)
			c = &cp
		}
		id := cleanID(sys.LineOf(rec, 1))
		sys.Lines(rec, func(l string) {
			p := strings.SplitN(l, " ", 3)
			if len(p) != 3 || p[0] != "l" || !wire.IsHex(p[1], 16) {
				return
			}
			// Tunnels too: a late hook (agy's next model call) sends the app no state that
			// would close the card (AhMunGa/simple-term#1541).
			if l, _ := links.Load(p[2], h.runDir()); l != nil {
				to = append(to, Addressed{p[2], c.resultEvent("req", id, p[1], out, "")})
			}
		})
	}
	if n == 0 {
		return
	}
	h.log("wait-end out="+out, "n="+strconv.Itoa(n))
	if len(to) > 0 {
		c.later(Job{Kind: "results", To: to})
		h.jobs = append(h.jobs, c.jobs[len(c.jobs)-1])
	}
}

// titleReply: the Stop of a hidden turn that names the thread (Codex) is no turn end. For
// Claude Code there is no evidence that one comes, but its Stop is checked too.
func (h *Hook) titleReply() bool {
	r := strings.TrimLeft(h.Last, " ")
	return h.Event == "Stop" && (h.Agent == "codex" || h.Agent == "claude") && (strings.HasPrefix(r, "{\\\"title\\\":") || strings.HasPrefix(r, "{\"title\":"))
}

// turnOther is true when the event names a turn other than the one the mark has: the
// report of a cancelled turn that came after the next turn had started (Grok Build
// 1.0.77 documents that it can).
func (h *Hook) turnOther() bool {
	if !wire.IsID(h.Tid) {
		return false
	}
	t := sys.Line(h.run(h.Sid+".turn"), 5)
	return t != "" && t != h.Tid
}

// waitEnds: the session's ending hooks end its kept waits (if/relay-wait-ends#agents):
// the waiting call's tool end, a turn end, the next prompt, OpenCode's answer events of
// that request, for a sub-agent's wait its own end; the session end says gone. Never a
// notification, a tool start (but Antigravity CLI's), a view event, or a hook of another session.
func (h *Hook) waitEnds() {
	switch h.Event {
	case "PostToolUse", "PostToolUseFailure", "postToolUse":
		if h.Agent != "agy" && h.Agent != "opencode" {
			h.endWaits("terminal", true, "")
		}
	case "PreToolUse":
		// agy runs its calls one after the other: the call before was answered.
		if h.Agent == "agy" {
			h.endWaits("terminal", false, "")
		}
	case "UserPromptSubmit", "userPromptSubmitted", "StopFailure", "agentStop", "PreInvocation":
		h.endWaits("terminal", false, "")
	case "Stop":
		if !h.titleReply() {
			h.endWaits("terminal", false, "")
		}
	case "StopCancelled":
		// A report that came after the next prompt ends nothing of the new turn.
		if !h.turnOther() {
			h.endWaits("terminal", false, "")
		}
	case "FormEnd", "ReqEnd":
		if r := cleanID(h.ReqIn); h.Agent == "opencode" && r != "" {
			h.endWaits("terminal", false, r)
		}
	case "SubagentStop", "subagentStop":
		if h.AgentID != "" {
			h.endWaits("terminal", false, "")
		}
	case "SessionEnd", "sessionEnd":
		if h.SubID == "" {
			h.subsEnd()
		}
		h.endWaits("gone", false, "")
	}
}
