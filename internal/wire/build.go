package wire

import (
	"strconv"
	"strings"

	"github.com/AhMunGa/simpleterm-agent-hooks/internal/jsonx"
)

// Plaintext sizes (SimpleTerm if/event-v2-limits). The relay's is what its envelope of 3072 bytes
// holds (2207), but for a few.
const (
	TunnelMax = 32768
	RelayMax  = 2200
)

// Event is one event as a link's plaintext is made from it. Host, Cwd, Title
// and Msg are JSON-escaped and whole: Build cuts them and records the cut.
type Event struct {
	Rid, Ev, App, Nonce string
	Host, Cwd           string
	Title, Msg          string
	HasTitle, HasMsg    bool
	UsageV1, UsageV2    string // raw members of a usage event: after cwd, before ts
	XFlags              string // raw members after msg
	TS                  string
	Spec                *Spec
	Tunnel, Decide      bool   // the link, and whether the event carries a nonce
	WaitOv              string // another req.wait for this link
	// Replay: a request sent again, under its rid, to a connection that opened while it
	// waits ("replay":true after the other v2 fields, before cut; AhMunGa/simple-term#1410).
	Replay bool
	// Waited: on a replay, the seconds its hook has waited on it already ("waited" right after replay).
	Waited int64
	// WaitSec: on a copy with a nonce, the seconds from its ts until its hook stops waiting for a
	// decision ("wait_sec" after replay, before cut; never cut, so a decidable copy always tells
	// the app how long its buttons count).
	WaitSec int64
	// Bell: on a relay link, the name under which the answer to a request that waits is left there ("bell", after every
	// other field; if/relay-bell#document).
	Bell string
}

// Meta is what the request looked like on one link after the cuts; a decision
// from that link is judged against it.
type Meta struct {
	Req, Win   string
	Can, Aff   []string
	Scopes, Qs int
	Modes      []string
	Smap       []int
	HasRequest bool
}

type node struct {
	path, key, v string
	full         string // v before a limit cut it in its middle
	gen          string // the path with every index as #
	t            byte
	dead         bool
	kids         []*node
}

func (n *node) kill() {
	if n.dead {
		return
	}
	n.dead = true
	for _, k := range n.kids {
		k.kill()
	}
}
func (n *node) live() int {
	c := 0
	for _, k := range n.kids {
		if !k.dead {
			c++
		}
	}
	return c
}
func (n *node) last() *node {
	for k := len(n.kids) - 1; k >= 0; k-- {
		if !n.kids[k].dead {
			return n.kids[k]
		}
	}
	return nil
}
func (n *node) write(b *strings.Builder) {
	switch n.t {
	case 's':
		b.WriteByte('"')
		b.WriteString(n.v)
		b.WriteByte('"')
		return
	case 'r':
		b.WriteString(n.v)
		return
	}
	open, end := byte('{'), byte('}')
	if n.t == 'a' {
		open, end = '[', ']'
	}
	b.WriteByte(open)
	first := true
	for _, k := range n.kids {
		if k.dead {
			continue
		}
		if !first {
			b.WriteByte(',')
		}
		first = false
		if n.t == 'o' {
			b.WriteByte('"')
			b.WriteString(k.key)
			b.WriteString("\":")
		}
		k.write(b)
	}
	b.WriteByte(end)
}

type cutRec struct {
	path string
	n    int
	dead bool
}

type builder struct {
	e                     *Event
	root                  *node
	idx                   map[string]*node
	order                 []*node
	host, cwd, title, msg string
	seen                  map[string]bool
	cuts                  []cutRec
	live, plus            int
	msgLen                int  // msg's bytes before any cut (normalized and escaped)
	msgShrunk             bool // msg was cut to msgQsUnits before a question went
}

// msgQsUnits is how many units msg keeps before stage 1 drops a question
// (if/event-v2-limits#shrinking step 4): msg repeats the question in the v1 fields, and a
// question that goes takes its choice buttons with it (answer leaves can), so a long Korean
// question gives up its v1 copy first.
const msgQsUnits = 100

// shrinkMsg cuts msg to msgQsUnits units (4 bytes each at most, as its v1 limit), once, and
// records it; false when that changes nothing.
func (b *builder) shrinkMsg() bool {
	if !b.e.HasMsg || b.msgShrunk {
		return false
	}
	b.msgShrunk = true
	c := jsonx.Cut(b.msg, msgQsUnits, 4*msgQsUnits)
	if len(c) == len(b.msg) {
		return false
	}
	b.rec("msg", b.msgLen)
	b.msg = c
	return true
}

// approves tells the windows that approve one thing a tool is to do.
func approves(win string) bool {
	switch win {
	case "shell", "edit", "read", "web", "mcp", "other":
		return true
	}
	return false
}

// shown are the texts of what a tool approval approves, once or always: over a limit they are cut
// in the middle, with the number of characters left out there (jsonx.CutMiddle), so a part is
// never taken for the whole.
var shown = map[string]bool{
	"req.ask.cmd": true, "req.ask.url": true, "req.ask.text": true, "req.ask.path": true, "req.ask.files.#": true,
	"req.ask.args": true, "req.ask.change.old": true, "req.ask.change.new": true, "req.ask.change.content": true,
	"req.ask.change.text": true, "req.scopes.#.label": true,
}

// msgShort is how many units msg keeps where what is approved needs the room: it repeats its start.
const msgShort = 40

// askedKeep are the texts that take the room an event has left, and what each keeps while
// anything else would have to go for it: a long command costs no button, scope or other request.
var askedKeep = []struct {
	path string
	n    int
}{{"req.ask.cmd", 400}, {"req.ask.url", 400}, {"req.ask.text", 200}}

// asked is the text of askedKeep the approval of win has, nil for none, and what it keeps.
func (b *builder) asked(win string) (*node, int) {
	if approves(win) {
		for _, a := range askedKeep {
			if n := b.node(a.path); n != nil {
				return n, a.n
			}
		}
	}
	return nil, 0
}

// fit cuts the text n of what is approved to what p has room for in budget, but to no less than
// keep bytes.
func (b *builder) fit(n *node, p string, budget, keep int) string {
	const rec = 40 // the text's record in cut
	to := max(len(n.v)-(len(p)-budget)-rec, keep)
	if len(p) <= budget || to >= len(n.v) {
		return p
	}
	if n.full == "" {
		n.full = n.v
	}
	n.v, _ = jsonx.CutMiddle(n.full, 1<<30, to)
	b.rec(n.path, len(n.full))
	return b.plain()
}

// Field limits (SimpleTerm if/event-v2-limits#field-limits) in bytes, for a
// tunnel and for a relay: 0 no limit, -1 not sent.
type lim struct{ tunnel, relay int }

var strLim = map[string]lim{
	"dir": {1024, -1}, "cfg": {0, -1}, "cfg.path": {1024, -1}, "avs": {0, -1}, "tid": {0, -1}, "pm": {0, -1},
	"mdl": {0, -1}, "eff": {0, -1},
	"tms": {0, -1}, "req.nid": {0, -1}, "msock": {256, -1}, "tab": {0, -1}, "bg": {0, -1}, "role": {0, -1}, "bells": {0, -1},
	"req.tool": {128, 128}, "req.ask.cmd": {8192, 1500}, "req.ask.desc": {1024, 200},
	"req.ask.path": {1024, 256}, "req.ask.file": {1024, 256}, "req.ask.files.#": {1024, 256},
	"req.ask.change": {0, -1}, "req.ask.change.old": {12288, -1}, "req.ask.change.new": {12288, -1},
	"req.ask.change.content": {24576, -1}, "req.ask.change.text": {24576, -1},
	"req.ask.url": {2048, 1500}, "req.ask.prompt": {1024, -1},
	"req.ask.server": {128, 128}, "req.ask.tool": {128, 128}, "req.ask.args": {4096, -1},
	"req.ask.msg": {1024, 200}, "req.ask.hosts.#": {255, 255}, "req.ask.schema": {8192, -1}, "req.ask.text": {8192, 1500},
	// Bytes count a Hangul syllable or a CJK character three times: the relay's question
	// holds 120 of them (the 120 columns of a quick question, if/relay-push-buttons#choices),
	// an option 42.
	"req.ask.qs.#.q": {600, 360}, "req.ask.qs.#.h": {96, 64},
	"req.ask.qs.#.opts.#.l": {300, 128}, "req.ask.qs.#.opts.#.d": {600, -1},
	"req.scopes.#.label": {300, 128}, "sub.type": {64, 64}, "sub.name": {64, 64},
	"turn.last": {4000, -1}, "turn.bg.#.name": {64, 32}, "turn.bg.#.desc": {200, 80},
	"turn.bg.#.cmd": {200, 80}, "turn.crons": {0, -1}, "turn.crons.#.sched": {64, -1},
	"turn.crons.#.prompt": {200, -1}, "turn.tz": {64, -1}, "turn.tzoff": {0, -1},
}

// A plan is long; any other text short.
var planLim = lim{24576, 600}

var cntLim = map[string]lim{
	"req.ask.files": {32, 4}, "req.ask.hosts": {8, 4}, "req.ask.qs": {8, 4}, "req.ask.qs.#.opts": {16, 8},
	"req.scopes": {8, 4}, "req.others": {32, 8}, "turn.bg": {16, 3}, "turn.crons": {8, -1},
}

func (b *builder) pick(l lim) int {
	if b.e.Tunnel {
		return l.tunnel
	}
	return l.relay
}

func (b *builder) node(p string) *node {
	if n := b.idx[p]; n != nil && !n.dead {
		return n
	}
	return nil
}
func (b *builder) drop(ps ...string) {
	for _, p := range ps {
		if n := b.node(p); n != nil {
			n.kill()
		}
	}
}

// rec records a cut (if/event-v2-limits#shrinking step 6): 16 paths at most,
// then only their number.
func (b *builder) rec(path string, n int) {
	if b.seen[path] {
		return
	}
	b.seen[path] = true
	if b.plus > 0 || b.live >= 16 {
		b.plus++
		return
	}
	b.cuts = append(b.cuts, cutRec{path, n, false})
	b.live++
}
func (b *builder) unrec(path string) {
	for k := range b.cuts {
		if c := &b.cuts[k]; !c.dead && strings.HasPrefix(c.path, path+".") {
			c.dead = true
			b.live--
		}
	}
}

func (b *builder) plain() string {
	var s strings.Builder
	e := b.e
	s.WriteString("{\"v\":1,\"rid\":\"" + e.Rid + "\",\"ev\":\"" + e.Ev + "\",\"app\":\"" + e.App + "\",\"host\":\"" + b.host + "\",\"cwd\":\"" + b.cwd + "\"")
	if e.HasTitle {
		s.WriteString(",\"title\":\"" + b.title + "\"")
	}
	if e.HasMsg {
		s.WriteString(",\"msg\":\"" + b.msg + "\"")
	}
	s.WriteString(e.UsageV1 + e.XFlags)
	if e.Decide && e.Nonce != "" {
		s.WriteString(",\"nonce\":\"" + e.Nonce + "\"")
	}
	for _, k := range b.root.kids {
		if !k.dead {
			s.WriteString(",\"" + k.key + "\":")
			k.write(&s)
		}
	}
	if e.Replay {
		s.WriteString(",\"replay\":true")
		if e.Waited > 0 {
			s.WriteString(",\"waited\":" + strconv.FormatInt(e.Waited, 10))
		}
	}
	if e.Decide && e.Nonce != "" && e.WaitSec > 0 {
		s.WriteString(",\"wait_sec\":" + strconv.FormatInt(e.WaitSec, 10))
	}
	if b.live > 0 || b.plus > 0 {
		s.WriteString(",\"cut\":{")
		first := true
		for _, c := range b.cuts {
			if c.dead {
				continue
			}
			if !first {
				s.WriteByte(',')
			}
			first = false
			s.WriteString("\"" + c.path + "\":" + strconv.Itoa(c.n))
		}
		if b.plus > 0 {
			if !first {
				s.WriteByte(',')
			}
			s.WriteString("\"+\":" + strconv.Itoa(b.plus))
		}
		s.WriteByte('}')
	}
	s.WriteString(e.UsageV2 + ",\"ts\":" + e.TS)
	if e.Decide && e.Bell != "" {
		s.WriteString(",\"bell\":\"" + e.Bell + "\"")
	}
	s.WriteString("}")
	return s.String()
}

func (b *builder) cans(keep func(string) bool) {
	if n := b.node("req.can"); n != nil {
		for _, k := range n.kids {
			if !k.dead && !keep(k.v) {
				k.kill()
			}
		}
	}
}
func (b *builder) noCan(ds ...string) {
	b.cans(func(v string) bool {
		for _, d := range ds {
			if v == d {
				return false
			}
		}
		return true
	})
}

func (b *builder) v1(key, v string, maxU, maxB int) string {
	v = jsonx.Norm(v, false)
	c := jsonx.Cut(v, maxU, maxB)
	if len(c) < len(v) {
		b.rec(key, len(v))
	}
	return c
}

func (b *builder) tree(lines []jsonx.Line) {
	b.root = &node{t: 'o'}
	b.idx = make(map[string]*node, len(lines))
	for _, l := range lines {
		if b.idx[l.P] != nil {
			continue
		}
		par, key := b.root, l.P
		if k := strings.LastIndexByte(l.P, '.'); k >= 0 {
			par, key = b.idx[l.P[:k]], l.P[k+1:]
			if par == nil || (par.t != 'o' && par.t != 'a') {
				continue
			}
		}
		gk := key
		if jsonx.IsDigits(gk) {
			gk = "#"
		}
		n := &node{path: l.P, key: key, v: l.V, t: l.T, gen: gk}
		if par != b.root {
			n.gen = par.gen + "." + gk
		}
		b.idx[l.P] = n
		b.order = append(b.order, n)
		par.kids = append(par.kids, n)
	}
}

// Build makes the plaintext of e for one link: the link's variant of the request
// (SimpleTerm if/event-v2-request#can), the field limits, then the cuts of
// if/event-v2-limits#shrinking, always the same for the same event.
func Build(e *Event) (string, Meta) {
	b := &builder{e: e, seen: map[string]bool{}}
	b.tree(e.Spec.Lines)
	budget := RelayMax
	if e.Tunnel {
		budget = TunnelMax
	}
	win := ""
	if n := b.node("req.win"); n != nil {
		win = n.v
	}
	if n := b.node("req.wait"); n != nil && e.WaitOv != "" {
		n.v = e.WaitOv
	}
	if !e.Decide {
		b.drop("req.can", "req.scopes", "req.modes", "req.affects", "req.others")
	}
	// Step 0: the field limits, in the order the fields are written.
	b.host = b.v1("host", e.Host, 64, 256)
	b.cwd = b.v1("cwd", e.Cwd, 64, 256)
	if e.HasTitle {
		b.title = b.v1("title", e.Title, 64, 256)
	}
	if e.HasMsg {
		if v := jsonx.Norm(e.Msg, false); approves(win) {
			var cut bool
			if b.msg, cut = jsonx.CutMiddle(v, 200, 800); cut {
				b.rec("msg", len(v))
			}
			b.msgLen = len(v)
		} else {
			b.msg = b.v1("msg", e.Msg, 200, 800)
			b.msgLen = len(v)
		}
	}
	for _, n := range b.order {
		if n.dead {
			continue
		}
		sl, ok := strLim[n.gen]
		if n.gen == "req.ask.text" && win == "plan" {
			sl = planLim
		}
		c := b.pick(sl)
		if n.t == 'a' || n.t == 'o' {
			if ok && c < 0 {
				n.kill()
				continue
			}
			if cl, ok := cntLim[n.gen]; ok && n.t == 'a' {
				c := b.pick(cl)
				if c < 0 {
					n.kill()
					continue
				}
				cnt := 0
				for _, k := range n.kids {
					if k.dead {
						continue
					}
					if cnt++; cnt > c {
						k.kill()
					}
				}
				if cnt > c {
					b.rec(n.path, cnt)
					if n.gen == "req.ask.qs" {
						b.noCan("answer")
					}
				}
			}
			continue
		}
		if !ok {
			continue
		}
		if c < 0 {
			if !shown[n.gen] || !approves(win) || strings.Trim(n.v, "{ }") == "" {
				n.kill()
				continue
			}
			// The user approves it and this link does not carry it: how much there is stands for it.
			b.rec(n.path, len(n.v))
			gap, _ := jsonx.CutMiddle(n.v, 1<<30, 0)
			n.v = strings.TrimSpace(gap)
		} else if c > 0 && len(n.v) > c {
			b.rec(n.path, len(n.v))
			if shown[n.gen] && approves(win) {
				n.full = n.v
				n.v, _ = jsonx.CutMiddle(n.v, 1<<30, c)
				continue
			}
			n.v = jsonx.Cut(n.v, 1<<30, c)
			// A plan or a last message cut inside a code block: the block is closed, or the
			// rest of the text would read as code.
			if (n.gen == "req.ask.text" && win == "plan") || n.gen == "turn.last" {
				n.v = CloseFence(n.v, c)
			}
		}
	}
	orig := map[*node]int{}
	for _, n := range b.order {
		if n.t == 'a' {
			orig[n] = n.live()
		}
	}
	p := b.plain()
	asked, keep := b.asked(win)
	if asked != nil && len(p) > budget {
		if c := jsonx.Cut(b.msg, msgShort, 4*msgShort); b.e.HasMsg && len(c) < len(b.msg) {
			b.msg, b.msgShrunk = c+"…", true
			b.rec("msg", b.msgLen)
			p = b.plain()
		}
		p = b.fit(asked, p, budget, keep)
	}
	// Step 1: msess (an optional field), then the last item of the first array
	// that has one; before the first question goes, msg is cut to msgQsUnits units.
	for len(p) > budget {
		if n := b.node("msess"); n != nil {
			n.kill()
			b.rec("msess", len(n.v))
			p = b.plain()
			continue
		}
		done := false
		for _, name := range [...]string{"req.others", "turn.bg", "req.scopes", "req.ask.qs"} {
			n := b.node(name)
			if n == nil || n.live() == 0 {
				continue
			}
			if name == "req.ask.qs" && b.shrinkMsg() {
				done = true
				break
			}
			c := n.last()
			b.unrec(c.path)
			c.kill()
			b.rec(name, orig[n])
			if name == "req.ask.qs" {
				b.noCan("answer")
			}
			if n.live() == 0 {
				switch name {
				case "req.scopes":
					n.kill()
					b.noCan("allow_scope")
				case "req.others":
					n.kill()
					b.drop("req.affects")
				}
			}
			done = true
			break
		}
		if !done {
			break
		}
		p = b.plain()
	}
	if asked != nil {
		p = b.fit(asked, p, budget, 200)
	}
	// Step 2: whole objects.
	for _, name := range [...]string{"req.ask", "req.scopes", "req.modes", "turn", "sub", "req"} {
		if len(p) <= budget {
			break
		}
		n := b.node(name)
		if n == nil {
			continue
		}
		var s strings.Builder
		n.write(&s)
		b.unrec(name)
		n.kill()
		b.rec(name, s.Len())
		switch name {
		case "req.ask":
			b.noCan("answer", "allow_scope")
		case "req.scopes":
			b.noCan("allow_scope")
		}
		p = b.plain()
	}
	m := Meta{Smap: e.Spec.Smap}
	if b.node("req") != nil {
		m.HasRequest = true
		if n := b.node("req.id"); n != nil {
			m.Req = n.v
		}
		m.Win = win
		list := func(p string) (out []string) {
			if n := b.node(p); n != nil {
				for _, k := range n.kids {
					if !k.dead {
						out = append(out, k.v)
					}
				}
			}
			return out
		}
		m.Can, m.Aff, m.Modes = list("req.can"), list("req.affects"), list("req.modes")
		if n := b.node("req.scopes"); n != nil {
			m.Scopes = n.live()
		}
		if n := b.node("req.ask.qs"); n != nil {
			m.Qs = n.live()
		}
	}
	return p, m
}

// fence is a fenced code block of Markdown: its character (` or ~) and how many of it.
type fence struct {
	c byte
	n int
}

// fenceLine reads one line of escaped Markdown (CommonMark 0.31, fenced code blocks): at most
// 3 spaces, then 3 or more of ` or ~. rest is what follows the run.
func fenceLine(l string) (f fence, rest string) {
	k := 0
	for k < len(l) && k < 4 && l[k] == ' ' {
		k++
	}
	if k > 3 || k >= len(l) || (l[k] != '`' && l[k] != '~') {
		return fence{}, ""
	}
	c, n := l[k], 0
	for k+n < len(l) && l[k+n] == c {
		n++
	}
	if n < 3 {
		return fence{}, ""
	}
	return fence{c, n}, l[k+n:]
}

// escTab is the long escape of a tab.
var escTab = "\\" + "u0009"

// blank tells whether escaped text holds nothing but spaces and tabs.
func blank(s string) bool {
	return strings.Trim(strings.ReplaceAll(strings.ReplaceAll(s, "\\t", " "), escTab, " "), " ") == ""
}

// escLines splits escaped JSON string content at its line breaks (\n and its long escape),
// never inside another escape (\\n is a backslash and an n).
func escLines(s string) []string {
	var out []string
	from := 0
	for i := 0; i < len(s); {
		if s[i] != '\\' || i+1 >= len(s) {
			i++
			continue
		}
		switch {
		case s[i+1] == 'n':
			out = append(out, s[from:i])
			i += 2
			from = i
		case s[i+1] == 'u' && i+6 <= len(s) && strings.EqualFold(s[i+2:i+6], "000a"):
			out = append(out, s[from:i])
			i += 6
			from = i
		case s[i+1] == 'u':
			i += 6
		default:
			i += 2
		}
	}
	return append(out, s[min(from, len(s)):])
}

// openFence is the fenced code block left open at the end of escaped Markdown, n 0 for none.
// A block opens at a fence line (one of ` has no ` after its run) and closes at a line of
// the same character, at least as long, with only blanks after it.
func openFence(s string) fence {
	var open fence
	for _, l := range escLines(s) {
		f, rest := fenceLine(l)
		switch {
		case f.n == 0:
		case open.n == 0:
			if f.c != '`' || !strings.ContainsRune(rest, '`') {
				open = f
			}
		case f.c == open.c && f.n >= open.n && blank(rest):
			open = fence{}
		}
	}
	return open
}

// CloseFence closes a fenced code block that a cut left open in escaped Markdown v: a line
// break and a fence that matches the one that opened it, within limit bytes. Where that does
// not fit, v is cut shorter first (between characters and escapes, as jsonx.Cut), which may
// leave another block open, or none.
func CloseFence(v string, limit int) string {
	for {
		f := openFence(v)
		if f.n == 0 {
			return v
		}
		end := "\\n" + strings.Repeat(string(f.c), f.n)
		if len(v)+len(end) <= limit {
			return v + end
		}
		if len(end) > limit {
			return v
		}
		v = jsonx.Cut(v, 1<<30, limit-len(end))
	}
}
