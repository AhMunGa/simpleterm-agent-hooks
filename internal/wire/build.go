package wire

import (
	"strconv"
	"strings"

	"github.com/AhMunGa/simpleterm-agent-hooks/internal/jsonx"
)

// Plaintext sizes (SimpleTerm if/event-v2-limits).
const (
	TunnelMax = 32768
	RelayMax  = 2048
)

// Event is one event as a link's plaintext is made from it. Host, Cwd, Title
// and Msg are JSON-escaped and whole: Build cuts them and records the cut.
type Event struct {
	Rid, Ev, App, Nonce  string
	Host, Cwd            string
	Title, Msg           string
	HasTitle, HasMsg     bool
	UsageV1, UsageV2     string // raw members of a usage event: after cwd, before ts
	XFlags               string // raw members after msg
	TS                   string
	Spec                 *Spec
	Tunnel, Fmt2, Decide bool   // the link, and whether the event carries a nonce
	WaitOv               string // another req.wait for this link
	// Replay: a request sent again, under its rid, to a connection that opened while it
	// waits ("replay":true after the other v2 fields, before cut; AhMunGa/simple-term#1410).
	Replay bool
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
}

// Field limits (SimpleTerm if/event-v2-limits#field-limits) in bytes, for a
// tunnel and for a relay: 0 no limit, -1 not sent.
type lim struct{ tunnel, relay int }

var strLim = map[string]lim{
	"dir": {1024, -1}, "cfg": {0, -1}, "cfg.path": {1024, -1}, "avs": {0, -1}, "tid": {0, -1}, "pm": {0, -1},
	"tms": {0, -1}, "req.nid": {0, -1}, "msock": {256, -1}, "tab": {0, -1}, "bg": {0, -1},
	"req.tool": {128, 128}, "req.ask.cmd": {8192, 400}, "req.ask.desc": {1024, 200},
	"req.ask.path": {1024, 256}, "req.ask.file": {1024, 256}, "req.ask.files.#": {1024, 256},
	"req.ask.change": {0, -1}, "req.ask.change.old": {12288, -1}, "req.ask.change.new": {12288, -1},
	"req.ask.change.content": {24576, -1}, "req.ask.change.text": {24576, -1},
	"req.ask.url": {2048, 400}, "req.ask.prompt": {1024, -1},
	"req.ask.server": {128, 128}, "req.ask.tool": {128, 128}, "req.ask.args": {4096, -1},
	"req.ask.msg": {1024, 200}, "req.ask.schema": {8192, -1}, "req.ask.text": {1024, 200},
	"req.ask.qs.#.q": {400, 160}, "req.ask.qs.#.h": {64, 32},
	"req.ask.qs.#.opts.#.l": {200, 64}, "req.ask.qs.#.opts.#.d": {600, -1},
	"req.scopes.#.label": {200, 80}, "sub.type": {64, 64}, "sub.name": {64, 64},
	"turn.last": {4000, -1}, "turn.bg.#.name": {64, 32}, "turn.bg.#.desc": {200, 80},
	"turn.bg.#.cmd": {200, 80}, "turn.crons": {0, -1}, "turn.crons.#.sched": {64, -1},
	"turn.crons.#.prompt": {200, -1}, "turn.tz": {64, -1}, "turn.tzoff": {0, -1},
}

// A plan is long; any other text short.
var planLim = lim{24576, 600}

var cntLim = map[string]lim{
	"req.ask.files": {32, 4}, "req.ask.qs": {8, 4}, "req.ask.qs.#.opts": {16, 8},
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
	s.WriteString(e.UsageV2 + ",\"ts\":" + e.TS + "}")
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
func (b *builder) onlyCan(ds ...string) {
	b.cans(func(v string) bool {
		for _, d := range ds {
			if v == d {
				return true
			}
		}
		return false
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
	} else if !e.Fmt2 {
		if win == "plan" {
			b.onlyCan("plan_approve", "deny")
			b.drop("req.modes")
		} else {
			b.onlyCan("allow", "deny")
		}
		b.drop("req.scopes")
		if n := b.node("req.others"); n != nil && n.live() > 0 {
			b.onlyCan("allow")
		}
		b.drop("req.affects", "req.others")
	}
	// Step 0: the field limits, in the order the fields are written.
	b.host = b.v1("host", e.Host, 64, 256)
	b.cwd = b.v1("cwd", e.Cwd, 64, 256)
	if e.HasTitle {
		b.title = b.v1("title", e.Title, 64, 256)
	}
	if e.HasMsg {
		b.msg = b.v1("msg", e.Msg, 200, 800)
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
			n.kill()
		} else if c > 0 && len(n.v) > c {
			b.rec(n.path, len(n.v))
			n.v = jsonx.Cut(n.v, 1<<30, c)
		}
	}
	orig := map[*node]int{}
	for _, n := range b.order {
		if n.t == 'a' {
			orig[n] = n.live()
		}
	}
	// Step 1: msess (an optional field), then the last item of the first array
	// that has one.
	p := b.plain()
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
