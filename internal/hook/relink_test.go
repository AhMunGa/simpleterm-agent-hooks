package hook

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/AhMunGa/simpleterm-agent-hooks/internal/links"
	"github.com/AhMunGa/simpleterm-agent-hooks/internal/sys"
)

// linkFile writes a link file (if/link-files): a tunnel or a relay link to url.
func linkFile(t *testing.T, dir, id, url string, tunnel bool) string {
	t.Helper()
	s := "v=1\nrelay=" + url + "\nlink=" + id + "\nsecret=" + strings.Repeat("f8", 32) + "\nenc=" + strings.Repeat("a9", 32) +
		"\nmac=" + strings.Repeat("ba", 32) + "\nlabel=dev-box\n"
	if tunnel {
		s += "kind=tunnel\n"
	}
	f := filepath.Join(dir, id+".conf")
	if err := os.WriteFile(f, []byte(s), 0o600); err != nil {
		t.Fatal(err)
	}
	return f
}

func found(w *relinker) (ids []string) {
	for {
		select {
		case l := <-w.found:
			ids = append(ids, l.ID)
		default:
			return ids
		}
	}
}

// What the look hands on: tunnels new to the request, once each; not its own links, a relay,
// a file from before the hook, a revoked link, another name. A file that cannot be read yet is
// looked at again when it changes.
func TestRelinkerLook(t *testing.T) {
	dir, run := t.TempDir(), t.TempDir()
	start := time.Now()
	mine, tun, relay, old, revoked, partial := strings.Repeat("11", 16), "22222222"+strings.Repeat("3", 24), strings.Repeat("44", 16),
		strings.Repeat("55", 16), strings.Repeat("66", 16), strings.Repeat("77", 16)
	linkFile(t, dir, mine, "http://127.0.0.1:1", true)
	linkFile(t, dir, tun, "http://127.0.0.1:2", true)
	linkFile(t, dir, relay, "https://relay.example", false)
	of := linkFile(t, dir, old, "http://127.0.0.1:3", true)
	if err := os.Chtimes(of, start.Add(-time.Hour), start.Add(-time.Hour)); err != nil {
		t.Fatal(err)
	}
	linkFile(t, dir, revoked, "http://127.0.0.1:4", true)
	_ = os.WriteFile(links.Revoked(run, revoked), nil, 0o600)
	pf := filepath.Join(dir, partial+".conf")
	_ = os.WriteFile(pf, []byte("v=1\nrelay=http://127.0.0.1:5\n"), 0o600)
	_ = os.WriteFile(filepath.Join(dir, "notes.conf"), []byte("x"), 0o600)
	_ = os.WriteFile(filepath.Join(dir, ".tmp"+tun+".conf"), []byte("x"), 0o600)
	w := newRelinker(dir, run, start.Add(-2*time.Second), []string{mine})
	ctx := context.Background()
	w.look(ctx, true)
	if got := found(w); len(got) != 1 || got[0] != tun {
		t.Fatalf("first look: %v, want %s", got, tun)
	}
	// Touched or written again: not a second time.
	linkFile(t, dir, tun, "http://127.0.0.1:9", true)
	w.look(ctx, false)
	if got := found(w); len(got) != 0 {
		t.Errorf("the same id again: %v", got)
	}
	if w.changed() {
		t.Error("a file that could not be read changed without a write")
	}
	// The partial file is written out: the next tick looks, and hands it on.
	time.Sleep(20 * time.Millisecond) // a time stamp the file system tells apart
	linkFile(t, dir, partial, "http://127.0.0.1:5", true)
	_ = os.Chtimes(pf, time.Now().Add(time.Second), time.Now().Add(time.Second))
	if !w.changed() {
		t.Error("the file written out is not seen as changed")
	}
	w.look(ctx, false)
	if got := found(w); len(got) != 1 || got[0] != partial {
		t.Errorf("written out: %v, want %s", got, partial)
	}
	// After the first look a file that appears is new whatever its time (a clock behind).
	skew := strings.Repeat("88", 16)
	sf := linkFile(t, dir, skew, "http://127.0.0.1:6", true)
	_ = os.Chtimes(sf, start.Add(-time.Hour), start.Add(-time.Hour))
	w.look(ctx, false)
	if got := found(w); len(got) != 1 || got[0] != skew {
		t.Errorf("a new file with an old time: %v, want %s", got, skew)
	}
	// The file from before the hook stays out.
	_ = os.Chtimes(of, time.Now(), time.Now())
	w.look(ctx, false)
	if got := found(w); len(got) != 0 {
		t.Errorf("the file from before: %v", got)
	}
}

// A tunnel that does not take connections yet when its file appears is tried twice more, a
// second apart.
func TestReplayRetry(t *testing.T) {
	askHome(t)
	t.Setenv("SIMPLETERM_HOOK_TEST_NONCE", "")
	plain := t.TempDir()
	t.Setenv("SIMPLETERM_HOOK_TEST_PLAIN", plain)
	l := askLink(true)
	l.ID, l.File = strings.Repeat("9a", 16), "t9a"
	l.URL = "http://127.0.0.1:1" // nobody listens there
	r, cancel := askRequest(t)
	defer cancel()
	r.replays = make(chan replayed, links.Max)
	r.replay(l)
	d := <-r.replays
	if d.a.code != 0 {
		t.Fatalf("a closed port answered %d", d.a.code)
	}
	// It tried three times.
	if n := strings.Count(readLog(t, r.h), "ingest ev=permission link="+l.Short()); n != 3 {
		t.Errorf("%d tries, want 3", n)
	}
	r.replayDone(d)
	if r.links[0].waiting || r.links[0].inflight {
		t.Errorf("%+v", r.links[0])
	}
}

func readLog(t *testing.T, h *Hook) string {
	t.Helper()
	b, _ := os.ReadFile(h.logFile())
	return string(b)
}

// A tunnel written while the request waits is handed on within the tick, without a look into
// the folder on every tick.
func TestRelinkerRun(t *testing.T) {
	dir, run := t.TempDir(), t.TempDir()
	w := newRelinker(dir, run, time.Now().Add(-2*time.Second), nil)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go w.run(ctx)
	time.Sleep(300 * time.Millisecond)
	id := strings.Repeat("ab", 16)
	t0 := time.Now()
	linkFile(t, dir, id, "http://127.0.0.1:1", true)
	select {
	case l := <-w.found:
		if l.ID != id || !l.Tunnel {
			t.Errorf("%+v", l)
		}
		// One tick, or the sweep where the folder's time did not change (2 s).
		if d := time.Since(t0); d > 3*time.Second {
			t.Errorf("found after %v", d)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the new tunnel was not found")
	}
}

// tunnelSrv is an app's end of a tunnel: it records what it got and decides allow on every
// request it took, signed with the nonce the request carried (read from the plaintexts the
// program writes in tests).
type tunnelSrv struct {
	*httptest.Server
	mu      sync.Mutex
	ingests []string
	at      []time.Time
	push    string
}

func newTunnel(t *testing.T, plain string, decide bool) *tunnelSrv {
	s := &tunnelSrv{push: "sent"}
	s.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == "POST" {
			b, _ := io.ReadAll(r.Body)
			s.mu.Lock()
			s.ingests, s.at = append(s.ingests, string(b)), append(s.at, time.Now())
			push := s.push
			s.mu.Unlock()
			_, _ = io.WriteString(w, "{\"ok\":true,\"push\":\""+push+"\"}")
			return
		}
		rid := r.URL.Query().Get("rid")
		if !decide {
			time.Sleep(200 * time.Millisecond)
			_, _ = io.WriteString(w, "{\"ok\":true,\"status\":\"pending\"}")
			return
		}
		nonce := ""
		es, _ := os.ReadDir(plain)
		for _, e := range es {
			if strings.Contains(e.Name(), ".permission."+rid+".") {
				b, _ := os.ReadFile(filepath.Join(plain, e.Name()))
				var j struct{ Nonce string }
				_ = json.Unmarshal(b, &j)
				nonce = j.Nonce
			}
		}
		key, _ := hex.DecodeString(strings.Repeat("ba", 32))
		m := hmac.New(sha256.New, key)
		m.Write([]byte("st1-dec." + rid + ".allow." + nonce))
		_, _ = io.WriteString(w, "{\"ok\":true,\"status\":\"decided\",\"decision\":\"allow\",\"dmac\":\""+hex.EncodeToString(m.Sum(nil))+"\"}")
	}))
	t.Cleanup(s.Close)
	return s
}

// askRequest is a yes or no of simpleterm ask that waits on links ls (as after its first
// sends), with the look for new tunnels on.
func askRequest(t *testing.T, ls ...*reqLink) (*request, context.CancelFunc) {
	t.Helper()
	a := &asker{h: New("ask", ""), o: AskOpts{Question: "Deploy?", Timeout: 60}}
	ev := a.prep()
	h := a.h
	if err := sys.MkPrivate(h.StDir, h.runDir(), h.linkDir()); err != nil {
		t.Fatal(err)
	}
	h.RidUsed = true
	ctx, cancel := context.WithCancel(context.Background())
	r := &request{h: h, ev: ev, mode: "shared", id: h.Spec.S("req.id"), win: h.Spec.S("req.win"), ctx: ctx,
		got: make(chan gotVerdict, 4*links.Max), w: untold{}, links: ls, deadline: time.Now().Add(30 * time.Second)}
	r.ready()
	return r, cancel
}

// The app reconnects while a request waits on another link: the new tunnel gets the request
// at once (its rid and req.id, replay, a fresh time and a nonce of its own), the hook waits on
// it, takes its decision, and its end names that tunnel applied.
func TestReplay(t *testing.T) {
	askHome(t)
	t.Setenv("SIMPLETERM_HOOK_TEST_NONCE", "")
	t.Setenv("SIMPLETERM_HOOK_TEST_TS", "")
	plain := t.TempDir()
	t.Setenv("SIMPLETERM_HOOK_TEST_PLAIN", plain)
	srv := newTunnel(t, plain, true)
	relay := &reqLink{l: askLink(false), waiting: true, took: true, ans: answer{code: 200, push: "sent"}, dec: true, ev: &Event{}}
	r, cancel := askRequest(t, relay)
	defer cancel()
	r.relink(true)
	id := "a1a1a1a1" + strings.Repeat("e", 24)
	var wrote time.Time
	go func() {
		time.Sleep(400 * time.Millisecond)
		wrote = time.Now()
		linkFile(t, r.h.linkDir(), id, srv.URL, true)
	}()
	c, from, out := r.loop()
	cancel()
	if c.act != "allow" || from == nil || from.l.ID != id || out != "window" {
		t.Fatalf("%+v from %v, %s", c, from, out)
	}
	srv.mu.Lock()
	n, at := len(srv.ingests), srv.at
	srv.mu.Unlock()
	if n != 1 {
		t.Fatalf("%d requests to the new tunnel", n)
	}
	if d := at[0].Sub(wrote); d > 3*time.Second {
		t.Errorf("the replay came %v after the tunnel's file", d)
	}
	es, _ := os.ReadDir(plain)
	var p string
	for _, e := range es {
		if strings.HasPrefix(e.Name(), id[:8]+".permission.") {
			b, _ := os.ReadFile(filepath.Join(plain, e.Name()))
			p = string(b)
		}
	}
	var j struct {
		Rid, Nonce string
		Replay     bool
		TS         int64
		WaitSec    int64 `json:"wait_sec"`
		Waited     int64
		Req        struct{ ID, Win string }
	}
	if err := json.Unmarshal([]byte(p), &j); err != nil {
		t.Fatalf("%s: %v", p, err)
	}
	if !j.Replay || j.Rid != r.h.Rid || j.Req.ID != r.id || len(j.Nonce) != 32 || j.TS < time.Now().Unix()-5 {
		t.Errorf("the replay: %s", p)
	}
	// The time its hook still waits, from its own ts: the request's 30 s less what went by.
	if left := r.deadline.Unix() - j.TS; j.WaitSec < 1 || j.WaitSec > 30 || j.WaitSec != left {
		t.Errorf("wait_sec %d, %d s left from its ts: %s", j.WaitSec, left, p)
	}
	if went := max(j.TS-r.h.Start, 1); j.Waited != went {
		t.Errorf("waited %d, %d s from its start to its ts: %s", j.Waited, went, p)
	}
	// "replay" comes after the other v2 fields, before ts.
	if k := strings.Index(p, ",\"replay\":true"); k < strings.Index(p, "\"req\":") || k > strings.Index(p, ",\"ts\":") {
		t.Errorf("replay's place: %s", p)
	}
	// Its end: applied to the tunnel whose decision counted (a relay's is written down: relaysOver).
	to := r.ends("applied", from, c.act)
	if len(to) != 1 {
		t.Fatalf("ends %+v", to)
	}
	for _, a := range to {
		want := "other"
		if a.File == from.l.File {
			want = "applied"
		}
		if !a.Ev.Spec.Has("res.out", want) {
			t.Errorf("%s: %+v", a.File, a.Ev.Spec.Lines)
		}
	}
}

// One replay per tunnel, links.Max a request; a tunnel already the request's gets none.
func TestReplayOnce(t *testing.T) {
	askHome(t)
	srv := newTunnel(t, t.TempDir(), false)
	mine := &reqLink{l: askLink(true), took: true, ans: answer{code: 200, push: "sent"}}
	r, cancel := askRequest(t, mine)
	defer cancel()
	r.replays = make(chan replayed, links.Max)
	r.replay(mine.l)
	if len(r.links) != 1 || r.replayN != 0 {
		t.Fatalf("a link of the request again: %d links", len(r.links))
	}
	var added []string
	r.added = func(k *reqLink) { added = append(added, k.l.ID) }
	for k := 0; k < links.Max+2; k++ {
		l := *mine.l
		l.ID, l.URL, l.File = strings.Repeat("0", 30)+string("0123456789abcdef"[k%16])+string("0123456789abcdef"[k/16]), srv.URL, "f"+itoa(int64(k))
		r.replay(&l)
		r.replay(&l)
	}
	if len(r.links) != 1+links.Max || len(added) != links.Max {
		t.Fatalf("%d links, %d named to the guard", len(r.links), len(added))
	}
	for k := 0; k < links.Max; k++ {
		r.replayDone(<-r.replays)
	}
	waiting := 0
	for _, k := range r.links[1:] {
		if k.inflight || !k.took || !k.waiting || k.rid != r.h.Rid {
			t.Errorf("%+v", k)
		}
		if k.waiting {
			waiting++
		}
	}
	if waiting != links.Max {
		t.Errorf("%d replays waited on", waiting)
	}
}

// A replay on its way when the request ends hears the end: the app may show it.
func TestEndsInflight(t *testing.T) {
	askHome(t)
	relay := &reqLink{l: askLink(false), took: true, ans: answer{code: 200, push: "sent"}, ev: &Event{}}
	tl := askLink(true)
	tl.ID, tl.File = strings.Repeat("9", 32), "t9"
	gone := &reqLink{l: tl, inflight: true}
	refused := &reqLink{l: &links.Link{ID: strings.Repeat("8", 32), File: "t8", Tunnel: true}, took: true, ans: answer{code: 0, push: "http000"}}
	r, cancel := askRequest(t, relay, gone, refused)
	defer cancel()
	to := r.ends("gone", nil, "")
	var files []string
	for _, a := range to {
		files = append(files, a.File)
	}
	if strings.Join(files, " ") != "t9" {
		t.Errorf("ends to %v", files)
	}
}

// After a tunnel's connection ended the request waits relinkGrace for the next one, where
// that wait holds nothing up.
func TestReconnecting(t *testing.T) {
	askHome(t)
	r, cancel := askRequest(t)
	defer cancel()
	if r.reconnecting() {
		t.Error("no look for tunnels")
	}
	r.relink(false)
	r.heard(gotVerdict{v: verdict{r: "none", x: "none", gone: true}})
	if r.reconnecting() {
		t.Error("without the grace")
	}
	r.grace = true
	if !r.reconnecting() {
		t.Error("a connection just ended")
	}
	r.lost = time.Now().Add(-relinkGrace - time.Second)
	if r.reconnecting() {
		t.Error("ended longer ago than the grace")
	}
	t.Setenv("SIMPLETERM_HOOK_TEST_RECONNECT", "60")
	if !r.reconnecting() {
		t.Error("the tests' grace")
	}
	r.lost = time.Time{}
	r.heard(gotVerdict{v: verdict{r: "none", x: "none"}})
	if r.reconnecting() {
		t.Error("a wait that ended otherwise")
	}
}

// The guard of simpleterm ask also ends the request on links the program named to it later,
// and only on link files of this home.
func TestAskGuardAdd(t *testing.T) {
	home := askHome(t)
	var mu sync.Mutex
	var got []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		got = append(got, r.URL.Path)
		mu.Unlock()
		_, _ = io.WriteString(w, "{\"ok\":true,\"push\":\"suppressed\"}")
	}))
	defer srv.Close()
	ld := filepath.Join(home, ".simpleterm", "links")
	if err := sys.MkPrivate(ld, filepath.Join(home, ".simpleterm", "run")); err != nil {
		t.Fatal(err)
	}
	first := linkFile(t, ld, strings.Repeat("e7", 16), srv.URL, true)
	later := linkFile(t, ld, strings.Repeat("e8", 16), srv.URL, true)
	elsewhere := linkFile(t, t.TempDir(), strings.Repeat("e9", 16), srv.URL, true)
	a := &asker{h: New("ask", ""), o: AskOpts{Question: "Deploy?", Timeout: 60}}
	a.prep()
	to := []Addressed{{first, a.h.resultEvent(noClaim, "req", "st-0123456789abcdef", a.h.Rid, "gone", "")}}
	rd, wr, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	old := os.Stdin
	os.Stdin = rd
	defer func() { os.Stdin = old; _ = rd.Close() }()
	done := make(chan struct{})
	go func() {
		a.h.askGuard(&Job{To: to, A: []string{"st-0123456789abcdef"}, N: time.Now().Add(time.Minute).Unix()})
		close(done)
	}()
	_, _ = wr.WriteString("add " + later + "\nadd " + elsewhere + "\nadd ../x.conf\n")
	_ = wr.Close()
	select {
	case <-done:
	case <-time.After(20 * time.Second):
		t.Fatal("the guard did not end")
	}
	mu.Lock()
	defer mu.Unlock()
	if len(got) != 2 {
		t.Errorf("ends sent: %v", got)
	}
}
