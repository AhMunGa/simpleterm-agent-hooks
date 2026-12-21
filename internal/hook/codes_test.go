package hook

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/AhMunGa/simpleterm-agent-hooks/internal/links"
	"github.com/AhMunGa/simpleterm-agent-hooks/internal/sys"
)

// Every class of what the relay answers (if/relay-http, functions/src/core/relay.ts), on
// /v1/ingest (post) and /v1/decision (poll): no answer that says the same again is asked again.

type reply struct {
	code  int
	error string
}

// relayScript answers its requests with the replies given, one each, then the last one again.
type relayScript struct {
	*httptest.Server
	mu    sync.Mutex
	paths []string
}

func newRelayScript(t *testing.T, rs ...reply) *relayScript {
	t.Helper()
	s := &relayScript{}
	s.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		s.paths = append(s.paths, r.URL.Path)
		n := len(s.paths)
		s.mu.Unlock()
		a := rs[min(n, len(rs))-1]
		w.WriteHeader(a.code)
		if a.code == 200 {
			_, _ = io.WriteString(w, a.error)
			return
		}
		_, _ = io.WriteString(w, "{\"ok\":false,\"error\":\""+a.error+"\"}")
	}))
	t.Cleanup(s.Close)
	return s
}

func (s *relayScript) n() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.paths)
}

func TestIngestCodes(t *testing.T) {
	for _, c := range []struct {
		code                   int
		error                  string
		tries                  int
		revoked, paused, sPaus bool
	}{
		{400, "invalid-fast", 1, false, false, false},
		{401, "unauthorized", 1, false, false, false},
		{403, "forbidden", 1, false, false, false},
		{404, "not-found", 1, false, false, false},
		{405, "method-not-allowed", 1, false, false, false},
		{408, "", 3, false, false, false},
		{409, "exists", 1, false, false, false},
		{410, "revoked", 1, true, false, false},
		{413, "env-too-large", 1, false, false, false},
		{429, "rate-limited", 1, false, false, false},
		{500, "internal", 3, false, false, false},
		{502, "bad-gateway", 3, false, false, false},
		{503, "unavailable", 3, false, false, false},
		{503, "service-disabled", 1, false, true, false},
		{503, "status-disabled", 1, false, false, true},
		{504, "gateway-timeout", 3, false, false, false},
	} {
		t.Run(strconv.Itoa(c.code)+" "+c.error, func(t *testing.T) {
			noWaits(t)
			s := newRelayScript(t, reply{c.code, c.error})
			h, l := retryHome(t, s.URL, false)
			h.retry = true
			a := h.post(context.Background(), l, "done", "{}", 0)
			if a.code != c.code || a.tries != c.tries || s.n() != c.tries {
				t.Errorf("code %d after %d tries (%d sent), want %d tries", a.code, a.tries, s.n(), c.tries)
			}
			for f, want := range map[string]bool{links.Revoked(h.runDir(), l.ID): c.revoked, h.run(l.ID + ".paused"): c.paused,
				h.run(l.ID + ".status-paused"): c.sPaus} {
				if sys.IsFile(f) != want {
					t.Errorf("%s: %v, want %v", f, !want, want)
				}
			}
		})
	}
}

// After a 503 status-disabled, a relay link gets no done, error, info or notify for a minute (the
// relay reads its switch about a minute late), not even a first try; its approvals, questions,
// sign-ins, tests and ends go as before. A minute on, status pushes are tried again.
func TestStatusPause(t *testing.T) {
	noWaits(t)
	s := newRelayScript(t, reply{503, "status-disabled"}, reply{200, "{\"ok\":true,\"push\":\"sent\"}"})
	h, l := retryHome(t, s.URL, false)
	h.retry = true
	if a := h.post(context.Background(), l, "done", "{}", 0); a.push != "status-disabled" || s.n() != 1 {
		t.Fatalf("%+v, %d sent", a, s.n())
	}
	for _, ev := range []string{"done", "error", "info", "notify"} {
		if a := h.post(context.Background(), l, ev, "{}", 0); a.push != "status-paused" || a.ok() || s.n() != 1 {
			t.Errorf("%s: %+v, %d sent", ev, a, s.n())
		}
	}
	for k, ev := range []string{"permission", "question", "auth", "test", "resolved", "usage"} {
		if a := h.post(context.Background(), l, ev, "{}", 0); !a.ok() || s.n() != 2+k {
			t.Errorf("%s: %+v, %d sent", ev, a, s.n())
		}
	}
	if h.relayIsOff(l) || h.loadLink(l.File) == nil {
		t.Error("the whole link was paused")
	}
	old := time.Now().Add(-61 * time.Second)
	_ = os.Chtimes(h.run(l.ID+".status-paused"), old, old)
	if a := h.post(context.Background(), l, "done", "{}", 0); !a.ok() {
		t.Errorf("a minute on: %+v", a)
	}
	// A tunnel never pauses.
	ht, tl := retryHome(t, newRelayScript(t, reply{503, "status-disabled"}).URL, true)
	ht.post(context.Background(), tl, "done", "{}", 0)
	if sys.IsFile(ht.run(tl.ID+".status-paused")) || ht.statusIsOff(tl) {
		t.Error("a tunnel paused")
	}
	if b, _ := sys.Head(h.logFile(), 1<<16); !strings.Contains(b, "status-disabled: skipped") {
		t.Errorf("log:\n%s", b)
	}
}

// pollWaits makes poll's pauses none, and records them.
func pollWaits(t *testing.T) *[]time.Duration {
	t.Helper()
	var mu sync.Mutex
	got := &[]time.Duration{}
	old := pollPause
	pollPause = func(ctx context.Context, d time.Duration) bool {
		mu.Lock()
		*got = append(*got, d)
		mu.Unlock()
		return ctx.Err() == nil
	}
	t.Cleanup(func() { pollPause = old })
	return got
}

func TestPollCodes(t *testing.T) {
	end := reply{404, "not-found"}
	s2 := 2 * time.Second
	for _, c := range []struct {
		name    string
		rs      []reply
		polls   int
		pauses  []time.Duration
		revoked bool
		paused  bool
	}{
		{"400", []reply{{400, "invalid-wait"}}, 1, nil, false, false},
		{"401", []reply{{401, "unauthorized"}}, 1, nil, false, false},
		{"403", []reply{{403, "forbidden"}}, 1, nil, false, false},
		{"404", []reply{end}, 1, nil, false, false},
		{"405", []reply{{405, "method-not-allowed"}}, 1, nil, false, false},
		{"409", []reply{{409, "not-decidable"}}, 1, nil, false, false},
		{"410 expired", []reply{{410, "expired"}}, 1, nil, false, false},
		{"410 revoked", []reply{{410, "revoked"}}, 1, nil, true, false},
		{"413", []reply{{413, "too-large"}}, 1, nil, false, false},
		{"503 service-disabled", []reply{{503, "service-disabled"}}, 1, nil, false, true},
		{"408, 500, 502, 503, 504: again 2 s later", []reply{{408, ""}, {500, "internal"}, {502, "x"}, {503, "x"}, {504, "x"},
			{503, "status-disabled"}, end}, 7, []time.Duration{s2, s2, s2, s2, s2, s2}, false, false},
		{"429s: later each time, 16 s at most", []reply{{429, "rate-limited"}, {429, "too-many-waiters"}, {429, "rate-limited"},
			{429, "rate-limited"}, {429, "rate-limited"}, {429, "rate-limited"}, end}, 7,
			[]time.Duration{s2, 2 * s2, 4 * s2, 8 * s2, 8 * s2, 8 * s2}, false, false},
		{"a 429 after an answer starts at 2 s again", []reply{{429, "rate-limited"}, {429, "rate-limited"}, {500, "internal"},
			{429, "too-many-waiters"}, end}, 5, []time.Duration{s2, 2 * s2, s2, s2}, false, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			waits := pollWaits(t)
			s := newRelayScript(t, c.rs...)
			h, l := retryHome(t, s.URL, false)
			v := h.poll(context.Background(), l, "0123456789abcdef", "", time.Now().Add(time.Minute), pollStep)
			var pauses []time.Duration
			for _, d := range *waits {
				pauses = append(pauses, d.Round(time.Second))
			}
			if v.r != "none" || s.n() != c.polls || len(pauses) != len(c.pauses) {
				t.Fatalf("%v after %d polls, pauses %v; want %d polls, pauses %v", v, s.n(), pauses, c.polls, c.pauses)
			}
			for k := range pauses {
				if pauses[k] != c.pauses[k] {
					t.Errorf("pauses %v, want %v", pauses, c.pauses)
					break
				}
			}
			if sys.IsFile(links.Revoked(h.runDir(), l.ID)) != c.revoked || sys.IsFile(h.run(l.ID+".paused")) != c.paused {
				t.Errorf("revoked %v, paused %v", sys.IsFile(links.Revoked(h.runDir(), l.ID)), sys.IsFile(h.run(l.ID+".paused")))
			}
		})
	}
	// A pause never runs past the deadline.
	t.Run("deadline", func(t *testing.T) {
		waits := pollWaits(t)
		s := newRelayScript(t, reply{429, "rate-limited"}, reply{429, "rate-limited"}, reply{429, "rate-limited"}, reply{429, "rate-limited"}, end)
		h, l := retryHome(t, s.URL, false)
		h.poll(context.Background(), l, "0123456789abcdef", "", time.Now().Add(5*time.Second), pollStep)
		for _, d := range *waits {
			if d > 5*time.Second {
				t.Errorf("a pause of %v before a deadline 5 s away", d)
			}
		}
	})
}
