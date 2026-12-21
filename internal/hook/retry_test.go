package hook

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/AhMunGa/simpleterm-agent-hooks/internal/links"
	"github.com/AhMunGa/simpleterm-agent-hooks/internal/sys"
)

// Bounded retries of a relay link's ingest (post): the background child and notify --strict.

// scripted is a link that answers its ingests with the codes given, one each, then 200.
type scripted struct {
	*httptest.Server
	mu     sync.Mutex
	codes  []int
	bodies []string
	onHit  func(n int)
}

func newScripted(t *testing.T, codes ...int) *scripted {
	t.Helper()
	s := &scripted{codes: codes}
	s.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		s.mu.Lock()
		s.bodies = append(s.bodies, string(b))
		n := len(s.bodies)
		code := 200
		if n <= len(s.codes) {
			code = s.codes[n-1]
		}
		hit := s.onHit
		s.mu.Unlock()
		if hit != nil {
			hit(n)
		}
		w.WriteHeader(code)
		if code == 200 {
			_, _ = io.WriteString(w, "{\"ok\":true,\"push\":\"sent\"}")
			return
		}
		_, _ = io.WriteString(w, "{\"ok\":false,\"error\":\"x"+strconv.Itoa(code)+"\"}")
	}))
	t.Cleanup(s.Close)
	return s
}

func (s *scripted) got() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.bodies...)
}

// noWaits makes the pauses between tries none, and records them.
func noWaits(t *testing.T) *[]time.Duration {
	t.Helper()
	var mu sync.Mutex
	waits := &[]time.Duration{}
	oldS, oldJ := retrySleep, retryJitter
	retryJitter = func(d time.Duration) time.Duration { return d }
	retrySleep = func(ctx context.Context, d time.Duration) bool {
		mu.Lock()
		*waits = append(*waits, d)
		mu.Unlock()
		return ctx.Err() == nil
	}
	t.Cleanup(func() { retrySleep, retryJitter = oldS, oldJ })
	return waits
}

// retryHome is a run with one link file to url.
func retryHome(t *testing.T, url string, tunnel bool) (*Hook, *links.Link) {
	t.Helper()
	askHome(t)
	h := New("claude", "")
	if err := sys.MkPrivate(h.StDir, h.runDir(), h.linkDir()); err != nil {
		t.Fatal(err)
	}
	f := linkFile(t, h.linkDir(), strings.Repeat("ab", 16), url, tunnel)
	h.Links = []string{f}
	l := h.loadLink(f)
	if l == nil {
		t.Fatal("no link")
	}
	return h, l
}

func TestPostRetries(t *testing.T) {
	const body = "{\"v\":1,\"rid\":\"0123456789abcdef\",\"ev\":\"done\",\"env\":{}}"
	for _, c := range []struct {
		name   string
		codes  []int
		tunnel bool
		retry  bool
		tries  int
		code   int
	}{
		{"502 then 503 then 200", []int{502, 503}, false, true, 3, 200},
		{"500 then 200", []int{500}, false, true, 2, 200},
		{"three 500s", []int{500, 500, 500, 500}, false, true, 3, 500},
		{"400", []int{400}, false, true, 1, 400},
		{"401", []int{401}, false, true, 1, 401},
		{"403", []int{403}, false, true, 1, 403},
		{"410", []int{410}, false, true, 1, 410},
		{"413", []int{413}, false, true, 1, 413},
		{"429", []int{429}, false, true, 1, 429},
		{"a tunnel's 502", []int{502}, true, true, 1, 502},
		{"in the hook itself", []int{502}, false, false, 1, 502},
	} {
		t.Run(c.name, func(t *testing.T) {
			waits := noWaits(t)
			s := newScripted(t, c.codes...)
			h, l := retryHome(t, s.URL, c.tunnel)
			h.retry = c.retry
			a := h.post(context.Background(), l, "done", body, 0)
			got := s.got()
			if len(got) != c.tries || a.code != c.code || a.tries != c.tries {
				t.Fatalf("%d tries (%d), code %d; want %d, %d", len(got), a.tries, a.code, c.tries, c.code)
			}
			// The same sealed body, so the same rid: the relay takes it once.
			for _, b := range got {
				if b != body {
					t.Errorf("another body: %s", b)
				}
			}
			want := []time.Duration{500 * time.Millisecond, 1500 * time.Millisecond}[:c.tries-1]
			if !slices.Equal(*waits, want) {
				t.Errorf("waits %v, want %v", *waits, want)
			}
			if c.code == 410 && !sys.IsFile(links.Revoked(h.runDir(), l.ID)) {
				t.Error("410: not marked revoked")
			}
		})
	}
}

// No answer at all (a connection refused) is tried again too, 3 times at most.
func TestPostRetriesNoAnswer(t *testing.T) {
	noWaits(t)
	h, l := retryHome(t, closedURL(t), false)
	h.retry = true
	if a := h.post(context.Background(), l, "done", "{}", 0); a.code != 0 || a.tries != 3 {
		t.Errorf("%+v", a)
	}
	b, _ := sys.Head(h.logFile(), 1<<16)
	if strings.Count(b, "retry=") != 2 || !strings.Contains(b, "http=000 push=- tries=3") {
		t.Errorf("log:\n%s", b)
	}
}

// The real pauses: 0.75 to 1.25 of 0.5 and 1.5 seconds; and a retry stops with its context
// and its limit.
func TestPostRetryBounds(t *testing.T) {
	for range 200 {
		for _, d := range retryWaits {
			if j := retryJitter(d); j < d*3/4 || j > d*5/4 {
				t.Fatalf("jitter of %v: %v", d, j)
			}
		}
	}
	if retryWaits[0]*5/4+retryWaits[1]*5/4 > 2500*time.Millisecond {
		t.Errorf("more than 2.5 s of pauses: %v", retryWaits)
	}
	t.Run("context ends", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		s := newScripted(t, 502, 502)
		s.onHit = func(int) { cancel() }
		h, l := retryHome(t, s.URL, false)
		h.retry = true
		start := time.Now()
		if a := h.post(ctx, l, "done", "{}", 0); a.tries != 1 || len(s.got()) != 1 || time.Since(start) > 2*time.Second {
			t.Errorf("%+v, %d sent, after %v", a, len(s.got()), time.Since(start))
		}
	})
	t.Run("limit too near", func(t *testing.T) {
		noWaits(t)
		s := newScripted(t, 502, 502)
		h, l := retryHome(t, s.URL, false)
		h.retry = true
		if a := h.post(context.Background(), l, "done", "{}", time.Second); a.tries != 1 || len(s.got()) != 1 {
			t.Errorf("%+v, %d sent", a, len(s.got()))
		}
	})
}

// The background child tries a relay again; the hook's own sends (inline, before an agent
// exits) do not wait for that. (A question: a fmt=2 link without a session-alerts file is at
// needs-reply, which keeps a done back.)
func TestRetryInTheChildOnly(t *testing.T) {
	runJobsHere(t)
	noWaits(t)
	t.Run("child", func(t *testing.T) {
		s := newScripted(t, 503)
		h, _ := retryHome(t, s.URL, false)
		h.alert("question")
		h.flush()
		if g := s.got(); len(g) != 2 || g[0] != g[1] || !strings.Contains(g[0], "\"rid\":\"0123456789abcdef\"") {
			t.Errorf("%d sent: %v", len(g), g)
		}
	})
	t.Run("inline", func(t *testing.T) {
		s := newScripted(t, 503)
		h, _ := retryHome(t, s.URL, false)
		h.alert("question")
		h.inline()
		if g := s.got(); len(g) != 1 {
			t.Errorf("%d sent", len(g))
		}
	})
}

// deliver counts the links that took the event; a waiting caller (Sync) hands a tunnel's
// hold to the background child instead of waiting it out.
func TestDeliverSync(t *testing.T) {
	runJobsHere(t)
	noWaits(t)
	t.Run("count", func(t *testing.T) {
		ra, rb := newScripted(t, 502), newScripted(t, 429)
		h, _ := retryHome(t, ra.URL, false)
		h.Links = append(h.Links, linkFile(t, h.linkDir(), strings.Repeat("cd", 16), rb.URL, false))
		h.retry = true
		if n := h.sendNow("notify"); n != 1 || len(ra.got()) != 2 || len(rb.got()) != 1 {
			t.Errorf("took %d; relay a %d, relay b %d", n, len(ra.got()), len(rb.got()))
		}
	})
	t.Run("hold", func(t *testing.T) {
		t1, ra := newFake(t), newFake(t)
		h, ids := deliverHome(t, map[string]*fakeLink{"t1": t1, "ra": ra})
		t.Setenv("SIMPLETERM_HOOK_TEST_HOLD_MS", "30")
		_ = ids
		t1.set(func(f *fakeLink) {
			f.answer, f.hold = "{\"ok\":true,\"push\":\"suppressed\",\"hold_sec\":300}", "{\"ok\":true,\"seen\":false}"
		})
		start := time.Now()
		n := h.sendNow("notify")
		if n != 1 || time.Since(start) > 5*time.Second || ra.n() != 0 || len(h.jobs) != 1 {
			t.Fatalf("took %d after %v; relay %d; jobs %d", n, time.Since(start), ra.n(), len(h.jobs))
		}
		if j := h.jobs[0]; j.Scope != "relay" || j.N != 300 || len(j.A) != 1 {
			t.Errorf("the hold's job: %+v", j)
		}
		h.flush()
		if g := ra.got("/v1/ingest"); len(g) != 1 || !fast(g[0].body) || len(t1.got("/v1/hold-check")) != 1 {
			t.Errorf("after the hold: relay %+v, hold-checks %d", g, len(t1.got("/v1/hold-check")))
		}
	})
}
