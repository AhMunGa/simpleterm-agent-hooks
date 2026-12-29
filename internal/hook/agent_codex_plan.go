package hook

import (
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/AhMunGa/simpleterm-agent-hooks/internal/jsonx"
	"github.com/AhMunGa/simpleterm-agent-hooks/internal/sys"
	"github.com/AhMunGa/simpleterm-agent-hooks/internal/tabid"
	"github.com/AhMunGa/simpleterm-agent-hooks/internal/wire"
)

// The end of a Codex plan question (if/relay-resolved#sender). Codex's "Implement this
// plan?" picker is answered only in its own window. The question gets one end: terminal
// when the picker closed (screen watch, in a multiplexer that reads its pane) or the session went on, gone
// at the session's end. Record run/pq.<session>.<rid>: the question's req.id, plan
// fingerprint, cwd (JSON-escaped), sid and app; whoever renames it first sends the end, to the tunnels and
// to the relays it went to (bells.go). The screen text is only tested against the marker; it is never stored,
// logged or sent.

// planPrint is the fingerprint of a plan: the SHA-256 of its text.
func planPrint(esc string) string { return wire.Sha256(jsonx.Decode(esc)) }

func (h *Hook) planOpen(plan string) {
	if !h.Linked {
		return
	}
	relays := h.keepRelays(h.Rid)
	if sys.Write(h.run("pq."+h.Sid+"."+h.Rid), strings.Join([]string{h.Spec.S("req.id"), planPrint(plan), h.Cwd, h.RawSid, h.App}, "\n")+"\n") != nil {
		return
	}
	if !relays && !h.hasTunnel() {
		return
	}
	if read, _ := h.tab().ScreenCmd(); read == nil {
		return
	}
	h.later(Job{Kind: "plan", A: []string{h.Rid}})
}

// planEnd ends a question of a session when nobody did yet. on: what tells that it is over.
func (h *Hook) planEnd(on basis, sid, rid, out string) bool {
	f := h.run("pq." + sid + "." + rid)
	rec, err := sys.Head(f, 65536)
	age, _ := sys.Age(f)
	mine := f + ".x" + strconv.Itoa(os.Getpid())
	if err != nil || sys.Rename(f, mine) != nil {
		return false
	}
	_ = sys.Remove(mine)
	// One that nobody can be told of any more ends without a send.
	if age > owedLife || !h.Linked {
		return true
	}
	if h.Worker {
		// Its app heard that it waits. What a prompt and the session's end say of it goes by itself.
		if sid == h.Sid && h.Ev != evPrompt && h.Ev != evEnd {
			h.sendState("idle", []wire.Param{{K: "turn", V: "1"}, {K: "end", V: "idle"}})
		}
		return true
	}
	due := h.relayOver(rid, out)
	c := h.fork()
	c.common()
	if sid != h.Sid {
		// Another session's question carries its own sid and app; this hook's turn is not
		// that question's either.
		qs, app := sys.LineOf(rec, 4), sys.LineOf(rec, 5)
		if !wire.IsID(qs) || !isAgentName(app) {
			return true
		}
		a := []wire.Param{}
		for _, p := range c.AT {
			if p.K != "sid" && p.K != "tid" {
				a = append(a, p)
			}
		}
		c.AT, c.App = append(a, wire.Param{K: "sid", V: qs}), app
	}
	h.log("plan-end rid="+rid, "out="+out)
	c.facts()
	e := c.resultEvent(on, "req", cleanID(sys.LineOf(rec, 1)), rid, out, "")
	var to []Addressed
	for _, w := range h.tunnelWaits(rid) {
		to = append(to, Addressed{w.file, e})
	}
	if len(to) > 0 || due {
		c.later(Job{Kind: "results", To: to})
	}
	h.adopt(c)
	return true
}

// eachPlan calls fn for each open plan question (its session's key and rid).
func (h *Hook) eachPlan(fn func(sid, rid string)) {
	es, _ := os.ReadDir(h.runDir())
	for _, e := range es {
		r, ok := strings.CutPrefix(e.Name(), "pq.")
		k := strings.LastIndexByte(r, '.')
		if ok && k > 0 && wire.IsHex(r[k+1:], 16) {
			fn(r[:k], r[k+1:])
		}
	}
}

// planSince is since when a plan question of session id stands, 0 for none.
func (h *Hook) planSince(id string) (at int64) {
	h.eachPlan(func(sid, rid string) {
		if st, err := sys.Stat(h.run("pq." + sid + "." + rid)); err == nil && sid == sidKey(id) {
			at = st.ModTime().Unix()
		}
	})
	return at
}

// planMoved: this session went on (terminal) or ended (gone).
func (h *Hook) planMoved(out string) {
	h.eachPlan(func(sid, rid string) {
		if sid == h.Sid {
			h.planEnd(byForm, sid, rid, out)
		}
	})
}

// planApproved is Codex's answer 2 (rule 3): a prompt that reads the approved plan file
// ends every open plan question of this user with the same fingerprint and folder,
// whatever its session. The file is read only here, hashed and dropped.
func (h *Hook) planApproved() {
	p, ok := strings.CutPrefix(h.Prompt, "Read the approved plan at ")
	if p, ok = strings.CutSuffix(p, " and implement it."); !ok || h.Cwd == "" || !strings.HasPrefix(h.Prompt, "Read the ") {
		return
	}
	p = jsonx.Path(p)
	home := os.Getenv("CODEX_HOME")
	if home == "" {
		home = filepath.Join(sys.Home(), ".codex")
	}
	if !filepath.IsAbs(home) || filepath.Clean(p) != p {
		return
	}
	// Codex canonicalizes a set CODEX_HOME (0.172.0) and takes ~/.codex as HOME gives it.
	dirs := []string{filepath.Clean(home)}
	if r, err := filepath.EvalSymlinks(home); err == nil {
		dirs = append(dirs, r)
	}
	// <home>/attachments/<id>/approved-plan.md
	att := filepath.Dir(filepath.Dir(p))
	if filepath.Base(p) != "approved-plan.md" || filepath.Base(att) != "attachments" || !has(dirs, filepath.Dir(att)) {
		return
	}
	if n := sys.Size(p); n < 0 || n > 4<<20 {
		return
	}
	b, err := os.ReadFile(p)
	if err != nil {
		return
	}
	fp := wire.Sha256(string(b))
	h.eachPlan(func(sid, rid string) {
		rec, _ := sys.Head(h.run("pq."+sid+"."+rid), 65536)
		if sys.LineOf(rec, 2) == fp && sys.LineOf(rec, 3) == h.Cwd {
			h.planEnd(byForm, sid, rid, "terminal")
		}
	})
}

var (
	rePick0 = regexp.MustCompile("^[ \t]*Implement this plan\\?[ \t]*$")
	rePick1 = regexp.MustCompile("^[ \t]*(› )?1\\. Yes, implement this plan")
	rePick3 = regexp.MustCompile("^[ \t]*(› )?3\\. No, stay in Plan mode")
)

// planScreen tells whether a screen is the picker: the rules of
// if/ext-codex-plan-screen#marker. ok is false for one with nothing on it.
func planScreen(s string) (picker, ok bool) {
	step, last := 0, ""
	for _, l := range strings.Split(s, "\n") {
		l = strings.TrimSuffix(l, "\r")
		if strings.Trim(l, " \t") != "" {
			last = l
		}
		if step < 3 && [...]*regexp.Regexp{rePick0, rePick1, rePick3}[step].MatchString(l) {
			step++
		}
	}
	return step == 3 && strings.Trim(last, " \t") == "enter select · esc back", last != ""
}

// planWatch reads the hook's own pane every second (tmux) or 2 (herdr) and sends terminal
// after the picker was seen once and then missed twice in a row. It ends without a send
// when the question ended elsewhere, a newer watch of the session took over, the picker
// was not seen within 10 s, 3 reads in a row failed, or 1 hour passed
// (if/relay-resolved#limits). 1 per session, 8 per user.
func (h *Hook) planWatch(rid string) {
	t := h.tab()
	read, every := t.ScreenCmd()
	if read == nil {
		return
	}
	wait, limit := testSeconds("PW_EVERY", every.Seconds()), testSeconds("PW_READ", 5)
	first, life := testSeconds("PW_FIRST", 10), testSeconds("PW_LIFE", 3600)
	rec, mark, me := h.run("pq."+h.Sid+"."+rid), h.run("pw."+h.Sid), strconv.Itoa(os.Getpid())
	n := 0
	ms, _ := filepath.Glob(h.run("pw.*"))
	for _, m := range ms {
		if p, ok := sys.Uint(sys.Line(m, 1)); ok && m != mark && sys.Alive(int(p)) {
			n++
		}
	}
	if n >= 8 {
		h.log("plan-watch rid="+rid, "too many (not started)")
		return
	}
	if sys.Write(mark, me+"\n") != nil {
		return
	}
	mine := func() bool { return sys.Line(mark, 1) == me }
	defer func() {
		if mine() {
			_ = sys.Remove(mark)
		}
	}()
	say := func(what string) { h.log("plan-watch rid="+rid, what) }
	// No look at the pane where a look can take the user's whole tmux server down with it.
	if t.Mux == "tmux" {
		if nvr := tabid.TmuxCaptureRisk(); nvr != "" {
			say("skipped: " + nvr + " can abort its server on capture-pane (simpleterm-hook doctor)")
			return
		}
	}
	say("start mux=" + t.Mux)
	began, seen, miss, fail := time.Now(), false, 0, 0
	for {
		time.Sleep(wait)
		if !sys.IsFile(rec) {
			return
		}
		if !mine() {
			say("replaced")
			return
		}
		if time.Since(began) >= life {
			say("limit")
			return
		}
		s, err := sys.Output(limit, read[0], read[1:]...)
		picker, ok := planScreen(s)
		switch {
		case err != nil || !ok:
			if fail++; fail >= 3 {
				say("read failed")
				return
			}
		case picker:
			seen, miss, fail = true, 0, 0
		default:
			fail = 0
			if miss++; seen && miss >= 2 {
				// The links as they are now: a tunnel made while the picker was open gets the
				// end too.
				h.refreshLinks()
				if h.planEnd(byScreen, h.Sid, rid, "terminal") {
					say("closed")
				}
				return
			}
		}
		if !seen && time.Since(began) >= first {
			say("not seen")
			return
		}
	}
}

// codexPlan is the plan of this turn from the rollout (item_completed with item.type
// Plan, measured on 0.165.0), JSON-escaped.
func (h *Hook) codexPlan(rollout string) string {
	if rollout == "" || !wire.IsID(h.Tid) {
		return ""
	}
	s, _, _ := sys.Tail(rollout, recordMax)
	plan := ""
	sys.Lines(s, func(l string) {
		if !strings.Contains(l, "\"type\":\"item_completed\"") || !strings.Contains(l, "\"turn_id\":\""+h.Tid+"\"") {
			return
		}
		if k := strings.Index(l, "\"item\":{\"type\":\"Plan\""); k >= 0 {
			if t := jsonx.Str(l[k:], "text"); t != "" {
				plan = t
			}
		}
	})
	return plan
}
