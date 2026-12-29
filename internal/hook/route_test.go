package hook

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/AhMunGa/simpleterm-agent-hooks/internal/jsonx"
	"github.com/AhMunGa/simpleterm-agent-hooks/internal/links"
	"github.com/AhMunGa/simpleterm-agent-hooks/internal/relay"
	"github.com/AhMunGa/simpleterm-agent-hooks/internal/sys"
	"github.com/AhMunGa/simpleterm-agent-hooks/internal/wire"
)

// Tunnel-first routing (if/ssh-tunnel-http#routing) and fast (if/relay-http#fast).

// hit is one request a fake link got.
type hit struct {
	method, path, query, auth, body string
	at                              time.Time
}

// fakeLink is a relay (if/relay-http, if/relay-bell; one that has no sockets), or the app's end of a
// tunnel: what it answers is set per case.
type fakeLink struct {
	*httptest.Server
	mu     sync.Mutex
	hits   []hit
	answer string            // the ingest's 200 answer; its push is what a relay says of every link
	delay  time.Duration     // before the ingest's answer
	decide string            // allow or deny on every request; "" pending
	asked  map[string]string // of a relay: link to the rid it waits under
	early  bool              // of a relay: the answer is in the bell only when the time is over
	noSeat bool              // of a relay: /v1/seats fails
}

const testNonce = "ffeeddccbbaa99887766554433221100" // askHome's

func newFake(t *testing.T) *fakeLink {
	t.Helper()
	f := &fakeLink{answer: "{\"ok\":true,\"push\":\"sent\"}"}
	f.Server = httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(f.Close)
	return f
}

func (f *fakeLink) set(fn func(*fakeLink)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	fn(f)
}

func (f *fakeLink) serve(w http.ResponseWriter, r *http.Request) {
	b, _ := io.ReadAll(r.Body)
	f.mu.Lock()
	f.hits = append(f.hits, hit{r.Method, r.URL.Path, r.URL.RawQuery, r.Header.Get("Authorization"), string(b), time.Now()})
	answer, delay, decide, early := f.answer, f.delay, f.decide, f.early
	f.mu.Unlock()
	if r.Header.Get("Upgrade") != "" {
		w.WriteHeader(426)
		return
	}
	var call relayCall
	isRelay := json.Unmarshal(b, &call) == nil && len(call.Links) > 0
	switch r.URL.Path {
	case "/v1/ingest":
		select {
		case <-time.After(delay):
		case <-r.Context().Done():
			return
		}
		if isRelay {
			f.mu.Lock()
			defer f.mu.Unlock()
			links := map[string]string{}
			for _, l := range call.Links {
				links[l.ID] = jsonx.GetMap(answer, "push")["push"]
				if call.Wait > 0 {
					if f.asked == nil {
						f.asked = map[string]string{}
					}
					f.asked[l.ID] = call.Rid
				}
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "links": links})
			return
		}
		_, _ = io.WriteString(w, answer)
	case "/v1/bell":
		all := map[string]any{}
		for _, a := range f.answers(decide) {
			if !early {
				all[a["link"].(string)] = a
			}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "answers": all})
	case "/v1/end":
		if call.Why == "window" && call.Bell != "" {
			var unread []map[string]any
			for _, a := range f.answers(decide) {
				if !slices.Contains(call.Read, a["id"].(string)) {
					unread = append(unread, a)
				}
			}
			if len(unread) > 0 {
				_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "unread": unread})
				return
			}
		}
		_, _ = io.WriteString(w, "{\"ok\":true,\"links\":{}}")
	case "/v1/seats":
		var fails bool
		if f.set(func(f *fakeLink) { fails = f.noSeat }); fails {
			w.WriteHeader(500)
			return
		}
		took := map[string]string{}
		for _, l := range call.Links {
			took[l.ID] = "taken"
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "links": took})
	case "/v1/decision":
		if decide == "" {
			select {
			case <-time.After(300 * time.Millisecond):
			case <-r.Context().Done():
			}
			_, _ = io.WriteString(w, "{\"ok\":true,\"status\":\"pending\"}")
			return
		}
		_, _ = io.WriteString(w, "{\"ok\":true,\"status\":\"decided\",\"decision\":\""+decide+"\",\"dmac\":\""+signed(r.URL.Query().Get("rid"), decide)+"\"}")
	default:
		w.WriteHeader(404)
	}
}

// relayCall is the body of a call to a relay.
type relayCall struct {
	Rid, Ev, Bell, Why, By, ID string
	Wait                       int64
	Fast                       bool
	Read                       []string
	Drop                       *struct{ Bell, Link, ID string }
	Links                      []struct{ ID, Key, Rid string }
	Host, Seat                 string
	Seats                      []relay.Seat
}

// signed is the dmac of a device's decision on request rid.
func signed(rid, decide string) string {
	key, _ := hex.DecodeString(strings.Repeat("ba", 32))
	m := hmac.New(sha256.New, key)
	m.Write([]byte("st1-dec." + rid + "." + decide + "." + testNonce))
	return hex.EncodeToString(m.Sum(nil))
}

// answers are what the devices of a relay said to the requests they were asked, one each.
func (f *fakeLink) answers(decide string) (all []map[string]any) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for link, rid := range f.asked {
		if decide != "" {
			all = append(all, map[string]any{"link": link, "id": wire.Sha256(link + rid)[:32], "decision": decide, "dmac": signed(rid, decide), "at": 1})
		}
	}
	return all
}

// calls are the calls of a relay's path so far.
func (f *fakeLink) calls(path string) (all []relayCall) {
	for _, h := range f.got(path) {
		var c relayCall
		_ = json.Unmarshal([]byte(h.body), &c)
		all = append(all, c)
	}
	return all
}

// n is how many requests it got so far.
func (f *fakeLink) n() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.hits)
}

// got are the requests to a path so far.
func (f *fakeLink) got(path string) []hit {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []hit
	for _, h := range f.hits {
		if h.path == path {
			out = append(out, h)
		}
	}
	return out
}

// closedURL is a loopback address nobody listens on.
func closedURL(t *testing.T) string {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	u := "http://" + l.Addr().String()
	_ = l.Close()
	return u
}

func fast(body string) bool { return strings.Contains(body, ",\"fast\":true") }

// The routing field of a tunnel's answer: skip_relay_links only in its own form. No other field
// is read: an older app's skip_all_relays or hold_sec routes nothing.
func TestReadRoute(t *testing.T) {
	a, b := strings.Repeat("a1", 16), strings.Repeat("b2", 16)
	many := make([]string, 20)
	for k := range many {
		many[k] = "\"" + strings.Repeat("0", 30) + strconv.Itoa(10+k) + "\""
	}
	for _, c := range []struct {
		resp   string
		ids    string
		routed bool
	}{
		{"{\"ok\":true,\"push\":\"sent\"}", "", false},
		{"{\"ok\":true,\"push\":\"sent\",\"skip_relay_links\":[\"" + a + "\",\"" + b + "\",\"" + a + "\"]}", a + "," + b, true},
		// Fields no app answers now: not read.
		{"{\"ok\":true,\"push\":\"suppressed\",\"skip_all_relays\":true}", "", false},
		{"{\"ok\":true,\"push\":\"sent\",\"hold_sec\":30}", "", false},
		{"{\"ok\":true,\"push\":\"suppressed\",\"held\":true}", "", false},
		{"{\"ok\":true,\"push\":\"sent\",\"skip_all_relays\":true,\"skip_relay_links\":[\"" + a + "\"],\"hold_sec\":5}", a, true},
		// Not in its form: absent.
		{"{\"ok\":true,\"skip_relay_links\":[\"" + strings.ToUpper(a) + "\",\"abc\",1,[\"" + a + "\"],{\"x\":\"" + a + "\"}]}", "", false},
		{"{\"ok\":true,\"skip_relay_links\":\"" + a + "\"}", "", false},
		// The first of a key given twice.
		{"{\"ok\":true,\"skip_relay_links\":[\"" + a + "\"],\"skip_relay_links\":[\"" + b + "\"]}", a, true},
		// At most links.Max ids.
		{"{\"ok\":true,\"skip_relay_links\":[" + strings.Join(many, ",") + "]}", "16", true},
	} {
		var x answer
		x.readRoute(c.resp)
		ids := strings.Join(x.skipIDs, ",")
		if c.ids == "16" {
			if len(x.skipIDs) == links.Max {
				ids = "16"
			}
		}
		if ids != c.ids || x.routed != c.routed {
			t.Errorf("%s: ids %q routed %v", c.resp, ids, x.routed)
		}
	}
}

// What the tunnels' answers come to: fast where tunnels were asked and none took the event, or
// every one that took it routes it, never without a tunnel to ask; the union of the skipped
// links.
func TestRouteOf(t *testing.T) {
	a, b := strings.Repeat("a1", 16), strings.Repeat("b2", 16)
	ok := func(route string) answer {
		var x answer
		x.code = 200
		x.readRoute("{\"ok\":true,\"push\":\"sent\"" + route + "}")
		return x
	}
	if rt := routeOf(nil); rt.fast || len(rt.skip) != 0 || !rt.away {
		t.Errorf("no tunnel to ask: %+v", rt)
	}
	if rt := routeOf([]answer{{code: 0}, {code: 404}}); !rt.fast || rt.away {
		t.Errorf("no tunnel took it: %+v", rt)
	}
	if rt := routeOf([]answer{ok("")}); rt.fast {
		t.Errorf("an app that does not route: %+v", rt)
	}
	rt := routeOf([]answer{ok(",\"skip_relay_links\":[\"" + a + "\"]"), ok(",\"skip_relay_links\":[\"" + b + "\"]")})
	if !rt.fast || !rt.skip[a] || !rt.skip[b] || strings.Join(rt.ids(), ",") != a+","+b {
		t.Errorf("two that route: %+v", rt)
	}
	rt = routeOf([]answer{ok(",\"skip_relay_links\":[\"" + a + "\"]"), ok(""), {code: 0}})
	if rt.fast || !rt.skip[a] {
		t.Errorf("one routes, one does not: %+v", rt)
	}
	if rt = routeOf([]answer{ok(",\"skip_all_relays\":true,\"hold_sec\":30")}); rt.fast || len(rt.skip) != 0 {
		t.Errorf("an older app's fields: %+v", rt)
	}
}

// fast goes in the call to a relay whose device needs the push now, never to a tunnel; the links of one relay go in one
// call for each kind.
func TestSealFast(t *testing.T) {
	ra := newFake(t)
	h := costRun(t)
	a, b := costLink(t, h, idR, ra.URL, true, false), costLink(t, h, idR2, ra.URL, false, false)
	for _, c := range []struct {
		fast, noTunnel bool
		want           string
	}{
		{true, false, "fast a1 b2"}, {false, false, "a1 b2"}, {false, true, "b2, fast a1"},
	} {
		n := len(ra.got("/v1/ingest"))
		e := h.newEvent("done", h.Rid)
		e.Fast, e.NoTunnel = c.fast, c.noTunnel
		for id, x := range h.toRelays(t.Context(), e, []*links.Link{a, b}, asking{}, 0) {
			if x.push != "sent" {
				t.Errorf("%s: %+v", id, x)
			}
		}
		var got []string
		for _, x := range ra.calls("/v1/ingest")[n:] {
			s := ""
			if x.Fast {
				s = "fast "
			}
			var ids []string
			for _, l := range x.Links {
				ids = append(ids, l.ID[:2])
			}
			got = append(got, s+strings.Join(ids, " "))
		}
		if slices.Sort(got); strings.Join(got, ", ") != c.want {
			t.Errorf("%+v: %q", c, got)
		}
	}
	tun := askLink(true)
	e := h.newEvent("permission", h.Rid)
	e.Fast, e.Nonce = true, testNonce
	if s, _ := h.seal(tun, e); fast(s) || !strings.Contains(s, ",\"nh\":\"") {
		t.Errorf("a tunnel: %s", s)
	}
}

// deliverHome is a run with tunnel and relay link files to the fake links, by name (t*: a tunnel).
func deliverHome(t *testing.T, ls map[string]*fakeLink, dead ...string) (*Hook, map[string]string) {
	t.Helper()
	askHome(t)
	h := New("claude", "")
	if err := sys.MkPrivate(h.StDir, h.runDir(), h.linkDir()); err != nil {
		t.Fatal(err)
	}
	ids := map[string]string{}
	n := 0
	add := func(name, url string) {
		n++
		id := strings.Repeat(strconv.Itoa(n%10), 8) + strings.Repeat("0", 22) + hex.EncodeToString([]byte{byte(n)})
		ids[name] = id
		h.Links = append(h.Links, linkFile(t, h.linkDir(), id, url, strings.HasPrefix(name, "t")))
		if strings.HasPrefix(name, "t") {
			h.Ears = append(h.Ears, h.Links[len(h.Links)-1])
		}
	}
	for _, name := range []string{"t1", "t2", "ra", "rb"} {
		if f := ls[name]; f != nil {
			add(name, f.URL)
		}
	}
	for _, name := range dead {
		add(name, closedURL(t))
	}
	return h, ids
}

func plainOf(t *testing.T, dir, short, ev string) map[string]any {
	t.Helper()
	es, _ := os.ReadDir(dir)
	for _, e := range es {
		if strings.HasPrefix(e.Name(), short+"."+ev+".") {
			b, _ := os.ReadFile(filepath.Join(dir, e.Name()))
			var j map[string]any
			_ = json.Unmarshal(b, &j)
			return j
		}
	}
	return nil
}

// A fire-and-forget event: the tunnels first, then the relay links their answers leave, at once.
func TestDeliverRoutes(t *testing.T) {
	type want struct {
		ra, rb       int  // ingests
		fastA, fastB bool // with fast
		skipLog      string
	}
	cases := []struct {
		name   string
		tunnel string // the tunnel's ingest answer; "dead": none; "none": no tunnel link
		legacy bool   // a second tunnel that answers without routing
		w      want
	}{
		{name: "skip ra", tunnel: "{\"ok\":true,\"push\":\"sent\",\"skip_relay_links\":[\"RA\"]}", w: want{rb: 1, fastB: true, skipLog: "skip link="}},
		{name: "dead tunnel", tunnel: "dead", w: want{ra: 1, rb: 1, fastA: true, fastB: true}},
		{name: "no tunnel link", tunnel: "none", w: want{ra: 1, rb: 1}},
		{name: "legacy tunnel", tunnel: "{\"ok\":true,\"push\":\"sent\"}", w: want{ra: 1, rb: 1}},
		{name: "one routes, one legacy", tunnel: "{\"ok\":true,\"push\":\"sent\",\"skip_relay_links\":[\"RA\"]}", legacy: true, w: want{rb: 1}},
		// An older app's fields route nothing: every relay link gets it at once, the relay waits for seen.
		{name: "skip_all_relays and hold_sec are not read", tunnel: "{\"ok\":true,\"push\":\"suppressed\",\"skip_all_relays\":true,\"hold_sec\":30}",
			w: want{ra: 1, rb: 1}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			ra, rb := newFake(t), newFake(t)
			ls := map[string]*fakeLink{"ra": ra, "rb": rb}
			var dead []string
			var t1, t2 *fakeLink
			switch c.tunnel {
			case "dead":
				dead = append(dead, "t1")
			case "none":
			default:
				t1 = newFake(t)
				ls["t1"] = t1
			}
			if c.legacy {
				t2 = newFake(t)
				ls["t2"] = t2
			}
			h, ids := deliverHome(t, ls, dead...)
			if t1 != nil {
				t1.set(func(f *fakeLink) { f.answer = strings.ReplaceAll(c.tunnel, "RA", ids["ra"]) })
			}
			start := time.Now()
			h.deliver(&Job{Kind: "send", Ev: h.newEvent("done", h.Rid), Scope: "all"})
			if d := time.Since(start); d > 5*time.Second {
				t.Errorf("delivered after %v", d)
			}
			ga, gb := ra.got("/v1/ingest"), rb.got("/v1/ingest")
			if len(ga) != c.w.ra || len(gb) != c.w.rb {
				t.Fatalf("relay ingests %d %d, want %d %d", len(ga), len(gb), c.w.ra, c.w.rb)
			}
			for _, g := range [...]struct {
				hits []hit
				want bool
			}{{ga, c.w.fastA}, {gb, c.w.fastB}} {
				for _, x := range g.hits {
					if fast(x.body) != g.want {
						t.Errorf("fast %v, want %v: %s", fast(x.body), g.want, x.body[:min(len(x.body), 100)])
					}
					if !strings.Contains(x.body, "\"rid\":\""+h.Rid+"\"") {
						t.Errorf("another rid: %s", x.body[:60])
					}
				}
			}
			if t1 != nil && t1.n() != 1 {
				t.Errorf("the tunnel got %d requests, want its ingest alone: %+v", t1.n(), t1.hits)
			}
			if log := readLog(t, h); c.w.skipLog != "" && !strings.Contains(log, c.w.skipLog) {
				t.Errorf("log: %s", log)
			}
		})
	}
}

// A relay-only send of a request's alert takes the route its job carries: the links left out,
// and fast as the request's tunnels said.
func TestDeliverRelayJob(t *testing.T) {
	ra, rb := newFake(t), newFake(t)
	h, ids := deliverHome(t, map[string]*fakeLink{"ra": ra, "rb": rb})
	e := h.newEvent("question", h.Rid)
	e.WaitOv, e.Fast = "none", true
	h.deliver(&Job{Kind: "send", Ev: e, Scope: "relay", Skip: []string{ids["ra"]}})
	if n := len(ra.got("/v1/ingest")); n != 0 {
		t.Errorf("a link left out got %d", n)
	}
	if g := rb.got("/v1/ingest"); len(g) != 1 || !fast(g[0].body) {
		t.Errorf("the link left: %+v", g)
	}
	e.Fast = false
	h.deliver(&Job{Kind: "send", Ev: e, Scope: "relay"})
	if g := ra.got("/v1/ingest"); len(g) != 1 || fast(g[0].body) {
		t.Errorf("no route: %+v", g)
	}
}

// routeRequest is a request of simpleterm ask (mode shared unless given) to the fake links by name
// (t*: a tunnel), nothing sent yet.
func routeRequest(t *testing.T, mode string, ls map[string]*fakeLink, dead ...string) (*request, map[string]*reqLink, context.CancelFunc) {
	t.Helper()
	h, ids := deliverHome(t, ls, dead...)
	byName := map[string]*reqLink{}
	var rls []*reqLink
	for _, name := range []string{"t1", "t2", "ra", "rb"} {
		id, ok := ids[name]
		if !ok {
			continue
		}
		l, _ := links.Load(filepath.Join(h.linkDir(), id+".conf"), h.runDir())
		if l == nil {
			t.Fatalf("link %s", name)
		}
		k := &reqLink{l: l}
		byName[name] = k
		rls = append(rls, k)
	}
	r, cancel := askRequest(t, rls...)
	r.mode = mode
	r.h.Links = h.Links
	// Before the home folder goes: the sends and polls still under way end (they write the log).
	t.Cleanup(func() {
		cancel()
		for _, k := range r.links {
			switch {
			case k.inflight:
				select {
				case <-r.replays:
				case <-time.After(20 * time.Second):
				}
			case k.waiting && k.l.Tunnel:
				select {
				case <-r.got:
				case <-time.After(40 * time.Second):
				}
			}
		}
	})
	return r, byName, cancel
}

// sendAndWait is wait's own order: send, poll every link that took it, wait.
func sendAndWait(r *request) (choice, *reqLink, string, time.Duration) {
	t0 := time.Now()
	r.sendAll()
	for _, k := range r.links {
		r.poll(k)
	}
	c, from, out := r.loop()
	return c, from, out, time.Since(t0)
}

func endsTo(to []Addressed) map[string]string {
	m := map[string]string{}
	for _, a := range to {
		m[a.File] = a.Ev.Spec.S("res.out")
	}
	return m
}

// mode shared (and simpleterm ask): the tunnel's decision counts at once while a relay still
// holds its answer, and that relay hears the end.
func TestSharedRelayBeside(t *testing.T) {
	t1, ra := newFake(t), newFake(t)
	t1.decide = "allow"
	ra.delay = 3 * time.Second
	r, k, cancel := routeRequest(t, "shared", map[string]*fakeLink{"t1": t1, "ra": ra})
	defer cancel()
	c, from, out, took := sendAndWait(r)
	if c.act != "allow" || from != k["t1"] || out != "window" {
		t.Fatalf("%+v from %v, %s", c, from, out)
	}
	// Typically ~10 ms: the relay's 3 s are not waited for.
	if took > 1500*time.Millisecond {
		t.Errorf("the tunnel's decision after %v", took)
	}
	if k["ra"].ev == nil || !k["ra"].inflight || k["ra"].took {
		t.Errorf("the relay: %+v", k["ra"])
	}
	if !waitFor(func() bool { return len(ra.got("/v1/ingest")) == 1 }) || fast(ra.got("/v1/ingest")[0].body) {
		t.Errorf("the relay got %+v (an app that does not route: no fast)", ra.got("/v1/ingest"))
	}
	ends := endsTo(r.ends("applied", from, c.act))
	if len(ends) != 1 || ends[k["t1"].l.File] != "applied" {
		t.Errorf("ends %v", ends)
	}
	// Its answer is not there yet: it may show the request, and hears that another answer was used.
	if o, _ := readOwed(r.h.owedFile(r.h.Rid)); !r.relaysOver("applied", from) || len(o.To) != 1 || o.Bell == "" {
		t.Errorf("owed %+v", o)
	}
	if o, _ := readOwed(r.h.owedFile(r.h.Rid)); o.Why != "applied" || o.ID != "" || !o.To[0].May {
		t.Errorf("owed %+v", o)
	}
}

func waitFor(f func() bool) bool {
	for end := time.Now().Add(10 * time.Second); time.Now().Before(end); time.Sleep(20 * time.Millisecond) {
		if f() {
			return true
		}
	}
	return f()
}

// mode shared: the relays the tunnel's answer leaves out get nothing (no request, no poll, no
// end); the others get it with fast.
func TestSharedRoutes(t *testing.T) {
	t.Run("skip one", func(t *testing.T) {
		t1, ra, rb := newFake(t), newFake(t), newFake(t)
		t1.delay = 100 * time.Millisecond
		rb.decide = "deny"
		r, k, cancel := routeRequest(t, "shared", map[string]*fakeLink{"t1": t1, "ra": ra, "rb": rb})
		defer cancel()
		t1.set(func(f *fakeLink) {
			f.answer = "{\"ok\":true,\"push\":\"suppressed\",\"skip_relay_links\":[\"" + k["ra"].l.ID + "\"]}"
		})
		c, from, _, _ := sendAndWait(r)
		if c.act != "deny" || from != k["rb"] {
			t.Fatalf("%+v from %v", c, from)
		}
		if g := rb.got("/v1/ingest"); len(g) != 1 || !fast(g[0].body) {
			t.Errorf("the relay left: %+v", g)
		}
		ends := endsTo(r.ends("applied", from, c.act))
		if ra.n() != 0 || k["ra"].ev != nil || len(ends) != 1 || ends[k["t1"].l.File] != "other" {
			t.Errorf("relay left out: %d; ends %v", ra.n(), ends)
		}
		r.relaysOver("applied", from)
		if o, _ := readOwed(r.h.owedFile(r.h.Rid)); o.By != k["rb"].l.ID || len(o.ID) != 32 || len(o.To) != 1 || o.To[0].ID != k["rb"].l.ID {
			t.Errorf("owed %+v", o)
		}
	})
	t.Run("dead tunnel", func(t *testing.T) {
		ra := newFake(t)
		ra.decide = "allow"
		r, k, cancel := routeRequest(t, "shared", map[string]*fakeLink{"ra": ra}, "t1")
		defer cancel()
		c, from, _, _ := sendAndWait(r)
		if c.act != "allow" || from != k["ra"] {
			t.Fatalf("%+v from %v", c, from)
		}
		if g := ra.calls("/v1/ingest"); len(g) != 1 || !g[0].Fast || g[0].Wait < 20 {
			t.Errorf("no tunnel took it: the relay gets it decidable, with fast: %+v", g)
		}
	})
	t.Run("no tunnel link", func(t *testing.T) {
		ra := newFake(t)
		ra.decide = "allow"
		r, k, cancel := routeRequest(t, "shared", map[string]*fakeLink{"ra": ra})
		defer cancel()
		c, from, _, _ := sendAndWait(r)
		if c.act != "allow" || from != k["ra"] {
			t.Fatalf("%+v from %v", c, from)
		}
		if g := ra.got("/v1/ingest"); len(g) != 1 || fast(g[0].body) {
			t.Errorf("no tunnel was asked: no fast: %+v", g)
		}
	})
	t.Run("an older app's skip_all_relays and hold_sec", func(t *testing.T) {
		t1, ra := newFake(t), newFake(t)
		t1.answer, ra.decide = "{\"ok\":true,\"push\":\"suppressed\",\"skip_all_relays\":true,\"hold_sec\":30}", "allow"
		r, k, cancel := routeRequest(t, "shared", map[string]*fakeLink{"t1": t1, "ra": ra})
		defer cancel()
		c, from, _, took := sendAndWait(r)
		if c.act != "allow" || from != k["ra"] || took > 10*time.Second {
			t.Fatalf("%+v from %v after %v", c, from, took)
		}
		if g := ra.got("/v1/ingest"); len(g) != 1 || fast(g[0].body) || t1.n() != 1 {
			t.Errorf("the relay gets it at once, without fast; the tunnel nothing more: %+v, tunnel %d", g, t1.n())
		}
	})
	t.Run("nobody takes it", func(t *testing.T) {
		ra := newFake(t)
		ra.answer = "{\"ok\":true,\"push\":\"no-device\"}"
		r, k, cancel := routeRequest(t, "shared", map[string]*fakeLink{"ra": ra}, "t1")
		defer cancel()
		c, from, out, took := sendAndWait(r)
		if c.act != "" || from != nil || out != "window" || took > 10*time.Second || k["ra"].inflight || !k["ra"].took {
			t.Errorf("%+v from %v, %s after %v; %+v", c, from, out, took, k["ra"])
		}
	})
}

// runJobsHere has a test run the background child's jobs in its own process.
func runJobsHere(t *testing.T) {
	t.Helper()
	old := spawnFed
	spawnFed = func(_ string, _ *os.File, args ...string) error {
		if len(args) == 2 && args[0] == "__bg" {
			RunJobs(args[1])
		}
		return nil
	}
	t.Cleanup(func() { spawnFed = old })
}

// A wait that ends by itself takes the sends still under way with it. A relay link that did not say
// by then that it has the request gets it once more in the background, under the same rid and with
// nothing to decide; no other does.
func TestWaitEndsUnheard(t *testing.T) {
	ra, rb := newFake(t), newFake(t)
	r, k, cancel := routeRequest(t, "shared", map[string]*fakeLink{"ra": ra, "rb": rb})
	defer cancel()
	const rid = "0123456789abcdef"
	on := func(name string, set func(*reqLink)) {
		k[name].ev, k[name].rid = &Event{}, rid
		set(k[name])
	}
	// As after askRelays, the deadline past: ra's send had not left, rb's was answered.
	on("ra", func(k *reqLink) { k.inflight = true })
	on("rb", func(k *reqLink) { k.took, k.ans = true, answer{code: 200, push: "sent"} })
	r.alertUnheard()
	k["ra"].inflight = false // (No send of the test's is under way.)
	if len(r.h.jobs) != 1 {
		t.Fatalf("jobs %+v", r.h.jobs)
	}
	r.h.jobs[0].do()
	g := ra.got("/v1/ingest")
	if len(g) != 1 {
		t.Fatalf("unheard: %d sends", len(g))
	}
	if b := ra.calls("/v1/ingest")[0]; b.Rid != rid || b.Ev != "question" || b.Wait != 0 {
		t.Errorf("unheard: %s", g[0].body)
	}
	if g := rb.got("/v1/ingest"); len(g) != 0 {
		t.Errorf("answered: %+v", g)
	}
	// A refusal is an answer; a link the levels keep it from was never one of the request's.
	for name, c := range map[string]struct {
		set  func(*reqLink)
		want int
	}{
		"no answer":  {func(k *reqLink) { k.took, k.ans = true, answer{push: "http000"} }, 1},
		"a 503":      {func(k *reqLink) { k.took, k.ans = true, answer{code: 503, push: "http503"} }, 1},
		"refused":    {func(k *reqLink) { k.took, k.ans = true, answer{code: 410, push: "http410"} }, 0},
		"at its cap": {func(k *reqLink) { k.took, k.ans = true, answer{code: 200, push: "limited"} }, 1},
		"held":       {func(k *reqLink) { k.ev = nil }, 0},
	} {
		r.h.jobs = nil
		*k["ra"] = reqLink{l: k["ra"].l}
		on("ra", c.set)
		if r.alertUnheard(); len(r.h.jobs) != c.want {
			t.Errorf("%s: %d jobs, want %d", name, len(r.h.jobs), c.want)
		}
	}
	r.h.jobs = nil
}

// mode hidden: where a tunnel took it, the relays it leaves get an alert (no nonce), with
// fast where it routes; where none took it, the relay is decidable, with fast.
func TestHiddenRoutes(t *testing.T) {
	runJobsHere(t)
	t.Run("skip one", func(t *testing.T) {
		t1, ra, rb := newFake(t), newFake(t), newFake(t)
		r, k, cancel := routeRequest(t, "hidden", map[string]*fakeLink{"t1": t1, "ra": ra, "rb": rb})
		defer cancel()
		t1.set(func(f *fakeLink) {
			f.answer = "{\"ok\":true,\"push\":\"sent\",\"skip_relay_links\":[\"" + k["ra"].l.ID + "\"]}"
		})
		r.sendAll()
		g := rb.calls("/v1/ingest")
		if ra.n() != 0 || k["ra"].ev != nil || len(g) != 1 || !g[0].Fast || g[0].Wait != 0 || g[0].Ev != "question" {
			t.Errorf("relay a %+v; relay b %+v", ra.got("/v1/ingest"), g)
		}
		if ends := endsTo(r.ends("terminal", nil, "")); len(ends) != 1 || ends[k["ra"].l.File] != "" {
			t.Errorf("ends %v", ends)
		}
		// The relay that has the alert hears the end, the other nothing.
		if !r.relaysOver("terminal", nil) {
			t.Error("no end is owed")
		}
		r.h.carry()
		if e := rb.calls("/v1/end"); ra.n() != 0 || len(e) != 1 || e[0].Why != "terminal" || e[0].Rid != g[0].Rid || e[0].Bell != "" {
			t.Errorf("ends at the relay %+v", e)
		}
	})
	t.Run("legacy tunnel", func(t *testing.T) {
		t1, ra := newFake(t), newFake(t)
		r, _, cancel := routeRequest(t, "hidden", map[string]*fakeLink{"t1": t1, "ra": ra})
		defer cancel()
		r.sendAll()
		if g := ra.got("/v1/ingest"); len(g) != 1 || fast(g[0].body) {
			t.Errorf("relay %+v", g)
		}
	})
	t.Run("dead tunnel", func(t *testing.T) {
		ra := newFake(t)
		r, k, cancel := routeRequest(t, "hidden", map[string]*fakeLink{"ra": ra}, "t1")
		defer cancel()
		r.sendAll()
		r.replayDone(<-r.replays)
		if g := ra.calls("/v1/ingest"); len(g) != 1 || !g[0].Fast || g[0].Wait == 0 || !k["ra"].waiting {
			t.Errorf("relay %+v", g)
		}
	})
	t.Run("no tunnel link", func(t *testing.T) {
		ra := newFake(t)
		r, k, cancel := routeRequest(t, "hidden", map[string]*fakeLink{"ra": ra})
		defer cancel()
		r.sendAll()
		r.replayDone(<-r.replays)
		if g := ra.calls("/v1/ingest"); len(g) != 1 || g[0].Fast || g[0].Wait == 0 || !k["ra"].waiting {
			t.Errorf("relay %+v", g)
		}
	})
	t.Run("relay mode", func(t *testing.T) {
		ra, rb := newFake(t), newFake(t)
		r, _, cancel := routeRequest(t, "relay", map[string]*fakeLink{"ra": ra}, "t1")
		defer cancel()
		r.sendAll()
		r.replayDone(<-r.replays)
		cancel()
		r2, _, cancel2 := routeRequest(t, "relay", map[string]*fakeLink{"rb": rb})
		defer cancel2()
		r2.sendAll()
		r2.replayDone(<-r2.replays)
		if g, g2 := ra.got("/v1/ingest"), rb.got("/v1/ingest"); len(g) != 1 || !fast(g[0].body) || len(g2) != 1 || fast(g2[0].body) {
			t.Errorf("after a probe of the tunnels: fast %+v; none to probe: none %+v", g, g2)
		}
	})
}
