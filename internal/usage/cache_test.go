package usage

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/AhMunGa/simpleterm-agent-hooks/internal/sys"
)

func home(t *testing.T) string {
	t.Helper()
	d := t.TempDir()
	t.Setenv("HOME", d)
	t.Setenv("USERPROFILE", d)
	for _, f := range folders {
		if f.env != "" {
			t.Setenv(f.env, "")
		}
	}
	return d
}

func win(id, pct string, at int64) Window {
	return Window{ID: id, Pct: pct, Min: 300, Reset: at + 5000, Src: "file", At: at}
}

func TestCacheKeepsTheNewer(t *testing.T) {
	c, a := CacheIn(home(t)), DefaultAccount("codex")
	if _, err := c.Answered(a, Report{Windows: []Window{{ID: "codex.primary", Pct: "50", Min: 300, Reset: 9000, Src: "ask", At: 2000}}, Plan: "plus"}, "ask", 2000, "0.170.0"); err != nil {
		t.Fatal(err)
	}
	// An older file says nothing new; a newer one does, for its own window.
	c.Seen(a, Report{Windows: []Window{win("codex.primary", "10", 1000)}})
	e, _ := c.Load(a)
	if len(e.Lims) != 1 || e.Lims[0].Pct != "50" || e.Src != "ask" || e.At != 2000 {
		t.Errorf("after an older file: %+v", e)
	}
	c.Seen(a, Report{Windows: []Window{win("codex.secondary", "7", 3000)}})
	e, _ = c.Load(a)
	if len(e.Lims) != 2 || e.At != 3000 || e.Src != "file" || e.Lims[0].At != 2000 || e.Lims[0].Src != "ask" || e.Lims[1].At != 0 {
		t.Errorf("after a newer file: %+v", e)
	}
	// A failed try keeps the values and their time.
	if e, _ = c.Failed(a, Timeout); e.At != 3000 || len(e.Lims) != 2 || e.Err == nil || *e.Err != Timeout || *e.Plan != "plus" || e.AgentVersion != "0.170.0" {
		t.Errorf("after a failure: %+v", e)
	}
	if e, _ = c.Answered(a, Report{}, "ask", 4000, ""); e.Err != nil || len(e.Lims) != 0 || e.Plan != nil {
		t.Errorf("after an answer without windows: %+v", e)
	}
}

// Stale: what an ask would mend (if/usage-ask#heal).
func TestCacheStale(t *testing.T) {
	c, a := CacheIn(home(t)), DefaultAccount("claude")
	const now = 1800000000
	if !c.Stale(a, now) {
		t.Error("no entry: not stale")
	}
	answer := func(ws ...Window) {
		t.Helper()
		if _, err := c.Answered(a, Report{Windows: ws}, "ask", now-60, ""); err != nil {
			t.Fatal(err)
		}
	}
	w := func(id string, reset int64) Window {
		return Window{ID: id, Pct: "10", Min: 300, Reset: reset, Src: "ask", At: now - 60}
	}
	answer(w("five_hour", now+60), w("seven_day", now-60))
	if c.Stale(a, now) {
		t.Error("a live window: stale")
	}
	if _, err := c.Failed(a, Timeout); err != nil || c.Stale(a, now) {
		t.Errorf("a live window that failed again: stale (%v)", err)
	}
	if _, err := c.Failed(a, Locked); err != nil || !c.Stale(a, now) {
		t.Errorf("login_locked: not stale (%v)", err)
	}
	answer(w("five_hour", now), w("seven_day", now-60))
	if !c.Stale(a, now) {
		t.Error("every window past its reset: not stale")
	}
	// Not started yet (no reset): it still says 0.
	answer(w("five_hour", 0))
	if c.Stale(a, now) {
		t.Error("a window not started: stale")
	}
	// An answer with no window: an ask would say the same.
	answer()
	if c.Stale(a, now) {
		t.Error("no window at all: stale")
	}
}

// Writers of one entry lose none of each other's windows, also when they all find the same lock
// left behind.
func TestCacheTogether(t *testing.T) {
	defer func(w time.Duration) { lockWait = w }(lockWait)
	lockWait = time.Minute // however slow the machine: no value is left out here
	c, a := CacheIn(home(t)), DefaultAccount("claude")
	if err := os.MkdirAll(c.Dir, 0o700); err != nil {
		t.Fatal(err)
	}
	// A lock left behind by a process that died.
	lock := c.file(a) + ".lk"
	if err := os.WriteFile(lock, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-time.Minute)
	if err := os.Chtimes(lock, old, old); err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	for n := range 8 {
		wg.Go(func() { c.Seen(a, Report{Windows: []Window{win(fmt.Sprintf("w%d", n), "1", int64(1000+n))}}) })
	}
	wg.Wait()
	if e, ok := c.Load(a); !ok || len(e.Lims) != 8 {
		t.Errorf("%d of 8 windows: %+v", len(e.Lims), e)
	}
	es, _ := os.ReadDir(c.Dir)
	if len(es) != 1 {
		t.Errorf("left behind: %v", es)
	}
}

// A writer that does not get the lock leaves its value out and the entry as it is.
func TestCacheBusy(t *testing.T) {
	defer func(w time.Duration) { lockWait = w }(lockWait)
	lockWait = 30 * time.Millisecond
	c, a := CacheIn(home(t)), DefaultAccount("claude")
	c.Seen(a, Report{Windows: []Window{win("w1", "1", 1000)}})
	unlock, err := sys.Lock(c.file(a)+".lk", 0)
	if err != nil {
		t.Fatal(err)
	}
	was, _ := os.ReadFile(c.file(a))
	if _, err := c.Answered(a, Report{Windows: []Window{win("w1", "2", 2000)}}, "ask", 2000, ""); !errors.Is(err, sys.ErrBusy) {
		t.Errorf("a held lock: %v", err)
	}
	if b, _ := os.ReadFile(c.file(a)); string(b) != string(was) {
		t.Errorf("written without the lock: %s", b)
	}
	unlock()
	if _, err := c.Answered(a, Report{Windows: []Window{win("w1", "2", 2000)}}, "ask", 2000, ""); err != nil {
		t.Error(err)
	}
}

func TestCacheFileNotOurs(t *testing.T) {
	c, a := CacheIn(home(t)), DefaultAccount("grok")
	for _, s := range []string{"", "not json", `{"v":2,"at":1}`, strings.Repeat(" ", 70000) + `{"v":1}`} {
		if err := os.MkdirAll(c.Dir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(c.file(a), []byte(s), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, ok := c.Load(a); ok {
			t.Errorf("%.20q is taken for an entry", s)
		}
		if rows := c.Read("all", 1000); len(rows) != 0 {
			t.Errorf("%.20q is listed: %+v", s, rows)
		}
	}
}

func TestReadLeavesOut(t *testing.T) {
	h := home(t)
	c := CacheIn(h)
	a := Account{Agent: "claude", Dir: filepath.Join(h, "other"), Var: "CLAUDE_CONFIG_DIR"}
	if _, err := c.Answered(a, Report{Windows: []Window{{ID: "five_hour", Pct: "90", Min: 300, Reset: 1500, Src: "ask", At: 1000},
		{ID: "seven_day", Pct: "5", Min: 10080, Reset: 9000, Src: "ask", At: 1000}}}, "ask", 1000, ""); err != nil {
		t.Fatal(err)
	}
	rows := c.Read("claude", 2000)
	if len(rows) != 1 || len(rows[0].Lims) != 1 || rows[0].Lims[0].ID != "seven_day" || rows[0].Cfg == nil || rows[0].Cfg.Path != a.Dir || rows[0].CfgHash != a.Hash() {
		t.Errorf("got %+v", rows)
	}
	if rows := c.Read("codex", 2000); len(rows) != 0 {
		t.Errorf("codex: %+v", rows)
	}
}

func TestAnswerSize(t *testing.T) {
	var rows []Row
	for n := range 12 {
		e := Entry{V: 1, At: int64(1000 - n)}
		for k := range 6 {
			e.Lims = append(e.Lims, item{ID: fmt.Sprintf("window-%d", k), Pct: "12.5", Min: 300, Reset: 1793232000})
		}
		rows = append(rows, Row{"claude", fmt.Sprintf("%016x", n), e})
	}
	open := []Session{}
	for n := range 64 {
		open = append(open, NewSession(DefaultAccount("grok"), fmt.Sprint("session-", n)))
	}
	for _, c := range []struct{ rows, open int }{{12, 64}, {2, 64}, {0, 0}, {1, 1}} {
		s := Answer(rows[:c.rows:c.rows], open[:c.open:c.open])
		var got struct {
			V        int
			Accounts []Row
			Sessions []Session
		}
		if err := json.Unmarshal([]byte(s), &got); err != nil || got.V != 1 || len(s) >= maxAnswer {
			t.Fatalf("%d bytes: %v", len(s), err)
		}
		if c.rows > 0 && (len(got.Accounts) == 0 || got.Accounts[0].At != 1000) {
			t.Errorf("%+v: the newest account is missing", c)
		}
		if c.rows == 2 && (len(got.Accounts) != 2 || len(got.Sessions) == 0 || got.Sessions[0].Sid != "session-0") {
			t.Errorf("%+v: %d accounts, %d sessions", c, len(got.Accounts), len(got.Sessions))
		}
	}
}
