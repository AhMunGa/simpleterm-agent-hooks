//go:build !windows

package hook

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/AhMunGa/simpleterm-agent-hooks/internal/sys"
	"github.com/AhMunGa/simpleterm-agent-hooks/internal/wire"
)

// The real program against a relay that does what if/relay-bell and if/relay-http say, with calls that are lost there
// and back, a relay that is away, hooks and their children killed at any moment, and devices that ask until they know.

// station is that relay, and the phones behind it.
type station struct {
	*httptest.Server
	mu      sync.Mutex
	rnd     *rand.Rand
	lossy   float64
	away    bool
	shaky   bool // it was away once, or loses many calls: what was there in time may be unread
	bell    string
	answers map[string]*press // by link: what stands in the bell
	dropped map[string]bool
	end     relayCall // the end for good, or a window
	until   time.Time
	told    map[string]string // link + rid: what became of it
	cards   map[string]string // link: the rid its phone shows
	rang    bool              // a phone showed it once
	calls   []string
}

// press is an answer a phone keeps until it knows what became of it.
type press struct {
	id, link, rid, decision string
	written                 bool // it was in the bell
	state                   string
}

func newStation(t *testing.T, rnd *rand.Rand, bell string) *station {
	s := &station{rnd: rnd, bell: bell, answers: map[string]*press{}, dropped: map[string]bool{}, told: map[string]string{}, cards: map[string]string{}}
	s.Server = httptest.NewServer(http.HandlerFunc(s.serve))
	t.Cleanup(s.Close)
	return s
}

func (s *station) lost() bool { return s.away || s.rnd.Float64() < s.lossy }

func (s *station) serve(w http.ResponseWriter, r *http.Request) {
	b, _ := io.ReadAll(r.Body)
	s.mu.Lock()
	defer s.mu.Unlock()
	cut := func() {
		if c, _, err := http.NewResponseController(w).Hijack(); err == nil {
			_ = c.Close()
		}
	}
	if r.Header.Get("Upgrade") != "" {
		w.WriteHeader(426)
		return
	}
	if s.lost() {
		cut()
		return
	}
	var c relayCall
	_ = json.Unmarshal(b, &c)
	out := map[string]any{"ok": true}
	switch r.URL.Path {
	case "/v1/ingest":
		out["links"] = s.ingest(c)
	case "/v1/end":
		if un := s.over(c); len(un) > 0 {
			out["unread"] = un
		} else {
			links := map[string]string{}
			for _, l := range c.Links {
				links[l.ID] = "sent"
			}
			out["links"] = links
		}
	case "/v1/bell":
		all := map[string]any{}
		for link, p := range s.answers {
			all[link] = p.wire()
		}
		if out["answers"] = all; s.end.Why != "" {
			out["end"] = map[string]any{"why": s.end.Why}
		}
	}
	s.calls = append(s.calls, r.URL.Path+" "+c.Rid+" "+c.Why+" "+strings.Join(c.Read, ","))
	if s.lost() {
		cut()
		return
	}
	_ = json.NewEncoder(w).Encode(out)
}

func (p *press) wire() map[string]any {
	return map[string]any{"link": p.link, "id": p.id, "decision": p.decision, "dmac": signed(p.rid, p.decision), "at": 1}
}

func (s *station) ingest(c relayCall) map[string]string {
	links := map[string]string{}
	if c.Drop != nil {
		if p := s.answers[c.Drop.Link]; p != nil && p.id == c.Drop.ID {
			delete(s.answers, c.Drop.Link)
			s.dropped[p.id] = true
		}
	}
	if c.Wait > 0 {
		s.until = time.Now().Add(time.Duration(c.Wait) * time.Second)
	}
	for _, l := range c.Links {
		k := l.ID + " " + c.Rid
		switch {
		case s.told[k] != "" && s.told[k] != "failed":
		case s.end.Why != "" && s.end.Why != "window":
			s.told[k] = "suppressed"
		case s.rnd.Float64() < s.lossy:
			s.told[k] = "failed"
		default:
			s.told[k] = "sent"
			if c.Ev == "permission" || c.Ev == "question" {
				s.cards[l.ID], s.rang = c.Rid, true
			}
		}
		links[l.ID] = s.told[k]
	}
	return links
}

func (s *station) over(c relayCall) (unread []map[string]any) {
	if s.end.Why != "" && s.end.Why != "window" {
		return nil
	}
	if c.Why == "window" {
		for _, p := range s.answers {
			if !slices.Contains(c.Read, p.id) {
				unread = append(unread, p.wire())
			}
		}
		if len(unread) > 0 {
			return unread
		}
	}
	s.end = c
	if c.Why != "window" {
		for _, l := range c.Links {
			rid := l.Rid
			first(&rid, c.Rid)
			if s.cards[l.ID] == rid {
				delete(s.cards, l.ID)
			}
		}
	}
	return nil
}

// decide is what the relay says to p, "" when the call was lost.
func (s *station) decide(p *press) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.lost() {
		return ""
	}
	say := func() string {
		at := s.answers[p.link]
		switch why := s.end.Why; {
		case why == "applied" && s.end.ID == p.id:
			return "applied"
		case why == "applied":
			return "other"
		case why != "":
			return why
		case at == p:
			return "written"
		case s.dropped[p.id]:
			return "changed"
		case at != nil:
			return "full"
		case time.Now().After(s.until):
			return "late"
		}
		s.answers[p.link], p.written = p, true
		return "written"
	}()
	if s.lost() {
		return ""
	}
	return say
}

// What the agent gets was written down as used before: one that is killed right after has said it all.
func TestUsedBeforeGiven(t *testing.T) {
	ra := newFake(t)
	ra.decide = "allow"
	h := costRun(t)
	t.Setenv("SIMPLETERM_HOOK_TEST_BELL", strings.Repeat("be", 32))
	costLink(t, h, idR, ra.URL, false, false)
	h.Tool, h.Ev = "Bash", evAsk
	asEvent(h, "permission", false)
	rd, wr, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	// Nobody reads yet, and the pipe is full: the hook stands still over its answer.
	fd := int(wr.Fd()) // (Every call of Fd makes it one that blocks.)
	_ = syscall.SetNonblock(fd, true)
	for _, n := range []int{4096, 1} {
		for {
			if _, err := syscall.Write(fd, make([]byte, n)); err != nil {
				break
			}
		}
	}
	_ = syscall.SetNonblock(fd, false)
	old := os.Stdout
	os.Stdout = wr
	done := make(chan struct{})
	go func() { defer close(done); h.wait("permission", "shared") }()
	defer func() { os.Stdout = old }()
	time.Sleep(700 * time.Millisecond)
	o, ok := readOwed(h.owedFile(h.Rid))
	if !ok || o.Why != "applied" || o.By != idR || len(o.ID) != 32 {
		t.Errorf("while the answer is given: %+v", o)
	}
	go func() { _, _ = io.Copy(io.Discard, rd) }()
	<-done
	_ = wr.Close()
}

// Agent and hook were killed over a request at once, or the host started again. Whoever comes by next says how it ended,
// once its time is over: another session's hook, or the app that reads the host. Nobody says anything of what may live.
func TestKilledTogether(t *testing.T) {
	runJobsHere(t)
	wasAlive, wasBooted := alive, booted
	t.Cleanup(func() { alive, booted = wasAlive, wasBooted })
	const dead, lives = 1<<30 + 1, 1<<30 + 2 // no process has these, this one neither
	alive = func(pid int) bool { return pid == lives || pid == os.Getpid() }
	killed := owed{Rid: testRid, Bell: strings.Repeat("be", 32), Until: time.Now().Add(-2 * time.Minute).Unix(), Sender: dead, Agent: dead + 9, Host: hostName()}
	for name, c := range map[string]struct {
		is    func(o *owed)
		again bool // the host started again
		want  string
	}{
		"both are gone":            {func(*owed) {}, false, "gone"},
		"the agent lives":          {func(o *owed) { o.Agent = lives }, false, ""},
		"the hook lives":           {func(o *owed) { o.Sender = lives }, false, ""}, // its machine slept
		"its time is not over":     {func(o *owed) { o.Until = time.Now().Unix() - 10 }, true, ""},
		"nothing tells of it":      {func(o *owed) { o.Agent = 0 }, false, ""},
		"the host started again":   {func(o *owed) { o.Agent, o.Sender = 0, lives }, true, "gone"},
		"it is of another machine": {func(o *owed) { o.Host = "another" }, true, ""},
		"an alert":                 {func(o *owed) { o.Bell = "" }, true, ""},
		"the answer was used":      {func(o *owed) { o.Why, o.By, o.ID = "applied", idR, strings.Repeat("ab", 16) }, false, "applied"},
	} {
		for _, by := range []string{"a later hook", "the app"} {
			t.Run(name+", "+by, func(t *testing.T) {
				booted = func() time.Time { return time.Now().Add(-time.Hour) }
				r, h := newFake(t), costRun(t)
				o := killed
				o.To = []owe{{File: costLink(t, h, idR, r.URL, false, false).File, ID: idR, Rid: testRid}}
				c.is(&o)
				_ = h.owes(o)
				if c.again {
					booted = func() time.Time { return time.Now().Add(time.Minute) }
				}
				if by == "the app" {
					TellSeats(false)
				} else {
					h.carryOn()
					h.flush()
				}
				e := r.calls("/v1/end")
				if c.want == "" {
					if len(e) != 0 {
						t.Errorf("said %+v", e)
					}
					return
				}
				if len(e) != 1 || e[0].Why != c.want || e[0].Rid != testRid || sys.IsFile(h.owedFile(testRid)) {
					t.Fatalf("said %+v, want %s, record there %v", e, c.want, sys.IsFile(h.owedFile(testRid)))
				}
			})
		}
	}
}

// An answer that the agent did not take was not used, whatever was written down before: it closed the pipe.
func TestAnswerNotTaken(t *testing.T) {
	ra := newFake(t)
	ra.decide = "allow"
	h := costRun(t)
	t.Setenv("SIMPLETERM_HOOK_TEST_BELL", strings.Repeat("be", 32))
	costLink(t, h, idR, ra.URL, false, false)
	h.Tool, h.Ev = "Bash", evAsk
	asEvent(h, "permission", false)
	rd, wr, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	_ = rd.Close()
	old := os.Stdout
	os.Stdout = wr
	defer func() { os.Stdout = old }()
	h.wait("permission", "shared")
	_ = wr.Close()
	if o, ok := readOwed(h.owedFile(h.Rid)); !ok || o.Why == "" || o.Why == "applied" || o.By != "" || o.ID != "" {
		t.Errorf("written down: %+v", o)
	}
}

// The real program lives through that too, and has its phone told: a write to a closed standard output ends most programs.
func TestAnswerNotTakenProgram(t *testing.T) {
	exe, err := program()
	if err != nil {
		t.Fatal(err)
	}
	ra, home := newFake(t), t.TempDir()
	ra.decide = "allow"
	st := filepath.Join(home, ".simpleterm")
	if err := sys.MkPrivate(st, filepath.Join(st, "run"), filepath.Join(st, "links")); err != nil {
		t.Fatal(err)
	}
	linkFile(t, filepath.Join(st, "links"), idR, ra.URL, false)
	rd, wr, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	_ = rd.Close()
	c := exec.Command(exe, "hook", "claude")
	c.Stdin = strings.NewReader("{\"hook_event_name\":\"PermissionRequest\",\"session_id\":\"s1\",\"cwd\":\"/w\",\"tool_name\":\"Bash\",\"tool_input\":{\"command\":\"echo 1\"}}")
	c.Stdout = wr
	c.Env = []string{"HOME=" + home, "PATH=/usr/bin:/bin", "LANG=en_US.UTF-8", "TMPDIR=" + home, "SIMPLETERM_HOOK_TEST=1", "SIMPLETERM_HOOK_TEST_IDBIN=none",
		"SIMPLETERM_HOOK_TEST_RELAY_LEVEL=all", "SIMPLETERM_HOOK_TEST_NONCE=" + testNonce, "SIMPLETERM_HOOK_TEST_BELL=" + strings.Repeat("be", 32)}
	if err := c.Run(); err != nil {
		t.Errorf("the program ended with %v", err)
	}
	_ = wr.Close()
	for end := time.Now().Add(8 * time.Second); time.Now().Before(end) && len(ra.calls("/v1/end")) == 0; {
		time.Sleep(50 * time.Millisecond)
	}
	if e := ra.calls("/v1/end"); len(e) == 0 || e[0].Why == "applied" || e[0].Why == "" {
		t.Errorf("its phone hears %+v", e)
	}
}

const testRid = "0123456789abcdef"

// An end is said by one at a time, however many come by, and a window's once: it stands for hours.
func TestEndSaidOnce(t *testing.T) {
	s := newStation(t, rand.New(rand.NewPCG(1, 1)), "")
	h := costRun(t)
	f := costLink(t, h, idR, s.URL, false, false).File
	calls := 0
	said := func(what string, want int) {
		t.Helper()
		s.mu.Lock()
		defer s.mu.Unlock()
		if n := len(s.calls) - calls; n != want {
			t.Errorf("%s: said %d times, want %d: %v", what, n, want, s.calls)
		}
		calls = len(s.calls)
	}
	o := owed{Rid: testRid, To: []owe{{File: f, ID: idR, Rid: testRid, May: true}}, Until: time.Now().Unix(), Why: inWindow}
	h.owes(o)
	var wg sync.WaitGroup
	for range 4 {
		wg.Go(func() { h.carryRound() })
	}
	wg.Wait()
	said("a window, by four", 1)
	h.carryOn()
	if left := h.carryRound(); left != 0 || len(h.jobs) != 0 {
		t.Errorf("a window that was said: %d left, jobs %v", left, h.jobs)
	}
	said("it stands", 0)
	if !h.relayOver(testRid, "terminal") {
		t.Error("its end is not due")
	}
	h.owing(testRid, func(o *owed) bool { o.Teller, o.TellAt = os.Getppid(), time.Now().Unix(); return true })
	if left := h.carryRound(); left != 1 {
		t.Errorf("another process is at it: %d left, want 1, to look whether it lived to the end of that", left)
	}
	said("another process is at it", 0)
	h.owing(testRid, func(o *owed) bool { o.TellAt -= 100; return true })
	h.carryRound()
	said("it never came to it", 1)
	if sys.IsFile(h.owedFile(testRid)) {
		t.Error("the record stays")
	}
}

// A relay that does not answer holds up no other one's end.
func TestEndBesideAway(t *testing.T) {
	s, away := newStation(t, rand.New(rand.NewPCG(1, 1)), ""), httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { time.Sleep(3 * time.Second) }))
	defer away.Close()
	h := costRun(t)
	o := owed{Rid: testRid, Until: time.Now().Unix(), Why: "gone"}
	for id, url := range map[string]string{idR: away.URL, idR2: s.URL} {
		o.To = append(o.To, owe{File: costLink(t, h, id, url, false, false).File, ID: id, Rid: testRid, May: true})
	}
	h.owes(o)
	old := carryLimit
	carryLimit = 2 * time.Second
	defer func() { carryLimit = old }()
	done := make(chan int)
	go func() { done <- h.carryRound() }()
	time.Sleep(time.Second)
	s.mu.Lock()
	n := len(s.calls)
	s.mu.Unlock()
	if left := <-done; n != 1 || left != 1 {
		t.Errorf("beside a relay that is away: said %d times, %d left; want 1, 1", n, left)
	}
}

var program = sync.OnceValues(func() (string, error) {
	dir, err := os.MkdirTemp("", "st-hook")
	if err != nil {
		return "", err
	}
	exe := filepath.Join(dir, "simpleterm-hook")
	c := exec.Command("go", "build", "-tags", "hooktest", "-o", exe, "./cmd/simpleterm-hook")
	c.Dir = filepath.Join("..", "..")
	out, err := c.CombinedOutput()
	if err != nil {
		return "", fmt.Errorf("%w: %s", err, out)
	}
	return exe, nil
})

// ward is one home with one request.
type ward struct {
	t    *testing.T
	home string
	env  []string
	exe  string
	did  []string
	t0   time.Time
}

func (w *ward) say(f string, a ...any) {
	w.did = append(w.did, fmt.Sprintf("%5dms ", time.Since(w.t0).Milliseconds())+fmt.Sprintf(f, a...))
}

func (w *ward) start(agent string, in map[string]any) (*exec.Cmd, *bytes.Buffer) {
	b, _ := json.Marshal(in)
	c := exec.Command(w.exe, "hook", agent)
	c.Env, c.Dir, c.Stdin = w.env, w.home, bytes.NewReader(b)
	var out bytes.Buffer
	c.Stdout = &out
	if err := c.Start(); err != nil {
		w.t.Fatal(err)
	}
	return c, &out
}

func (w *ward) left(pre string) (fs []string) {
	es, _ := os.ReadDir(filepath.Join(w.home, ".simpleterm", "run"))
	for _, e := range es {
		if strings.HasPrefix(e.Name(), pre) && !strings.HasSuffix(e.Name(), ".lock") {
			fs = append(fs, e.Name())
		}
	}
	return fs
}

// killChild kills whoever carries the ends now.
func (w *ward) killChild() bool {
	s, err := sys.Read(filepath.Join(w.home, ".simpleterm", "run", "carry"))
	pid, ok := sys.Uint(strings.TrimSpace(s))
	return err == nil && ok && pid > 1 && syscall.Kill(int(pid), syscall.SIGKILL) == nil
}

func TestKilledAnywhere(t *testing.T) {
	exe, err := program()
	if err != nil {
		t.Fatal(err)
	}
	rounds, seed := 24, uint64(time.Now().UnixNano())
	if n, err := strconv.Atoi(os.Getenv("HOOK_ROUNDS")); err == nil {
		rounds = n
	}
	if n, err := strconv.ParseUint(os.Getenv("HOOK_SEED"), 10, 64); err == nil {
		seed = n
	}
	gate := make(chan struct{}, 8)
	for n := range rounds {
		s := seed + uint64(n)
		t.Run(strconv.FormatUint(s, 10), func(t *testing.T) {
			t.Parallel()
			gate <- struct{}{}
			defer func() { <-gate }()
			killedAnywhere(t, exe, rand.New(rand.NewPCG(s, 7)))
		})
	}
}

func killedAnywhere(t *testing.T, exe string, rnd *rand.Rand) {
	ms := func(most int) time.Duration { return time.Duration(rnd.IntN(most)) * time.Millisecond }
	w := &ward{t: t, home: t.TempDir(), exe: exe, t0: time.Now()}
	bell := wire.RandHex(32)
	s := newStation(t, rand.New(rand.NewPCG(rnd.Uint64(), 1)), bell)
	st := filepath.Join(w.home, ".simpleterm")
	if err := sys.MkPrivate(st, filepath.Join(st, "run"), filepath.Join(st, "links")); err != nil {
		t.Fatal(err)
	}
	wait := 3 + rnd.IntN(5)
	if err := os.WriteFile(filepath.Join(st, "agent-hook.conf"), []byte("relay_cooldown=0\ndone_delay=0\nclaude_wait="+strconv.Itoa(wait)+"\ncodex_wait="+strconv.Itoa(wait)+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	ids := []string{idR, idR2}[:1+rnd.IntN(2)]
	for _, id := range ids {
		linkFile(t, filepath.Join(st, "links"), id, s.URL, false)
	}
	w.env = []string{"HOME=" + w.home, "PATH=/usr/bin:/bin", "LANG=en_US.UTF-8", "TMPDIR=" + w.home, "SIMPLETERM_HOOK_TEST=1",
		"SIMPLETERM_HOOK_TEST_IDBIN=none", "SIMPLETERM_HOOK_TEST_RELAY_LEVEL=all", "SIMPLETERM_HOOK_TEST_SEEN=100",
		"SIMPLETERM_HOOK_TEST_NONCE=" + testNonce, "SIMPLETERM_HOOK_TEST_BELL=" + bell}
	agent := []string{"claude", "codex"}[rnd.IntN(2)]
	tool := map[string]any{"session_id": "s1", "turn_id": "t1", "cwd": "/w", "tool_name": "Bash", "tool_input": map[string]any{"command": "echo 1"}, "permission_mode": "default"}
	with := func(ev string, base map[string]any) map[string]any {
		m := map[string]any{"hook_event_name": ev}
		for k, v := range base {
			m[k] = v
		}
		return m
	}
	s.lossy = []float64{0, 0.1, 0.4}[rnd.IntN(3)]
	s.away = rnd.IntN(5) == 0
	s.shaky = s.away || s.lossy > 0.1
	over := make(chan struct{})
	var phones sync.WaitGroup
	var pressed []*press
	all := func(d time.Duration) time.Duration { return d + ms(wait*1000+1500) }
	w.say("%s waits %d s, %d links, loses %.1f, away %v", agent, wait, len(ids), s.lossy, s.away)

	hook, out := w.start(agent, with("PermissionRequest", tool))
	ended := make(chan struct{})
	go func() { _ = hook.Wait(); close(ended) }()
	kill := rnd.IntN(2) == 0
	killAt, back := time.After(all(0)), (<-chan time.Time)(nil)
	if s.away || rnd.IntN(4) == 0 {
		s.shaky, back = true, time.After(all(0))
	}
	pressAt := []<-chan time.Time{nil, nil}
	for k := range ids {
		if rnd.IntN(4) > 0 {
			pressAt[k] = time.After(all(0))
		}
	}
	killed, pressedAt := false, func(k int) {
		s.mu.Lock()
		rid := s.cards[ids[k]]
		s.mu.Unlock()
		if rid == "" {
			w.say("link %d shows nothing", k)
			return
		}
		p := &press{id: wire.RandHex(16), link: ids[k], rid: rid, decision: []string{"allow", "deny"}[rnd.IntN(2)]}
		pressed = append(pressed, p)
		w.say("link %d says %s %s", k, p.decision, p.id[:6])
		phones.Go(func() {
			for {
				if v := s.decide(p); v != "" {
					if p.state = v; slices.Contains([]string{"applied", "other", "terminal", "gone", "window"}, v) {
						return
					}
				}
				select {
				case <-over:
					return
				case <-time.After(150 * time.Millisecond):
				}
			}
		})
	}
	for run := true; run; {
		select {
		case <-ended:
			run = false
		case <-back:
			s.mu.Lock()
			s.away = !s.away
			w.say("away %v", s.away)
			s.mu.Unlock()
		case <-killAt:
			if kill {
				killed = hook.Process.Kill() == nil
				w.say("the hook is killed")
			}
		case <-pressAt[0]:
			pressedAt(0)
		case <-pressAt[1]:
			pressedAt(1)
		case <-time.After(time.Duration(wait+30) * time.Second):
			t.Fatalf("the hook goes on\n%s", strings.Join(w.did, "\n"))
		}
	}
	said := out.String()
	w.say("the hook ended: %q", said)
	decided := ""
	for _, d := range []string{"allow", "deny"} {
		if strings.Contains(said, "\"behavior\":\""+d+"\"") {
			decided = d
		}
	}
	if rnd.IntN(3) == 0 {
		time.Sleep(ms(1500))
		w.say("the child is killed: %v", w.killChild())
	}
	time.Sleep(ms(300))
	// The agent goes on: the tool ran, or the turn ends.
	next := []string{"PostToolUse", "Stop"}[rnd.IntN(2)]
	if decided == "deny" {
		next = "Stop"
	}
	h2, _ := w.start(agent, with(next, tool))
	_ = h2.Wait()
	w.say("%s", next)
	if rnd.IntN(3) == 0 {
		time.Sleep(ms(500))
		w.say("the child is killed: %v", w.killChild())
	}
	// Everything is well again, and the server lives on: another session's hooks run.
	s.mu.Lock()
	s.away, s.lossy = false, 0
	s.mu.Unlock()
	for end := time.Now().Add(60 * time.Second); len(w.left("rl.")) > 0 && time.Now().Before(end); time.Sleep(700 * time.Millisecond) {
		_ = os.Remove(filepath.Join(st, "run", "carry.at"))
		o, _ := w.start("claude", map[string]any{"hook_event_name": "PreToolUse", "session_id": "s2", "cwd": "/w", "tool_name": "Read"})
		_ = o.Wait()
	}
	time.Sleep(400 * time.Millisecond)
	close(over)
	phones.Wait()

	s.mu.Lock()
	defer s.mu.Unlock()
	bad := func(f string, a ...any) {
		t.Helper()
		log, _ := os.ReadFile(filepath.Join(st, "agent-hook.log"))
		t.Errorf("%s\n%s\nend %+v, cards %v, told %v, left %v\ncalls:\n%s\nlog:\n%s", fmt.Sprintf(f, a...), strings.Join(w.did, "\n"), s.end, s.cards, s.told,
			append(w.left("rl."), w.left("aw.")...), strings.Join(s.calls, "\n"), log)
	}
	t.Logf("TALLY agent=%s killed=%v decided=%q end=%s byID=%v pressed=%d shaky=%v used=%v", agent, killed, decided, s.end.Why, s.end.ID != "", len(pressed), s.shaky, slices.ContainsFunc(pressed, func(p *press) bool { return s.end.ID == p.id }))
	var used *press
	for _, p := range pressed {
		if s.end.Why == "applied" && s.end.ID == p.id {
			used = p
		}
	}
	switch {
	case len(w.left("rl.")) > 0 || len(w.left("aw.")) > 0:
		bad("something is still owed")
	case len(s.cards) > 0:
		bad("a phone still shows it")
	case !s.rang:
	case s.end.Why == "" || s.end.Why == "window":
		bad("no end")
	case decided != "" && (used == nil || used.decision != decided):
		bad("the agent got %s, the relay heard another end", decided)
	case s.end.Why == "applied" && used == nil:
		bad("applied, but by nothing that was pressed")
	case used != nil && decided == "" && !killed:
		bad("said to be used, and the agent did not get it")
	}
	for _, p := range pressed {
		want := s.end.Why
		if want == "applied" && p != used {
			want = "other"
		}
		if p.state != want && p.state != "window" {
			bad("%s heard %q, want %q", p.id[:6], p.state, want)
		}
		if p.written && used == nil && !killed && !s.shaky {
			bad("%s was there in time, and nobody read it", p.id[:6])
		}
	}
}
