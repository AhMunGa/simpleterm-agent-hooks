package hook

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/AhMunGa/simpleterm-agent-hooks/internal/jsonx"
	"github.com/AhMunGa/simpleterm-agent-hooks/internal/sys"
)

// A turn of Codex' /goal begins with no hook, after a Stop that wrote that the session rests: its watch says that it works, for
// a line that was written long ago is past what is read of a record's end.
func TestGoalWorksOn(t *testing.T) {
	line := func(kind, turn string, s int) string {
		return `{"timestamp":"` + time.Unix(1793232000-int64(s), 0).UTC().Format("2006-01-02T15:04:05.000Z") + `","type":"event_msg","payload":{"type":"` + kind +
			`","turn_id":"` + turn + "\"}}\n"
	}
	h := seatRun(t)
	t.Setenv("SIMPLETERM_HOOK_TEST", "1")
	seatProcs(t, func(int) string { return "codex" }, func() int { return 0 })
	h.Agent, h.App, h.Sid, h.RawSid, h.Al.Sid, h.Tid, h.Links = "codex", "codex", "s1", "s1", "s1", "t1", nil
	f := filepath.Join(t.TempDir(), "rollout.jsonl")
	putFile(t, f, line("task_started", "t1", 3100))
	h.TPath = jsonx.Esc(f)
	putFile(t, h.run("s1.stops"), "r1\n")
	putFile(t, h.run("s1.goal"), "")
	over := make(chan bool)
	w := *h
	go func() {
		w.stopWatch(&Job{Kind: "stops", A: []string{f, "0", "r1", "0"}, N: int64(os.Getpid())})
		over <- true
	}()
	rec := filepath.Join(h.StDir, "sessions", "codex", "s1.json")
	putFile(t, rec, `{"v":1,"sid":"s1","tpath":"`+jsonx.Esc(f)+`","state":"idle","last_at":`+itoa(h.Now-3001)+"}")
	add, err := os.OpenFile(f, os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = add.WriteString(line("task_complete", "t1", 3001) + line("task_started", "t2", 3000) +
		strings.Repeat(`{"type":"response_item","payload":{"type":"function_call_output","output":"`+strings.Repeat("x", 1000)+"\"}}\n", 300))
	for end := time.Now().Add(10 * time.Second); time.Now().Before(end); time.Sleep(50 * time.Millisecond) {
		if s, _ := sys.Head(rec, 4096); strings.Contains(s, `"running"`) {
			break
		}
	}
	l := *h
	l.App, l.Al.Sid = "", ""
	putSeat(&l, seat{agent: "codex", sid: "s1", pid: 7, seen: h.Now, began: "terminal", marker: "-"})
	if got := strings.Join(l.live(), ", "); strings.Contains(got, " idle") || got == "" {
		t.Errorf("%q while it works", got)
	}
	_ = os.Remove(h.run("s1.goal"))
	_, _ = add.WriteString(line("task_complete", "t2", 0))
	_ = add.Close()
	select {
	case <-over:
	case <-time.After(10 * time.Second):
		t.Error("the watch goes on after the last turn")
	}
}

// Lines of a record that were written late: what stopped the turn before is not this turn's.
func TestStopsOfThisTurn(t *testing.T) {
	const at = 1793232000000
	cop := func(kind string, ms int64, more string) string {
		return `{"type":"` + kind + `","data":{}` + more + `,"timestamp":"` + time.UnixMilli(ms).UTC().Format("2006-01-02T15:04:05.000Z") + `"}`
	}
	agyLine := func(kind, status string) string { return `{"type":"` + kind + `","status":"` + status + `"}` }
	for _, c := range []struct {
		name  string
		a     stopper
		lines []string
		want  bool
	}{
		{"copilot is stopped", copilot{}, []string{cop("user.message", at+100, ""), cop("abort", at+5000, "")}, true},
		{"copilot's stop of the turn before", copilot{}, []string{cop("abort", at-10, "")}, false},
		{"copilot's stop of the turn before, its clock is late", copilot{}, []string{cop("abort", at+10, ""), cop("user.message", at+20, "")}, false},
		{"copilot's sub-agent is stopped", copilot{}, []string{cop("abort", at+5000, `,"agentId":"a1"`)}, false},
		{"copilot was given a word like it", copilot{}, []string{strings.Replace(cop("tool.execution_start", at+5000, ""), `"data":{}`, `"data":{"arguments":{"type":"abort"}}`, 1)}, false},
		{"antigravity is stopped", agy{}, []string{agyLine("USER_INPUT", "DONE"), agyLine("GENERIC", "CANCELED")}, true},
		{"antigravity's stop of the turn before", agy{}, []string{agyLine("GENERIC", "CANCELED"), agyLine("USER_INPUT", "DONE")}, false},
	} {
		says, stopped := c.a.stops(seatRun(t), at), false
		for _, l := range c.lines {
			switch says(l) {
			case turnBegan:
				stopped = false
			case turnStopped:
				stopped = true
			}
		}
		if stopped != c.want {
			t.Errorf("%s: %v", c.name, stopped)
		}
	}
}

// A goal's turn that began and ended between two looks: its own Stop wrote that the session rests, and that stays.
func TestShortGoalTurn(t *testing.T) {
	line := func(kind, turn string) string {
		return `{"type":"event_msg","payload":{"type":"` + kind + `","turn_id":"` + turn + "\"}}\n"
	}
	h := seatRun(t)
	t.Setenv("SIMPLETERM_HOOK_TEST", "1")
	seatProcs(t, func(int) string { return "codex" }, func() int { return 0 })
	h.Agent, h.App, h.Sid, h.RawSid, h.Al.Sid, h.Tid, h.Links = "codex", "codex", "s1", "s1", "s1", "t1", nil
	f := filepath.Join(t.TempDir(), "rollout.jsonl")
	putFile(t, f, line("task_started", "t1")+line("task_complete", "t1")+line("task_started", "t2")+line("task_complete", "t2"))
	putFile(t, h.run("s1.stops"), "r1\n")
	rec := filepath.Join(h.StDir, "sessions", "codex", "s1.json")
	putFile(t, rec, `{"v":1,"sid":"s1","state":"idle","last_at":`+itoa(h.Now)+"}")
	h.stopWatch(&Job{Kind: "stops", A: []string{f, "0", "r1", "0"}, N: int64(os.Getpid())})
	if s, _ := sys.Head(rec, 4096); !strings.Contains(s, `"idle"`) {
		t.Errorf("%s", s)
	}
}

// Where the agent's process is not known its watch ends with the record's quiet, and one that lasts looks less often.
func TestWatchEnds(t *testing.T) {
	h := seatRun(t)
	t.Setenv("SIMPLETERM_HOOK_TEST", "1")
	t.Setenv("SIMPLETERM_HOOK_TEST_STOPS_QUIET", "0.5")
	h.Agent, h.Sid = "agy", "s1"
	f := filepath.Join(t.TempDir(), "r.jsonl")
	putFile(t, f, "")
	putFile(t, h.run("s1.stops"), "r1\n")
	start := time.Now()
	h.stopWatch(&Job{Kind: "stops", A: []string{f, "0", "r1", "0"}})
	if d := time.Since(start); d > 10*time.Second {
		t.Errorf("it took %s", d)
	}
	if a, b := pace(time.Now()), pace(time.Now().Add(-11*time.Minute)); a != time.Second || b != 5*time.Second {
		t.Errorf("%s, then %s", a, b)
	}
}
