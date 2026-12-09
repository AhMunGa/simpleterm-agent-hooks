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
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/AhMunGa/simpleterm-agent-hooks/internal/links"
	"github.com/AhMunGa/simpleterm-agent-hooks/internal/sys"
)

// Tunnel-first routing (if/ssh-tunnel-http#routing, #hold-check) and fast (if/relay-http#fast).

// hit is one request a fake link got.
type hit struct {
	method, path, query, auth, body string
	at                              time.Time
}

// fakeLink is a relay, or the app's end of a tunnel: what it answers is set per case.
type fakeLink struct {
	*httptest.Server
	mu     sync.Mutex
	hits   []hit
	answer string        // the ingest's 200 answer
	delay  time.Duration // before the ingest's answer
	hold   string        // /v1/hold-check: a JSON answer, an HTTP code ("404", "503") or "drop"
	decide string        // allow or deny on every request; "" pending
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
	answer, delay, hold, decide := f.answer, f.delay, f.hold, f.decide
	f.mu.Unlock()
	switch r.URL.Path {
	case "/v1/ingest":
		select {
		case <-time.After(delay):
		case <-r.Context().Done():
			return
		}
		_, _ = io.WriteString(w, answer)
	case "/v1/hold-check":
		switch hold {
		case "drop":
			panic(http.ErrAbortHandler)
		case "404", "503":
			n, _ := strconv.Atoi(hold)
			w.WriteHeader(n)
			_, _ = io.WriteString(w, "{\"ok\":false,\"error\":\"unknown\"}")
		case "":
			w.WriteHeader(404)
			_, _ = io.WriteString(w, "{\"ok\":false,\"error\":\"not-found\"}")
		default:
			_, _ = io.WriteString(w, hold)
		}
	case "/v1/decision":
		if decide == "" {
			select {
			case <-time.After(300 * time.Millisecond):
			case <-r.Context().Done():
			}
			_, _ = io.WriteString(w, "{\"ok\":true,\"status\":\"pending\"}")
			return
		}
		rid := r.URL.Query().Get("rid")
		key, _ := hex.DecodeString(strings.Repeat("ba", 32))
		m := hmac.New(sha256.New, key)
		m.Write([]byte("st1-dec." + rid + "." + decide + "." + testNonce))
		_, _ = io.WriteString(w, "{\"ok\":true,\"status\":\"decided\",\"decision\":\""+decide+"\",\"dmac\":\""+hex.EncodeToString(m.Sum(nil))+"\"}")
	default:
		w.WriteHeader(404)
	}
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

func fast(body string) bool { return strings.Contains(body, ",\"fast\":true,\"env\":") }

// The routing fields of a tunnel's answer: each only in its own form, hold_sec cut to 330.
func TestReadRoute(t *testing.T) {
	a, b := strings.Repeat("a1", 16), strings.Repeat("b2", 16)
	many := make([]string, 20)
	for k := range many {
		many[k] = "\"" + strings.Repeat("0", 30) + strconv.Itoa(10+k) + "\""
	}
	for _, c := range []struct {
		resp    string
		skipAll bool
		ids     string
		hold    int
		routed  bool
	}{
		{"{\"ok\":true,\"push\":\"sent\"}", false, "", 0, false},
		{"{\"ok\":true,\"push\":\"suppressed\",\"skip_all_relays\":true}", true, "", 0, true},
		{"{\"ok\":true,\"push\":\"sent\",\"skip_relay_links\":[\"" + a + "\",\"" + b + "\",\"" + a + "\"]}", false, a + "," + b, 0, true},
		{"{\"ok\":true,\"push\":\"sent\",\"hold_sec\":30}", false, "", 30, true},
		{"{\"ok\":true,\"push\":\"sent\",\"hold_sec\":1000}", false, "", 330, true},
		{"{\"ok\":true,\"push\":\"sent\",\"hold_sec\":99999999999999999999}", false, "", 330, true},
		{"{\"ok\":true,\"push\":\"sent\",\"skip_all_relays\":true,\"skip_relay_links\":[\"" + a + "\"],\"hold_sec\":5}", true, a, 5, true},
		// Not in their form: absent.
		{"{\"ok\":true,\"skip_all_relays\":\"true\",\"hold_sec\":\"5\"}", false, "", 0, false},
		{"{\"ok\":true,\"skip_all_relays\":false,\"hold_sec\":0}", false, "", 0, false},
		{"{\"ok\":true,\"hold_sec\":-3}", false, "", 0, false},
		{"{\"ok\":true,\"hold_sec\":2.5}", false, "", 0, false},
		{"{\"ok\":true,\"skip_relay_links\":[\"" + strings.ToUpper(a) + "\",\"abc\",1,[\"" + a + "\"],{\"x\":\"" + a + "\"}]}", false, "", 0, false},
		{"{\"ok\":true,\"skip_relay_links\":\"" + a + "\"}", false, "", 0, false},
		// The first of a key given twice.
		{"{\"ok\":true,\"hold_sec\":4,\"hold_sec\":9}", false, "", 4, true},
		// At most links.Max ids.
		{"{\"ok\":true,\"skip_relay_links\":[" + strings.Join(many, ",") + "]}", false, "16", 0, true},
	} {
		var x answer
		x.readRoute(c.resp)
		ids := strings.Join(x.skipIDs, ",")
		if c.ids == "16" {
			if len(x.skipIDs) == links.Max {
				ids = "16"
			}
		}
		if x.skipAll != c.skipAll || ids != c.ids || x.holdSec != c.hold || x.routed != c.routed {
			t.Errorf("%s: skipAll %v ids %q hold %d routed %v", c.resp, x.skipAll, ids, x.holdSec, x.routed)
		}
	}
}

// What the tunnels' answers come to: fast where tunnels were asked and none took the event, or
// every one that took it routes it, never without a tunnel to ask; the union of the skipped
// links; the shortest hold.
func TestRouteOf(t *testing.T) {
	a, b := strings.Repeat("a1", 16), strings.Repeat("b2", 16)
	t1, t2 := &links.Link{ID: strings.Repeat("11", 16)}, &links.Link{ID: strings.Repeat("22", 16)}
	ok := func(route string) answer {
		var x answer
		x.code = 200
		x.readRoute("{\"ok\":true,\"push\":\"sent\"" + route + "}")
		return x
	}
	if rt := routeOf(nil); rt.fast || rt.skipAll || rt.hold != 0 {
		t.Errorf("no tunnel to ask: %+v", rt)
	}
	if rt := routeOf([]told{{t1, answer{code: 0}}, {t2, answer{code: 404}}}); !rt.fast {
		t.Errorf("no tunnel took it: %+v", rt)
	}
	if rt := routeOf([]told{{t1, ok("")}}); rt.fast {
		t.Errorf("an app that does not route: %+v", rt)
	}
	rt := routeOf([]told{{t1, ok(",\"skip_relay_links\":[\"" + a + "\"],\"hold_sec\":30")}, {t2, ok(",\"skip_relay_links\":[\"" + b + "\"],\"hold_sec\":7")}})
	if !rt.fast || !rt.skip[a] || !rt.skip[b] || rt.hold != 7 || len(rt.holders) != 2 || strings.Join(rt.ids(), ",") != a+","+b {
		t.Errorf("two that route: %+v", rt)
	}
	rt = routeOf([]told{{t1, ok(",\"skip_relay_links\":[\"" + a + "\"]")}, {t2, ok("")}, {t2, answer{code: 0}}})
	if rt.fast || !rt.skip[a] || rt.hold != 0 {
		t.Errorf("one routes, one does not: %+v", rt)
	}
	if rt = routeOf([]told{{t1, ok(",\"skip_all_relays\":true")}, {t2, ok("")}}); !rt.skipAll {
		t.Errorf("one says skip all: %+v", rt)
	}
}

// fast goes in the body to a relay only, never with an end or a usage report, right before env.
func TestSealFast(t *testing.T) {
	askHome(t)
	h := New("claude", "")
	relay, tunnel := askLink(false, true), askLink(true, true)
	for _, c := range []struct {
		ev   string
		l    *links.Link
		fast bool
		want bool
	}{
		{"done", relay, true, true}, {"permission", relay, true, true}, {"done", relay, false, false},
		{"done", tunnel, true, false}, {"resolved", relay, true, false}, {"usage", relay, true, false},
	} {
		e := h.newEvent(c.ev, h.Rid)
		e.Fast = c.fast
		if c.ev == "permission" {
			e.Nonce = testNonce
		}
		b, _ := h.seal(c.l, e)
		var j map[string]any
		if err := json.Unmarshal([]byte(b), &j); err != nil {
			t.Fatalf("%s: %v", b, err)
		}
		if got := fast(b); got != c.want || (c.want && j["fast"] != true) {
			t.Errorf("%s tunnel %v fast %v: %s", c.ev, c.l.Tunnel, c.fast, b[:min(len(b), 120)])
		}
		if c.ev == "permission" && !strings.Contains(b, ",\"nh\":\"") {
			t.Errorf("no nh: %s", b[:120])
		}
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

// A fire-and-forget event: the tunnels first, then the relay links their answers leave.
func TestDeliverRoutes(t *testing.T) {
	type want struct {
		ra, rb         int  // ingests
		fastA, fastB   bool // with fast
		holdChecks     int
		refreshed      bool
		holdMs         string
		minGap         time.Duration
		skipLog, route string
	}
	cases := []struct {
		name   string
		tunnel string // the tunnel's ingest answer; "dead": none; "none": no tunnel link
		hold   string // its hold-check answer
		legacy bool   // a second tunnel that answers without routing
		w      want
	}{
		{name: "skip all", tunnel: "{\"ok\":true,\"push\":\"sent\",\"skip_all_relays\":true}", w: want{skipLog: "route ev=done skip-all"}},
		{name: "skip ra", tunnel: "{\"ok\":true,\"push\":\"sent\",\"skip_relay_links\":[\"RA\"]}", w: want{rb: 1, fastB: true, skipLog: "skip link="}},
		{name: "dead tunnel", tunnel: "dead", w: want{ra: 1, rb: 1, fastA: true, fastB: true}},
		{name: "no tunnel link", tunnel: "none", w: want{ra: 1, rb: 1}},
		{name: "legacy tunnel", tunnel: "{\"ok\":true,\"push\":\"sent\"}", w: want{ra: 1, rb: 1}},
		{name: "one routes, one legacy", tunnel: "{\"ok\":true,\"push\":\"sent\",\"skip_relay_links\":[\"RA\"]}", legacy: true, w: want{rb: 1}},
		{name: "hold seen", tunnel: "{\"ok\":true,\"push\":\"suppressed\",\"hold_sec\":1}", hold: "{\"ok\":true,\"seen\":true}",
			w: want{holdChecks: 1, holdMs: "30", route: "route=hold1"}},
		{name: "hold not seen", tunnel: "{\"ok\":true,\"push\":\"suppressed\",\"skip_relay_links\":[\"RA\"],\"hold_sec\":1}", hold: "{\"ok\":true,\"seen\":false}",
			w: want{rb: 1, fastB: true, holdChecks: 1, refreshed: true, minGap: time.Second}},
		{name: "hold-check 404", tunnel: "{\"ok\":true,\"push\":\"suppressed\",\"hold_sec\":2}", hold: "404",
			w: want{ra: 1, rb: 1, fastA: true, fastB: true, holdChecks: 1, refreshed: true, holdMs: "30"}},
		{name: "hold-check 503", tunnel: "{\"ok\":true,\"push\":\"suppressed\",\"hold_sec\":2}", hold: "503",
			w: want{ra: 1, rb: 1, fastA: true, fastB: true, holdChecks: 1, refreshed: true, holdMs: "30"}},
		// (Go asks again once when a connection it used before breaks.)
		{name: "hold-check fails", tunnel: "{\"ok\":true,\"push\":\"suppressed\",\"hold_sec\":2}", hold: "drop",
			w: want{ra: 1, rb: 1, fastA: true, fastB: true, holdChecks: -1, refreshed: true, holdMs: "30"}},
		{name: "hold-check not JSON", tunnel: "{\"ok\":true,\"push\":\"suppressed\",\"hold_sec\":2}", hold: "seen",
			w: want{ra: 1, rb: 1, fastA: true, fastB: true, holdChecks: 1, refreshed: true, holdMs: "30"}},
		{name: "hold, a legacy tunnel too", tunnel: "{\"ok\":true,\"push\":\"suppressed\",\"hold_sec\":2}", hold: "{\"ok\":true,\"seen\":false}", legacy: true,
			w: want{ra: 1, rb: 1, fastA: true, fastB: true, holdChecks: 1, refreshed: true, holdMs: "30"}},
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
			plain := t.TempDir()
			t.Setenv("SIMPLETERM_HOOK_TEST_PLAIN", plain)
			t.Setenv("SIMPLETERM_HOOK_TEST_HOLD_MS", c.w.holdMs)
			if t1 != nil {
				t1.set(func(f *fakeLink) { f.answer, f.hold = strings.ReplaceAll(c.tunnel, "RA", ids["ra"]), c.hold })
			}
			t0 := time.Now()
			h.deliver(&Job{Kind: "send", Ev: h.newEvent("done", h.Rid), Scope: "all"})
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
			if t1 != nil {
				hc := t1.got("/v1/hold-check")
				if len(hc) != c.w.holdChecks && (c.w.holdChecks >= 0 || len(hc) == 0) {
					t.Errorf("%d hold checks, want %d", len(hc), c.w.holdChecks)
				}
				for _, x := range hc {
					if x.method != "GET" || x.query != "rid="+h.Rid || x.auth != "Bearer "+ids["t1"]+"."+strings.Repeat("f8", 32) {
						t.Errorf("hold check %+v", x)
					}
				}
				if c.w.minGap > 0 && len(gb) > 0 {
					if d := gb[0].at.Sub(t1.got("/v1/ingest")[0].at); d < c.w.minGap {
						t.Errorf("the relay got it %v after the tunnel, before the hold ended", d)
					}
				}
			}
			if c.w.refreshed {
				// The tunnel got the run's time; the relays, sent after the hold, the time it was then.
				r := plainOf(t, plain, ids["rb"][:8], "done")
				ts, _ := r["ts"].(float64)
				if r == nil || int64(ts) == h.TS || int64(ts) < t0.Unix() || int64(ts) > time.Now().Unix()+1 {
					t.Errorf("the relay's ts %v (the run's %d)", r["ts"], h.TS)
				}
				if tp := plainOf(t, plain, ids["t1"][:8], "done"); tp == nil || int64(tp["ts"].(float64)) != h.TS {
					t.Errorf("the tunnel's ts %v", tp)
				}
			}
			log := readLog(t, h)
			if c.w.skipLog != "" && !strings.Contains(log, c.w.skipLog) {
				t.Errorf("log: %s", log)
			}
			if c.w.route != "" && !strings.Contains(log, c.w.route) {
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

// A copy sent after a hold carries the time it goes: ts and tms, nothing else changed.
func TestRetimed(t *testing.T) {
	askHome(t)
	h := New("claude", "")
	h.respec()
	e := h.newEvent("done", h.Rid)
	at := time.Unix(1796800000, 123e6)
	c := retimed(e, at)
	if c.TS != "1796800000" || c.Rid != e.Rid || e.TS == c.TS {
		t.Errorf("%+v", c)
	}
	var tms string
	for _, l := range c.Spec.Lines {
		if l.P == "tms" {
			tms = l.V
		}
	}
	if tms != "1796800000123" {
		t.Errorf("tms %q", tms)
	}
	for _, l := range e.Spec.Lines {
		if l.P == "tms" && l.V == tms {
			t.Error("the original changed")
		}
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
			case k.waiting:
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
	if !k["ra"].marked || !k["ra"].inflight || k["ra"].took {
		t.Errorf("the relay: %+v", k["ra"])
	}
	if !waitFor(func() bool { return len(ra.got("/v1/ingest")) == 1 }) || fast(ra.got("/v1/ingest")[0].body) {
		t.Errorf("the relay got %+v (an app that does not route: no fast)", ra.got("/v1/ingest"))
	}
	ends := endsTo(r.ends("applied", from, c.act))
	if len(ends) != 2 || ends[k["t1"].l.File] != "applied" || ends[k["ra"].l.File] != "other" {
		t.Errorf("ends %v", ends)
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
	t.Run("skip all", func(t *testing.T) {
		t1, ra := newFake(t), newFake(t)
		t1.decide, t1.answer = "allow", "{\"ok\":true,\"push\":\"sent\",\"skip_all_relays\":true}"
		r, k, cancel := routeRequest(t, "shared", map[string]*fakeLink{"t1": t1, "ra": ra})
		defer cancel()
		c, from, _, _ := sendAndWait(r)
		if c.act != "allow" || from != k["t1"] {
			t.Fatalf("%+v from %v", c, from)
		}
		if k["ra"].marked || k["ra"].inflight || k["ra"].took {
			t.Errorf("the relay: %+v", k["ra"])
		}
		ends := endsTo(r.ends("applied", from, c.act))
		time.Sleep(100 * time.Millisecond)
		if ra.n() != 0 || len(ends) != 1 {
			t.Errorf("relay hits %d, ends %v", ra.n(), ends)
		}
	})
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
		if ra.n() != 0 || k["ra"].marked || len(ends) != 2 || ends[k["rb"].l.File] != "applied" || ends[k["t1"].l.File] != "other" {
			t.Errorf("relay left out: %d; ends %v", ra.n(), ends)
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
		if g := ra.got("/v1/ingest"); len(g) != 1 || !fast(g[0].body) || !strings.Contains(g[0].body, ",\"nh\":\"") {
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
	t.Run("hold on a request", func(t *testing.T) {
		t1, ra := newFake(t), newFake(t)
		t1.answer, ra.decide = "{\"ok\":true,\"push\":\"suppressed\",\"hold_sec\":30}", "allow"
		r, k, cancel := routeRequest(t, "shared", map[string]*fakeLink{"t1": t1, "ra": ra})
		defer cancel()
		c, from, _, took := sendAndWait(r)
		if c.act != "allow" || from != k["ra"] || took > 10*time.Second {
			t.Fatalf("%+v from %v after %v", c, from, took)
		}
		if g := ra.got("/v1/ingest"); len(g) != 1 || fast(g[0].body) || len(t1.got("/v1/hold-check")) != 0 {
			t.Errorf("a request's relays go now, without fast: %+v", g)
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

// mode hidden: where a tunnel took it, the relays it leaves get an alert (no nonce), with
// fast where it routes; where none took it, the relay is decidable, with fast.
func TestHiddenRoutes(t *testing.T) {
	runJobsHere(t)
	t.Run("skip all", func(t *testing.T) {
		t1, ra := newFake(t), newFake(t)
		t1.answer = "{\"ok\":true,\"push\":\"sent\",\"skip_all_relays\":true}"
		r, k, cancel := routeRequest(t, "hidden", map[string]*fakeLink{"t1": t1, "ra": ra})
		defer cancel()
		r.sendAll()
		if ra.n() != 0 || k["ra"].marked || len(r.h.jobs) != 0 {
			t.Errorf("relay %+v, %+v", ra.got("/v1/ingest"), k["ra"])
		}
	})
	t.Run("skip one", func(t *testing.T) {
		t1, ra, rb := newFake(t), newFake(t), newFake(t)
		r, k, cancel := routeRequest(t, "hidden", map[string]*fakeLink{"t1": t1, "ra": ra, "rb": rb})
		defer cancel()
		t1.set(func(f *fakeLink) {
			f.answer = "{\"ok\":true,\"push\":\"sent\",\"skip_relay_links\":[\"" + k["ra"].l.ID + "\"]}"
		})
		r.sendAll()
		g := rb.got("/v1/ingest")
		if ra.n() != 0 || k["ra"].marked || !k["rb"].marked || len(g) != 1 || !fast(g[0].body) ||
			strings.Contains(g[0].body, "\"nh\"") || !strings.Contains(g[0].body, "\"ev\":\"question\"") {
			t.Errorf("relay a %+v; relay b %+v", ra.got("/v1/ingest"), g)
		}
		if ends := endsTo(r.ends("terminal", nil, "")); len(ends) != 2 || ends[k["ra"].l.File] != "" {
			t.Errorf("ends %v", ends)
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
		g := ra.got("/v1/ingest")
		if len(g) != 1 || !fast(g[0].body) || !strings.Contains(g[0].body, "\"nh\"") || !k["ra"].took {
			t.Errorf("relay %+v", g)
		}
	})
	t.Run("no tunnel link", func(t *testing.T) {
		ra := newFake(t)
		r, k, cancel := routeRequest(t, "hidden", map[string]*fakeLink{"ra": ra})
		defer cancel()
		r.sendAll()
		g := ra.got("/v1/ingest")
		if len(g) != 1 || fast(g[0].body) || !strings.Contains(g[0].body, "\"nh\"") || !k["ra"].took {
			t.Errorf("relay %+v", g)
		}
	})
	t.Run("relay mode", func(t *testing.T) {
		ra, rb := newFake(t), newFake(t)
		r, _, cancel := routeRequest(t, "relay", map[string]*fakeLink{"ra": ra}, "t1")
		defer cancel()
		r.sendAll()
		r2, _, cancel2 := routeRequest(t, "relay", map[string]*fakeLink{"rb": rb})
		defer cancel2()
		r2.sendAll()
		if g, g2 := ra.got("/v1/ingest"), rb.got("/v1/ingest"); len(g) != 1 || !fast(g[0].body) || len(g2) != 1 || fast(g2[0].body) {
			t.Errorf("after a probe of the tunnels: fast %+v; none to probe: none %+v", g, g2)
		}
	})
}
