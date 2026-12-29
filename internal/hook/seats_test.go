package hook

import (
	"cmp"
	"fmt"
	"math/rand/v2"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/AhMunGa/simpleterm-agent-hooks/internal/jsonx"
	"github.com/AhMunGa/simpleterm-agent-hooks/internal/relay"
	"github.com/AhMunGa/simpleterm-agent-hooks/internal/sys"
	"github.com/AhMunGa/simpleterm-agent-hooks/internal/tabid"
)

const testRid = "0123456789abcdef"

// Who may alert (seats.go): what the hook keeps of each session, whom it counts, and that an approval
// of one that lives is not lost to one that does not.

// putSeat writes what this host keeps of a session.
func putSeat(h *Hook, s seat) {
	name := seatName(s.agent, s.sid)
	pid := s.pid
	if pid == 0 {
		pid = -s.server
	}
	_ = sys.Write(h.run(liveName(s.agent, s.sid, s.pid)), strings.Join([]string{itoa(s.seen), itoa(int64(pid)), s.agent, s.sid, cmp.Or(s.began, "-"), cmp.Or(s.role, "-"), s.marker}, " ")+"\n")
	if s.at > 0 {
		_ = sys.Write(h.run("spoke."+name), itoa(s.at)+" "+itoa(int64(s.sign))+"\n")
	}
}

// seatProcs has pids run the agents that at says, and this session's agent be own().
func seatProcs(t *testing.T, at func(pid int) string, own func() int) {
	t.Helper()
	runs, process, server := agentRuns, agentProcess, agentServer
	t.Cleanup(func() { agentRuns, agentProcess, agentServer = runs, process, server })
	agentServer = func(*Hook) int { return 0 }
	agentRuns = func(_ *Hook, agent string, pid int) bool { return at(pid) == agent }
	agentProcess = func(*Hook) int { return own() }
	t.Setenv("SIMPLETERM_HOOK_TEST_RELAY_LEVEL", "")
}

func seatRun(t *testing.T) *Hook {
	t.Helper()
	h := costRun(t)
	h.App, h.Now = "claude-code", 1793232000
	return h
}

func seatLevel(h *Hook) string {
	h.alertLevel(false, false, false)
	return h.level()
}

// Another session counts where it is known to live, picked or not. s1 was spoken to before it and before two more.
func TestPlaceTaken(t *testing.T) {
	at := func(pid int) string { return map[int]string{41: "antigravity", 42: "codex", 43: "codex"}[pid] }
	for _, c := range []struct {
		name  string
		s     seat // of the other one
		taken bool
	}{
		{"its agent runs", seat{agent: "antigravity", pid: 41}, true},
		{"its agent runs, and told nothing for a week", seat{agent: "antigravity", pid: 41, seen: -7 * 86400}, true},
		{"its agent is gone", seat{agent: "antigravity", pid: 44}, false},
		{"another program has its number", seat{agent: "antigravity", pid: 42}, false},
		{"none of its own, heard just now", seat{agent: "opencode"}, true},
		{"none of its own, heard an hour ago", seat{agent: "opencode", seen: -3600}, false}, // (picked: for a day, TestQuietPick)
		{"none of its own, and the clock was ahead", seat{agent: "opencode", seen: 40 * 86400}, false},
	} {
		for _, chosen := range []bool{false, true} {
			if chosen && c.s.seen == -3600 {
				continue
			}
			t.Run(fmt.Sprintf("%s, chosen %v", c.name, chosen), func(t *testing.T) {
				h, s := seatRun(t), c.s
				seatProcs(t, at, func() int { return 0 })
				text := "v=1\n"
				if chosen {
					text += s.agent + "\ts2\ttmux %3\tneeds-reply\t6\t5\n"
				}
				costAlerts(t, h, text)
				for pid := 42; pid < 44; pid++ {
					putSeat(h, seat{agent: "codex", sid: "c" + strconv.Itoa(pid), pid: pid, marker: "-", seen: h.Now, at: h.Now - 10, sign: tabid.Person})
				}
				putSeat(h, seat{agent: "claude-code", sid: "s1", marker: "-", seen: h.Now, at: h.Now - 60, sign: tabid.Person})
				s.sid, s.marker, s.seen, s.at, s.sign = "s2", "tmux %3", h.Now+s.seen, h.Now-30, tabid.Person
				putSeat(h, s)
				if got := seatLevel(h); (got == "none") != c.taken {
					t.Errorf("s1 at %s", got)
				}
				if got := bellTexts(h.bells()); chosen && !slices.Contains(got, s.agent+" s2 needs-reply 5 "+map[bool]string{true: itoa(h.Now-30) + " " + h.seatID(s.agent+".s2") + " tmux %3", false: "0 -"}[c.taken]) {
					t.Errorf("bells %q", got)
				}
			})
		}
	}
}

// Each says when it was picked, its number for the relays and where it runs, for the app, in the order in which they have
// seats; the relays hear of the first three. What the user picked wakes a session marked as another's worker.
func TestBells(t *testing.T) {
	h := seatRun(t)
	seatProcs(t, func(pid int) string { return "codex" }, func() int { return 0 })
	costAlerts(t, h, "v=1\nclaude-code\ts1\t-\tall\t7\t5\ncodex\t-\ttab x\tneeds-reply\t8\ncodex\toff\t-\tnone\t9\n")
	now := h.Now
	putSeat(h, seat{agent: "claude-code", sid: "s1", marker: "tmux %1 work", seen: now})
	for _, s := range []seat{
		{agent: "codex", sid: "s7", pid: 7, marker: "tmux %3 work", seen: now - 9, at: now - 60},
		// Its line names the pane alone: one session, not two.
		{agent: "codex", sid: "s8", pid: 8, marker: "tab x", seen: now, at: now},
		// s7 in the process it had before, and one whose pane is s7's by now.
		{agent: "codex", sid: "s7", pid: 6, marker: "tmux %2 work", seen: now - 10, at: now - 60},
		{agent: "opencode", sid: "s5", marker: "tmux %3 work", seen: now - 20, at: now - 70},
		{agent: "codex", sid: "off", pid: 9, marker: "-", seen: now, at: now},
	} {
		s.sign = tabid.Person
		putSeat(h, s)
	}
	h.alertLevel(false, false, false)
	id := func(name string) string { return h.seatID(name) }
	// (s5, which nobody picked, is the fourth.)
	want := "codex s8 needs-reply 8 " + itoa(now) + " " + id("codex.s8") + " tab x, claude-code s1 all 5 0 " + id("claude-code.s1") + " tmux %1 work, codex s7 needs-reply 0 " +
		itoa(now-60) + " " + id("codex.s7") + " tmux %3 work"
	if got := strings.Join(bellTexts(h.bells()), ", "); got != want {
		t.Errorf("%s\nwant %s", got, want)
	}
	s := h.seats()
	if s == nil || s.Host != h.hostID() || len(s.Seats) != 3 || s.Seats[0].ID != id("codex.s8") || s.Seats[1] != (relay.Seat{ID: id("claude-code.s1"), Chosen: 5, Ago: s.Seats[1].Ago}) ||
		s.Seats[2].ID != id("codex.s7") || s.Seats[2].Chosen != 0 || s.Seats[2].Ago < 60 {
		t.Errorf("the relays hear %+v", s)
	}
	for line, want := range map[string]bool{"s1\t-\tneeds-reply\t7\t5": true, "s1\t-\tnone\t7\t5": false, "s2\t-\tall\t7": false} {
		costAlerts(t, h, "v=1\nclaude-code\t"+line+"\n")
		if got := h.belled(); got != want {
			t.Errorf("%s: %v", line, got)
		}
	}
}

// A host where a hundred sessions live tells of three, and of every picked one: each state carries the list.
func TestBellsOfAHundred(t *testing.T) {
	h := seatRun(t)
	seatProcs(t, func(int) string { return "codex" }, func() int { return 0 })
	text := "v=1\n"
	for i := range 100 {
		sid := "s" + strconv.Itoa(i+2)
		putSeat(h, seat{agent: "codex", sid: sid, pid: i + 2, marker: "-", seen: h.Now, at: h.Now - int64(i), sign: tabid.Person})
		if i%20 == 7 {
			text += "codex\t" + sid + "\t-\tneeds-reply\t5\t" + strconv.Itoa(1000-i) + "\n"
		}
	}
	for picked, want := range map[bool]string{false: "s2 s3 s4", true: "s9 s29 s49 s69 s89"} {
		if picked {
			costAlerts(t, h, text)
		}
		h.alertLevel(false, false, false)
		var got []string
		for _, b := range h.bells() {
			got = append(got, b.Sid)
		}
		if strings.Join(got, " ") != want {
			t.Errorf("picked %v: %q", picked, got)
		}
		costAlerts(t, h, "v=1\n")
	}
}

// A session picked just now is told of before a month of lines of sessions that are gone.
func TestBellsOfAMonth(t *testing.T) {
	h := seatRun(t)
	seatProcs(t, func(int) string { return "codex" }, func() int { return 0 })
	text := "v=1\n"
	for i := range 150 {
		text += fmt.Sprintf("codex\tgone%d\ttab %d\tneeds-reply\t5\t%d\n", i, i, 1000+i)
	}
	costAlerts(t, h, text+"codex\ts2\t-\tneeds-reply\t5\t900\n")
	putSeat(h, seat{agent: "codex", sid: "s2", pid: 7, marker: "-", seen: h.Now})
	h.alertLevel(false, false, false)
	got := bellTexts(h.bells())
	if len(got) != maxBells || got[0] != "codex s2 needs-reply 900 0 "+h.seatID("codex.s2") || got[1] != "codex gone149 needs-reply 1149 0 -" {
		t.Errorf("%d: %q ...", len(got), got[:2])
	}
}

// One that its own line names, by its id, and another line by the pane it runs in now, has one place.
func TestTwoLinesOnePlace(t *testing.T) {
	h := seatRun(t)
	seatProcs(t, func(int) string { return "codex" }, func() int { return 0 })
	costAlerts(t, h, "v=1\ncodex\ts3\t-\tneeds-reply\t7\ncodex\ts2\ttmux %1 a\tneeds-reply\t5\ncodex\t-\ttmux %2 a\tneeds-reply\t6\n")
	putSeat(h, seat{agent: "codex", sid: "s3", pid: 8, marker: "-", seen: h.Now})
	putSeat(h, seat{agent: "codex", sid: "s2", pid: 7, marker: "tmux %2 a", seen: h.Now})
	putSeat(h, seat{agent: "claude-code", sid: "s1", marker: "-", seen: h.Now, at: h.Now, sign: tabid.Person})
	if got := seatLevel(h); got != "needs-reply" {
		t.Errorf("s1 at %s: %q", got, bellTexts(h.bells()))
	}
}

// The user sits at a conversation that leads eight others, in panes behind it, which a program prompts all day; the app was not
// opened for days. The lead keeps its seat and none of the eight takes one: a worker's question rings no phone (the user's
// decision, AhMunGa/simple-term#2246).
func TestLeadAndWorkers(t *testing.T) {
	if sys.Windows {
		t.Skip("herdr's stand-in is a shell script")
	}
	bin := t.TempDir()
	const front = "#!/bin/sh\n[ \"$3\" = w1:lead ] && f=true || f=false\necho '{\"result\":{\"pane\":{\"focused\":'$f'}}}'\n"
	if err := os.WriteFile(filepath.Join(bin, "herdr"), []byte(front), 0o700); err != nil {
		t.Fatal(err)
	}
	for bell, want := range map[bool]string{false: "needs-reply", true: "all"} {
		h, pid := seatRun(t), 0
		t.Setenv("SIMPLETERM_HOOK_TEST", "1")
		t.Setenv("SIMPLETERM_HOOK_TEST_IDBIN", bin)
		seatProcs(t, func(int) string { return "claude-code" }, func() int { return pid })
		if bell {
			costAlerts(t, h, "v=1\nclaude-code\tlead\t-\tall\t5\t"+itoa(h.Now-3*86400)+"\n")
		}
		as := func(k int) *Hook {
			sid := "lead"
			if k > 0 {
				sid = "w" + strconv.Itoa(k)
			}
			c := *h
			c.RawSid, c.Sid, c.Al.Sid, c.Al.Mk = sid, sid, sid, "herdr w1:"+sid
			c.Tab, c.Began, c.BeganSign = &tabid.Tab{Mux: "herdr", Pane: "w1:" + sid}, true, tabid.Untold
			pid = 100 + k
			return &c
		}
		for range 3 { // rounds of a day: the lead first, so each worker's prompt is later than its last
			for k := range 9 {
				h.Now += 1800
				c := as(k)
				c.placeSeen(true)
				c.spokenTo(tabid.Person)
			}
		}
		for k := range 9 {
			w := want
			if k > 0 {
				w = "none"
			}
			if got := seatLevel(as(k)); got != w {
				t.Errorf("bell %v: number %d (0: the lead) at %s, want %s", bell, k, got, w)
			}
		}
	}
}

// What the user wrote in the app counts, whatever way it took: by the session's id, also before its first hook event, or by
// where it runs.
func TestWrote(t *testing.T) {
	h := seatRun(t)
	seatProcs(t, func(int) string { return "codex" }, func() int { return 0 })
	putSeat(h, seat{agent: "codex", sid: "s2", pid: 7, marker: "tmux %2 a", seen: h.Now})
	Wrote([]AlertSet{{Agent: "codex", Sid: "-", Marker: "tmux %2 a"}, {Agent: "codex", Sid: "-", Marker: "tmux %9 a"}, {Agent: "claude-code", Sid: "s1", Marker: "-"}})
	h.alertLevel(false, false, false)
	for _, name := range []string{"codex.s2", "claude-code.s1"} {
		if at, sign := h.spoken(name); at == 0 || sign != tabid.Person {
			t.Errorf("%s: %d %d", name, at, sign)
		}
	}
	if fs, _ := filepath.Glob(h.run("spoke.*")); len(fs) != 2 {
		t.Errorf("%q", fs)
	}
	if bs := h.bells(); len(bs) != 2 || bs[0].Sid != "s1" || bs[1].Sid != "s2" {
		t.Errorf("the last one first: %q", bellTexts(bs))
	}
}

// Two conversations of one process write in turn: what the other told between does not take the place of
// the one that asks; nor does its own end leave it one.
func TestAsksBesideAnother(t *testing.T) {
	h := seatRun(t)
	h.Began, h.BeganSign = true, tabid.Person
	seatProcs(t, func(int) string { return "claude-code" }, func() int { return 7 })
	as := func(sid, event string) *Hook {
		k := *h
		k.RawSid, k.Sid, k.Al.Sid, k.Ev, k.T0 = sid, sid, sid, usualEvents[event], time.Now().Add(time.Minute)
		return &k
	}
	for _, sid := range []string{"s1", "s2"} {
		k := as(sid, "UserPromptSubmit")
		k.placeSeen(true)
		k.spokenTo(tabid.Person)
	}
	for _, sid := range []string{"s1", "s2"} {
		k, other := as(sid, "PermissionRequest"), as(map[string]string{"s1": "s2", "s2": "s1"}[sid], "PostToolUse")
		k.placeSeen(false)
		other.placeSeen(false)
		if got := seatLevel(k); got != "needs-reply" {
			t.Errorf("%s asks at %s", sid, got)
		}
	}
	k := as("s1", "SessionEnd")
	k.placeLeft()
	if got := seatLevel(k); got != "none" {
		t.Errorf("it ended, and has its place: %s", got)
	}
}

// As a session ends it is told of neither as one that alerts nor as one that lives.
func TestEndedIsGone(t *testing.T) {
	h := seatRun(t)
	h.Began, h.BeganSign, h.Al.Sid, h.Ev, h.T0 = true, tabid.Person, h.RawSid, evPrompt, time.Now().Add(time.Minute)
	seatProcs(t, func(int) string { return "claude-code" }, func() int { return 7 })
	h.placeSeen(true)
	h.spokenTo(tabid.Person)
	h.alertLevel(false, false, false)
	if bells, live := h.bells(), h.live(); len(bells) != 1 || len(live) != 1 {
		t.Fatalf("before its end: %q, %q", bellTexts(bells), live)
	}
	h.Ev = evEnd
	h.placeLeft()
	h.alertLevel(false, false, false)
	if bells, live := h.bells(), h.live(); len(bells) != 0 || len(live) != 0 {
		t.Errorf("at its end: %q, %q", bellTexts(bells), live)
	}
}

// A run of one prompt is no conversation: it is not among those that live, and has no record. One whose
// prompts a program writes lives, and has no record.
func TestNobodyTalks(t *testing.T) {
	was := origin
	t.Cleanup(func() { origin = was })
	for _, c := range []struct {
		o              tabid.Origin
		lives, records bool
	}{
		{tabid.Origin{}, true, true}, {tabid.Origin{Headless: true}, false, false}, {tabid.Origin{Driven: true}, true, false},
	} {
		h := seatRun(t)
		origin = func(*Hook) tabid.Origin { return c.o }
		seatProcs(t, func(int) string { return "claude-code" }, func() int { return 7 })
		h.Began, h.BeganAt, h.Ev, h.Prompt = true, "terminal", evPrompt, "go on"
		h.placeSeen(true)
		h.sessTurn("running", h.Prompt)
		h.App, h.Al.Sid = "", ""
		recs, _ := filepath.Glob(filepath.Join(h.StDir, "sessions", "*", "*"))
		if got := len(h.live()) > 0; got != c.lives || (len(recs) > 0) != c.records {
			t.Errorf("%+v: it lives: %v, records %q", c.o, got, recs)
		}
	}
}

// What state tells of the sessions that live: whose, where they began and where they run, and nothing
// of one that is over.
func TestLive(t *testing.T) {
	h := seatRun(t)
	seatProcs(t, func(pid int) string { return map[int]string{7: "codex", 8: "claude-code"}[pid] }, func() int { return 0 })
	h.App, h.Al.Sid = "", ""
	for _, s := range []seat{
		{agent: "codex", sid: "s1", pid: 7, began: "terminal", marker: "-", at: h.Now - 9},
		{agent: "claude-code", sid: "s2", pid: 8, marker: "tmux %3 work", at: h.Now - 5},
		{agent: "claude-code", sid: "gone", pid: 9, began: "ssh", marker: "-", at: h.Now},
		{agent: "opencode", sid: "ses_3", marker: "-", at: h.Now - 20},
		{agent: "opencode", sid: "ses_old", seen: -heardFor, marker: "-", at: h.Now - 1},
	} {
		s.seen += h.Now
		s.sign = tabid.Person
		putSeat(h, s)
	}
	want := "claude-code s2 - - - tmux %3 work, codex s1 - terminal - -, opencode ses_3 - - - -"
	if got := strings.Join(h.live(), ", "); got != want {
		t.Errorf("%s\nwant %s", got, want)
	}
	for i := range maxLive {
		putSeat(h, seat{agent: "opencode", sid: "ses_n" + strconv.Itoa(i), seen: h.Now, marker: "-"})
	}
	if n := len(h.live()); n != maxLive {
		t.Errorf("%d of them", n)
	}
}

// What a session does now, also where no app was there to hear of it: a request that stands in it, and
// what its agent's own record says of a turn that ended with no hook.
func TestDoing(t *testing.T) {
	const claudeSays = `{"sessionId":"s1","status":"%s","waitingFor":"%s","statusUpdatedAt":1793231965237}`
	line := func(kind string) string {
		return `{"type":"event_msg","payload":{"type":"` + kind + `","turn_id":"t1"}}` + "\n"
	}
	ago := func(kind string, s int) string { // (seatRun's now is 1793232000)
		return `{"timestamp":"` + time.Unix(1793232000-int64(s), 0).UTC().Format("2006-01-02T15:04:05.000Z") + `","type":"event_msg","payload":{"type":"` + kind + "\"}}\n"
	}
	for _, c := range []struct {
		name, agent, record string
		asks                bool
		want                string
		rest                int64 // the hooks heard its turn end so many seconds ago
	}{
		{"claude asks", "claude-code", fmt.Sprintf(claudeSays, "waiting", "permission prompt"), false, "waiting+35", 0},
		{"claude has a question", "claude-code", fmt.Sprintf(claudeSays, "waiting", "input needed"), false, "waiting+35", 0},
		{"claude has a menu open", "claude-code", fmt.Sprintf(claudeSays, "waiting", "dialog open"), false, "-", 0},
		{"claude works, its request was answered", "claude-code", fmt.Sprintf(claudeSays, "busy", ""), true, "running+35", 0},
		{"claude rests after Esc in the window", "claude-code", fmt.Sprintf(claudeSays, "idle", ""), true, "idle+35", 0},
		{"another session is in claude's process", "claude-code", strings.Replace(fmt.Sprintf(claudeSays, "busy", ""), "s1", "s2", 1), true, "waiting+60", 0},
		{"codex asks", "codex", line("task_started"), true, "waiting+60", 0},
		{"codex works", "codex", line("task_started"), false, "running", 0},
		{"codex rests after Esc in the window", "codex", line("task_started") + line("turn_aborted"), true, "idle", 0},
		{"codex asks in the turn after it", "codex", line("turn_aborted") + line("task_started"), true, "waiting+60", 0},
		{"antigravity rests after Esc in the window", "antigravity", `{"type":"USER_INPUT","status":"DONE"}` + "\n" + `{"type":"PLANNER_RESPONSE","status":"DONE"}` + "\n" + `{"type":"GENERIC","status":"CANCELED"}` + "\n", false, "idle", 0},
		{"antigravity goes on after a step that was cancelled", "antigravity", `{"type":"GENERIC","status":"CANCELED"}` + "\n" + `{"type":"PLANNER_RESPONSE","status":"DONE"}` + "\n", false, "-", 0},
		{"codex has no record", "codex", "", false, "-", 0},
		{"copilot asks", "copilot-cli", line("user.message"), true, "waiting+60", 0},
		{"copilot rests after Esc in the window", "copilot-cli", line("user.message") + line("abort") + line("permission.completed"), true, "idle", 0},
		{"grok asks", "grok-build", "", true, "waiting+60", 0},
		{"opencode tells nothing", "opencode", "", false, "-", 0},
		{"codex rests", "codex", ago("task_started", 50) + ago("task_complete", 20), false, "idle+20", 20},
		{"codex failed, and no hook told its end", "codex", ago("task_started", 50) + ago("task_complete", 20), false, "idle+20", 0},
		{"codex was stopped", "codex", ago("task_started", 50) + ago("turn_aborted", 20), false, "idle+20", 0},
		{"codex began a goal's next turn, with no hook", "codex", ago("task_complete", 20) + ago("task_started", 20), false, "running+20", 20},
		{"copilot rests", "copilot-cli", ago("user.message", 50), false, "idle+20", 20},
		{"copilot goes on with the next prompt", "copilot-cli", ago("user.message", 10), false, "running+10", 20},
		{"copilot has a prompt whose end no hook could tell", "copilot-cli", ago("user.message", 10), false, "-", 0},
		{"antigravity rests", "antigravity", `{"type":"PLANNER_RESPONSE","status":"DONE"}` + "\n", false, "idle+20", 20},
		{"grok rests", "grok-build", "", false, "idle+20", 20},
		{"opencode rests", "opencode", "", false, "idle+20", 20},
		{"a request stands in one that rests", "opencode", "", true, "waiting+60", 20},
		{"claude works, though its record rests", "claude-code", fmt.Sprintf(claudeSays, "busy", ""), false, "running+35", 20},
	} {
		t.Run(c.name, func(t *testing.T) {
			h := seatRun(t)
			seatProcs(t, func(int) string { return c.agent }, func() int { return 0 })
			t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
			name, _ := byApp(c.agent)
			h.Agent, h.AwSid, h.AwWho, h.Links = name, "s1", "m", nil
			if c.asks {
				h.Tool = "Bash"
				h.ask(byForm, name+"_perm")
				h.wait("permission", "shared")
				fs, _ := filepath.Glob(h.run("aw." + name + ".s1.m.*"))
				if len(fs) != 1 {
					t.Fatalf("%d records of the request", len(fs))
				}
				at := time.Unix(h.Now-60, 0)
				_ = os.Chtimes(fs[0], at, at)
			}
			tpath := ""
			switch f := filepath.Join(t.TempDir(), "rollout.jsonl"); c.agent {
			case "claude-code":
				putFile(t, filepath.Join(os.Getenv("CLAUDE_CONFIG_DIR"), "sessions", "7.json"), c.record)
			case "copilot-cli":
				t.Setenv("COPILOT_HOME", filepath.Dir(f))
				putFile(t, filepath.Join(filepath.Dir(f), "session-state", "s1", "events.jsonl"), c.record)
			case "codex", "antigravity":
				putFile(t, f, c.record)
				tpath = `,"tpath":"` + jsonx.Esc(f) + `"`
			}
			if c.rest > 0 {
				putFile(t, h.doingFile("s1"), "idle "+itoa(h.Now-c.rest)+"\n")
			}
			putFile(t, filepath.Join(h.StDir, "sessions", c.agent, "s1.json"), `{"v":1,"sid":"s1"`+tpath+"}")
			h.App, h.Al.Sid = "", ""
			putSeat(h, seat{agent: c.agent, sid: "s1", pid: 7, seen: h.Now, began: "terminal", marker: "-"})
			if got, want := strings.Join(h.live(), ", "), c.agent+" s1 "+c.want+" terminal - -"; got != want {
				t.Errorf("%q, want %q", got, want)
			}
		})
	}
}

// Codex's plan stands after the hook that asked it: its session waits until something ends the question.
func TestPlanWaits(t *testing.T) {
	h := seatRun(t)
	seatProcs(t, func(int) string { return "codex" }, func() int { return 0 })
	f := h.run("pq.s1." + testRid)
	putFile(t, f, "st-1\nprint\n/w/repo\ns1\ncodex\n")
	at := time.Unix(h.Now-60, 0)
	_ = os.Chtimes(f, at, at)
	h.App, h.Al.Sid = "", ""
	putSeat(h, seat{agent: "codex", sid: "s1", pid: 7, seen: h.Now, began: "terminal", marker: "-"})
	if got, want := strings.Join(h.live(), ", "), "codex s1 waiting+60 terminal - -"; got != want {
		t.Errorf("%q, want %q", got, want)
	}
	h.Links = nil
	h.planEnd(byScreen, "s1", testRid, "terminal")
	if got, want := strings.Join(h.live(), ", "), "codex s1 - terminal - -"; got != want {
		t.Errorf("ended: %q, want %q", got, want)
	}
}

func putFile(t *testing.T, f, text string) {
	t.Helper()
	if err := cmp.Or(os.MkdirAll(filepath.Dir(f), 0o700), os.WriteFile(f, []byte(text), 0o600)); err != nil {
		t.Fatal(err)
	}
}

// The only screen of Codex's shared server says where a session began as it takes a prompt, and that
// stays: a later event can come when the only screen is another session's.
func TestBeganBehindServer(t *testing.T) {
	h := seatRun(t)
	h.Agent, h.App, h.Ev, h.Tab = "codex", "codex", evToolEnd, &tabid.Tab{St: "c", Why: "daemon", Daemon: true}
	h.Began = false
	if at, _ := h.began(); at != "" {
		t.Errorf("nothing is known, and it began in %q", at)
	}
	h.Began = false
	putSeat(h, seat{agent: "codex", sid: "s1", seen: h.Now, began: "ssh", marker: "-"})
	if at, _ := h.began(); at != "ssh" {
		t.Errorf("it began in ssh, now in %q", at)
	}
}

// As it takes a prompt, or begins, the only screen of that server is this session's: where that one runs is
// where it began. At any other event it may be another's.
func TestBeganByOnlyScreen(t *testing.T) {
	bin := t.TempDir()
	for pid, stat := range map[string]string{"1": "1 (init) S 0", "39": "39 (login) S 1", "40": "40 (-zsh) S 39", "41": "41 (codex) S 40"} {
		putFile(t, filepath.Join(bin, "proc", pid, "stat"), stat+" 0 0\n")
	}
	for ev, want := range map[event]string{evStart: "terminal", evPrompt: "terminal", evToolEnd: "", evAsk: "", evStop: ""} {
		h := seatRun(t)
		t.Setenv("SIMPLETERM_HOOK_TEST_IDBIN", bin)
		t.Setenv("SIMPLETERM_HOOK_TEST_IDPPID", "99")
		h.Agent, h.App, h.Ev, h.Began = "codex", "codex", ev, false
		h.Tab = &tabid.Tab{St: "c", Why: "daemon", Daemon: true, TUI: 41}
		if at, _ := h.began(); at != want {
			t.Errorf("event %d: it began in %q, want %q", ev, at, want)
		}
	}
}

// A hook of another session of OpenCode's service makes no record, nor does a sub-agent's: a prompt does, and
// what has one keeps it.
func TestRecordsOpenCode(t *testing.T) {
	h := seatRun(t)
	seatProcs(t, func(int) string { return "opencode" }, func() int { return 0 })
	h.Agent, h.App = "opencode", "opencode"
	has := func(when string, ev event, claims, parent string, want bool) {
		t.Helper()
		h.Ev, h.OC.Claims, h.SubParSession = ev, claims, parent
		if got := h.sessFile() != ""; got != want {
			t.Errorf("%s: a record: %v", when, got)
		}
	}
	has("another session's hook", evToolEnd, "one", "", false)
	has("its start", evStart, "one", "", false)
	has("a prompt that no tab claims", evPrompt, "", "", false)
	has("a sub-agent's prompt", evPrompt, "one", "p1", false)
	has("a prompt", evPrompt, "one", "", true)
	putFile(t, filepath.Join(h.StDir, "sessions", "opencode", "s1.json"), "{}")
	has("one that has a record", evToolEnd, "one", "", true)
}

// Whose prompt counts, and which of two.
func TestSpokenTo(t *testing.T) {
	h := seatRun(t)
	seatProcs(t, func(int) string { return "" }, func() int { return 0 })
	name := "claude-code.s1"
	h.Began, h.BeganSign = true, tabid.Person
	told := func(when string, at int64, sign tabid.Sign) {
		t.Helper()
		if a, s := h.spoken(name); a != at || s != sign {
			t.Errorf("%s: %d by %d, want %d by %d", when, a-h.Now, s, at-h.Now, sign)
		}
	}
	sub := *h
	sub.SubID = "sub1"
	sub.spokenTo(tabid.Person)
	told("a sub-agent's prompt", 0, 0)
	h.PromptBy = "schedule"
	h.spokenTo(tabid.Person)
	told("a schedule's", 0, 0)
	h.PromptBy = "user"
	t.Setenv("SIMPLETERM_SUBAGENT", "1")
	h.spokenTo(tabid.Person)
	told("one to a session marked as a worker", 0, 0)
	t.Setenv("SIMPLETERM_SUBAGENT", "")
	h.BeganSign = tabid.Nobody
	h.spokenTo(tabid.Person)
	told("where nobody can have typed it", 0, 0)
	h.BeganSign = tabid.Person
	h.spokenTo(tabid.Person)
	first := h.Now
	told("a person's", first, tabid.Person)
	// Antigravity's scheduled runs, say: they do not make it new again, nor take away what it had.
	h.Tab.Pane, h.BeganSign = "", tabid.Untold
	h.Now += 3000
	h.spokenTo(tabid.Person)
	told("one that nothing is told of, within the hour", first, tabid.Person)
	h.Now += 3000
	h.spokenTo(tabid.Person)
	told("and later", h.Now, tabid.Untold)
	h.BeganSign = tabid.Person
	h.Now += 60
	h.spokenTo(tabid.Untold)
	told("one that its agent knows nothing of", h.Now, tabid.Untold)
	last := h.Now
	h.Now -= 2 * 86400
	h.spokenTo(tabid.Person)
	told("the clock went back: the last one all the same", last+1, tabid.Person)
	if sys.Windows {
		return
	}
	// Whether somebody has its pane in front, as herdr says it.
	bin := t.TempDir()
	t.Setenv("SIMPLETERM_HOOK_TEST", "1")
	t.Setenv("SIMPLETERM_HOOK_TEST_IDBIN", bin)
	h.Tab.Mux, h.Tab.Pane, h.Began = "herdr", "w1:p1", false
	for _, c := range []struct {
		out  string
		sign tabid.Sign
	}{{`{"result":{"pane":{"focused":false}}}`, tabid.Nobody}, {`{"result":{"pane":{"focused":true}}}`, tabid.Person}, {"no answer", tabid.Untold}} {
		_ = os.Remove(h.run("spoke." + name))
		if err := os.WriteFile(filepath.Join(bin, "herdr"), []byte("#!/bin/sh\necho '"+c.out+"'\n"), 0o700); err != nil {
			t.Fatal(err)
		}
		h.spokenTo(tabid.Person)
		if at, sign := h.spoken(name); (at > 0) != (c.sign != tabid.Nobody) || at > 0 && sign != c.sign {
			t.Errorf("herdr says %s: %d by %d", c.out, at, sign)
		}
	}
}

// Antigravity CLI has no hook for a prompt: its record tells whose turn it is that begins, but not yet
// of a scheduled run.
func TestAgyPrompt(t *testing.T) {
	const user, says, told = `{"type":"USER_INPUT"}`, `{"type":"PLANNER_RESPONSE","content":"done"}`, `{"type":"SYSTEM_MESSAGE"}`
	for _, c := range []struct {
		name, record string
		at           bool
		sign         tabid.Sign
	}{
		{"a person's prompt", user, true, tabid.Person},
		{"a person's next one", user + "\n" + says + "\n" + user, true, tabid.Person},
		{"nothing of this turn yet", user + "\n" + says, true, tabid.Untold},
		{"a message woke it", user + "\n" + says + "\n" + told, false, 0},
	} {
		t.Run(c.name, func(t *testing.T) {
			h := seatRun(t)
			seatProcs(t, func(int) string { return "antigravity" }, func() int { return 41 })
			f := filepath.Join(t.TempDir(), "transcript_full.jsonl")
			if err := os.WriteFile(f, []byte(c.record+"\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			h.Agent, h.App, h.Ev, h.In.Invocation = "agy", "antigravity", evModelStart, "0"
			h.TPath = strings.ReplaceAll(f, "\\", "\\\\")
			h.Began, h.BeganSign, h.T0 = true, tabid.Person, time.Now()
			h.handle()
			if at, sign := h.spoken("antigravity.s1"); (at > 0) != c.at || sign != c.sign {
				t.Errorf("%d by %d", at, sign)
			}
		})
	}
}

// Every event of a session says that it lives, in the process it has now, instead of the conversation
// before it there; its end takes that, but not from one that goes on. What is kept stays for 30 days.
func TestPlaceSeen(t *testing.T) {
	h := seatRun(t)
	pid := 41
	seatProcs(t, func(int) string { return "claude-code" }, func() int { return pid })
	live := func() string { return h.run("live.claude-code.+" + strconv.Itoa(pid)) }
	spoke := h.run("spoke.claude-code.s1")
	h.Began, h.BeganAt = true, "terminal"
	event := func(name string) string {
		k := *h
		k.Ev, k.T0 = usualEvents[name], time.Now().Add(time.Minute)
		k.handle()
		return strings.TrimSpace(sys.Line(live(), 1))
	}
	is := func(when, got string, seen int64, pid int) {
		t.Helper()
		if want := itoa(seen) + " " + itoa(int64(pid)) + " claude-code s1 terminal - -"; got != want {
			t.Errorf("%s: %q, want %q", when, got, want)
		}
	}
	start := h.Now
	is("it begins", event("SessionStart"), start, 41)
	h.Now = start + 20
	is("half a minute has not gone by", event("PostToolUse"), start, 41)
	is("it began again", event("SessionStart"), start+20, 41)
	h.Now += 5
	is("a prompt", event("UserPromptSubmit"), start+25, 41)
	pid = 43
	is("in another process", event("PostToolUse"), start+25, 43)
	h.Now++
	putSeat(h, seat{agent: "claude-code", sid: "s0", pid: 43, seen: h.Now, marker: "-"})
	is("instead of the conversation before it", event("PostToolUse"), start+26, 43)
	h.Now += 30
	old := time.Now().Add(-20 * 24 * time.Hour)
	_ = os.Chtimes(spoke, old, old)
	is("a tool", event("PostToolUse"), start+56, 43)
	if st, err := sys.Stat(spoke); err != nil || time.Since(st.ModTime()) > time.Hour {
		t.Error("it goes on, and when it was spoken to is thrown away as of a session long gone")
	}
	h.Now -= 86400
	is("the clock went back", event("PostToolUse"), h.Now, 43)

	putSeat(h, seat{agent: "claude-code", sid: "s1", pid: 44, seen: h.Now, marker: "-", at: h.Now})
	event("SessionEnd")
	if sys.IsFile(live()) {
		t.Error("it ended, and is still there")
	}
	pid = 44
	if !sys.IsFile(live()) || !sys.IsFile(spoke) {
		t.Error("the end of one process took it from another that goes on with it")
	}
	k := *h
	k.T0 = time.Now().Add(-time.Minute)
	k.placeLeft()
	if !sys.IsFile(live()) {
		t.Error("an end that came late took it from one that goes on")
	}
	putSeat(h, seat{agent: "claude-code", sid: "s2", pid: 44, seen: h.Now - 86400, marker: "-"})
	if got := event("SessionEnd"); !strings.Contains(got, " s2 ") {
		t.Errorf("its end took the conversation after it in its process: %q", got)
	}

	putSeat(h, seat{agent: "claude-code", sid: "s1", pid: 44, seen: h.Now, marker: "-", at: h.Now})
	for _, c := range []struct {
		days int
		stay bool
	}{{0, true}, {29, true}, {31, false}} {
		at := time.Now().Add(-time.Duration(c.days) * 24 * time.Hour)
		_, _ = os.Chtimes(live(), at, at), os.Chtimes(spoke, at, at)
		h.turnCleanup()
		if a, b := sys.IsFile(live()), sys.IsFile(spoke); a != c.stay || b != c.stay {
			t.Errorf("after %d days: live %v, spoken to %v", c.days, a, b)
		}
	}
}

// seatWorld is a host with sessions that begin, are spoken to, are chosen in the app, die with or
// without a word, come back, leave their process to another conversation or their number to another
// program, while hours pass and the clock jumps.
type seatWorld struct {
	h     *Hook
	t     *testing.T
	all   []*seatOne
	procs map[int]string
	pid   int   // of the session whose hook runs
	time  int64 // that went by, whatever the clock says
	jumps []int64
	did   []string
}

type seatOne struct {
	agent, sid, marker string
	pid                int
	lives              bool
	told               int64  // when a person last spoke to it, in the world's time; 0: never
	untold             bool   // and nothing said that it was a person
	seen, heard        int64  // its last event, in the world's time and by the clock
	line               string // its level, "" for none
	picked             int64  // by its bell, 0: not
}

func (w *seatWorld) as(s *seatOne) *Hook {
	h := *w.h
	h.App, h.RawSid, h.Sid, h.Al.Sid, h.Al.Mk = s.agent, s.sid, s.sid, s.sid, s.marker
	h.Tab = &tabid.Tab{Mux: "tmux", Pane: s.marker[len("tmux "):]}
	h.Began, h.BeganSign, h.T0 = true, tabid.Person, time.Now().Add(time.Minute)
	if s.untold {
		h.BeganSign, h.Tab.Pane = tabid.Untold, ""
	}
	w.pid = s.pid
	return &h
}

func (w *seatWorld) event(s *seatOne, anew bool) *Hook {
	h := w.as(s)
	h.placeSeen(anew)
	s.seen, s.heard = w.time, h.Now
	rec := filepath.Join(h.StDir, "sessions", s.agent, recName(s.sid)+".beat")
	if err := os.MkdirAll(filepath.Dir(rec), 0o700); err != nil || sys.Write(rec, "") != nil {
		w.t.Fatal("no record of ", s.sid)
	}
	// A new conversation in a pane takes the bell of the one before it there (alertSync).
	if s.agent != "opencode" {
		h.alertLevel(true, false, false)
		for _, o := range w.all {
			if s.line == "" && o != s && o.agent == s.agent && o.marker == s.marker {
				s.line, s.picked, o.line, o.picked = o.line, o.picked, "", 0
			}
		}
	}
	return h
}

// before tells whether a was spoken to after b, so that it stands before it; maybe: it can seem so, as
// the clock jumped and an hour was to be told.
func (w *seatWorld) before(a, b *seatOne) (sure, maybe bool) {
	hour := func(s *seatOne) int64 {
		if s.untold {
			return s.told - untoldBefore
		}
		return s.told
	}
	x, y := hour(a), hour(b)
	if a.untold || b.untold {
		if len(w.jumps) > 0 && w.jumps[0] <= max(a.told, b.told) {
			return false, true
		}
	}
	return x > y, x >= y
}

// counts tells whether a session that says no more may take a place still: one with no process of its
// own may for an hour, a picked one for a day, as nothing tells that it is over.
func (w *seatWorld) counts(s *seatOne) bool {
	return s.lives || s.pid == 0 && max(w.h.Now-s.heard, s.heard-w.h.Now) < s.quietFor()
}

func (s *seatOne) quietFor() int64 {
	if s.line != "" && s.line != "none" {
		return pickedFor
	}
	return heardFor
}

// known tells whether the hook surely knows that it lives: by its process, heard with it last, or as it was heard within its
// time and the clock did not jump since.
func (w *seatWorld) known(s *seatOne) bool {
	if s.pid > 0 && slices.ContainsFunc(w.all, func(o *seatOne) bool { return o != s && o.pid == s.pid && o.seen >= s.seen }) {
		return false // its process was heard with another last
	}
	return s.lives && (s.pid > 0 || w.time-s.seen < s.quietFor()-600 && !slices.ContainsFunc(w.jumps, func(j int64) bool { return j > s.seen }))
}

// An approval of a session that lives is silent only where three others stand before it that live, or
// may (counts); and it is silent where three surely do.
func (w *seatWorld) check() {
	w.t.Helper()
	for _, s := range w.all {
		if !s.lives || s.line == "none" || s.line == "" && s.told == 0 {
			continue
		}
		sure, maybe := 0, 0
		for _, o := range w.all {
			if o == s || !w.counts(o) || o.line == "none" || o.line == "" && o.told == 0 {
				continue
			}
			a, b := o.picked > s.picked, o.picked > s.picked
			if o.picked == s.picked {
				a, b = w.before(o, s)
			}
			if b {
				maybe++
			}
			if a && w.known(o) && (o.pid == 0 || o.pid != s.pid) {
				sure++
			}
		}
		// (It asks, and what that wrote is taken back: the next one is asked as if it had not.)
		live := w.h.run(liveName(s.agent, s.sid, s.pid))
		was, _ := os.ReadFile(live)
		seen, heard := s.seen, s.heard
		h := w.event(s, false)
		// Another conversation of its process has its say before the hook decides.
		if k := slices.IndexFunc(w.all, func(o *seatOne) bool { return o != s && o.lives && o.pid > 0 && o.pid == s.pid }); k >= 0 {
			o := w.all[k]
			seen, heard := o.seen, o.heard
			w.event(o, false)
			o.seen, o.heard = seen, heard
		}
		if got := seatLevel(h); got == "none" && maybe < maxSeats || got != "none" && sure >= maxSeats {
			w.t.Fatalf("%s %s at %s: %d may stand before it, %d do\n%s\nafter %s", s.agent, s.sid, got, maybe, sure, strings.Join(bellTexts(h.bells()), "\n"), strings.Join(w.did, ", "))
		}
		s.seen, s.heard = seen, heard
		if err := os.WriteFile(live, was, 0o600); err != nil {
			w.t.Fatal(err)
		}
	}
}

func TestPlacesAnyOrder(t *testing.T) {
	seeds, _ := strconv.Atoi(os.Getenv("SEATS_SEEDS"))
	for seed := range max(seeds, 60) {
		t.Run(strconv.Itoa(seed), func(t *testing.T) {
			w := &seatWorld{h: seatRun(t), t: t, procs: map[int]string{}, time: 1}
			seatProcs(t, func(pid int) string { return w.procs[pid] }, func() int { return w.pid })
			rnd := rand.New(rand.NewPCG(uint64(seed), 11))
			picks := int64(0)
			lines := func() (ls []*seatOne) {
				for _, s := range w.all {
					if s.line != "" {
						ls = append(ls, s)
					}
				}
				return ls
			}
			write := func(s *seatOne, level string) {
				text, _ := os.ReadFile(w.h.alertFile())
				picks++
				out, _, err := EditAlerts(string(text), AlertEdit{Set: []AlertSet{{Agent: s.agent, Sid: s.sid, Marker: s.marker, Level: level, At: w.h.Now, Chosen: picks}}})
				if err != nil {
					t.Fatal(err)
				}
				costAlerts(t, w.h, out)
				s.line, s.picked = level, picks
				if level == "default" {
					s.line = ""
				}
				if level != "needs-reply" {
					s.picked = 0
				}
				// (Of one pane it keeps one line.)
				for _, o := range w.all {
					if o != s && o.agent == s.agent && o.marker == s.marker {
						o.line, o.picked = "", 0
					}
				}
			}
			begin := func(like *seatOne) *seatOne {
				n := len(w.all)
				s := &seatOne{sid: "s" + strconv.Itoa(n), agent: []string{"claude-code", "antigravity", "codex", "opencode"}[rnd.IntN(4)], marker: "tmux %" + strconv.Itoa(n), lives: true}
				if like != nil {
					s.agent, s.marker, s.pid = like.agent, like.marker, like.pid
				} else if s.agent != "opencode" {
					s.pid = 100 + n
				}
				w.procs[s.pid] = s.agent
				w.all = append(w.all, s)
				return s
			}
			for range 60 {
				var s *seatOne
				if len(w.all) > 0 {
					s = w.all[rnd.IntN(len(w.all))]
				}
				name := func(what string) {
					if s != nil {
						what += " " + s.agent + " " + s.sid
					}
					w.did = append(w.did, what)
				}
				switch op := rnd.IntN(17); {
				case s == nil || op < 2:
					s = begin(nil)
					name("begins")
					w.event(s, true)
				case op < 6 && s.lives:
					by := rnd.IntN(3) == 0 && s.line == "" && !slices.ContainsFunc(w.jumps, func(j int64) bool { return j > s.told })
					if by && s.told > 0 && !s.untold && w.time-s.told < untoldBefore {
						name("spoken to by who knows within the hour of")
						u := *s
						u.untold = true
						w.event(&u, true).spokenTo(tabid.Person)
						s.seen, s.heard, s.line, s.picked = u.seen, u.heard, u.line, u.picked
						break
					}
					s.told, s.untold = w.time, by
					name(map[bool]string{true: "spoken to by who knows", false: "spoken to"}[by])
					w.event(s, true).spokenTo(tabid.Person)
				case op < 7 && s.lives:
					name("goes on")
					w.event(s, false)
				case op < 9 && s.lives:
					name("picked")
					write(s, "needs-reply")
					w.event(s, true)
				case op < 11 && s.lives:
					s.lives = false
					if s.pid > 0 {
						delete(w.procs, s.pid)
						if rnd.IntN(3) == 0 {
							w.procs[s.pid] = "another program"
						}
						for _, o := range w.all {
							if o.pid == s.pid {
								o.lives = false
							}
						}
					}
					if s.agent == "claude-code" && rnd.IntN(2) == 0 {
						name("ends")
						w.as(s).placeLeft()
					} else {
						name("dies")
					}
				case op < 12 && !s.lives:
					name("comes back")
					// In its pane, or in a new one while that is another's.
					if slices.ContainsFunc(w.all, func(o *seatOne) bool { return o.lives && o.marker == s.marker }) {
						s.marker = "tmux %" + strconv.Itoa(1000+len(w.did))
					}
					s.lives = true
					if s.pid > 0 {
						s.pid = 1000 + len(w.did)
						w.procs[s.pid] = s.agent
					}
					w.event(s, true)
				case op < 13 && s.lives && s.pid > 0:
					name("another conversation in the process of")
					s.lives = false
					w.event(begin(s), true)
				case op < 14 && len(lines()) > 0:
					ls := lines()
					s = ls[rnd.IntN(len(ls))]
					name("turned off")
					write(s, "none")
				case op < 15 && s.lives && s.pid > 0:
					name("a conversation beside it in the process of")
					o := begin(s)
					o.marker = "tmux %" + strconv.Itoa(2000+len(w.did))
					w.event(o, true)
				case op < 16:
					by := []int64{600, 1800, 7200, 30 * 3600, 9 * 86400}[rnd.IntN(5)]
					w.time, w.h.Now = w.time+by, w.h.Now+by
					s = nil
					name(fmt.Sprintf("%d minutes", by/60))
				default:
					by := []int64{-3 * 86400, -90, 90, 3 * 86400}[rnd.IntN(4)]
					w.h.Now += by
					w.jumps = append(w.jumps, w.time+1)
					s = nil
					name(fmt.Sprintf("the clock jumps by %d s", by))
				}
				w.time, w.h.Now = w.time+2, w.h.Now+2
				w.check()
			}
		})
	}
}

// A sub-agent's hook never replaces the process's live conversation record with its own id.
func TestSubagentKeepsLive(t *testing.T) {
	type step struct {
		name, mode, input string
	}
	for _, c := range []struct {
		agent, app string
		steps      []step
	}{
		{
			agent: "agy", app: "antigravity",
			steps: []step{
				{"main starts", "PreInvocation", `{"conversationId":"main-1","invocationNum":0,"initialNumSteps":1,"lastUserInput":"hi"}`},
				{"subagent model call", "PreInvocation", `{"conversationId":"sub-1","rootConversationId":"main-1","invocationNum":0,"initialNumSteps":0}`},
				{"subagent tool call", "PreToolUse", `{"conversationId":"sub-1","rootConversationId":"main-1","toolCall":{"name":"run_command","args":{"CommandLine":"ls"}}}`},
				{"subagent stop", "Stop", `{"conversationId":"sub-1","rootConversationId":"main-1"}`},
				{"subagent first call without root", "PreInvocation", `{"conversationId":"sub-2","invocationNum":0,"initialNumSteps":0}`},
			},
		},
		{
			agent: "copilot", app: "copilot-cli",
			steps: []step{
				{"main prompt", "userPromptSubmitted", `{"hookEventName":"userPromptSubmitted","sessionId":"main-1","prompt":"hi"}`},
				{"subagent start", "subagentStart", `{"hookEventName":"subagentStart","sessionId":"main-1","agentId":"sub-1","agentType":"explore"}`},
				{"subagent prompt", "userPromptSubmitted", `{"hookEventName":"userPromptSubmitted","sessionId":"sub-1","agentId":"sub-1","prompt":"check"}`},
				{"subagent tool", "preToolUse", `{"hookEventName":"preToolUse","sessionId":"sub-1","toolName":"bash"}`},
				{"subagent stop", "agentStop", `{"hookEventName":"agentStop","sessionId":"sub-1","agentId":"sub-1","parentAgentId":"main-1"}`},
			},
		},
		{
			agent: "grok", app: "grok-build",
			steps: []step{
				{"main start", "", `{"hook_event_name":"SessionStart","sessionId":"main-1"}`},
				{"main prompt", "", `{"hook_event_name":"UserPromptSubmit","sessionId":"main-1","prompt":"hi"}`},
				{"subagent start", "", `{"hook_event_name":"SubagentStart","sessionId":"main-1","subagentId":"sub-1","subagentType":"explore"}`},
				{"subagent start event", "", `{"hook_event_name":"SessionStart","sessionId":"sub-1","subagentType":"explore"}`},
				{"subagent prompt", "", `{"hook_event_name":"UserPromptSubmit","sessionId":"sub-1","subagentType":"explore","prompt":"check"}`},
				{"subagent tool", "", `{"hook_event_name":"PreToolUse","sessionId":"sub-1","subagentType":"explore","toolName":"bash"}`},
				{"main stop", "", `{"hook_event_name":"Stop","sessionId":"main-1"}`},
				{"background subagent stop", "", `{"hook_event_name":"SubagentStop","sessionId":"sub-1","subagentId":"sub-1"}`},
			},
		},
	} {
		t.Run(c.app, func(t *testing.T) {
			askHome(t)
			t.Setenv("SIMPLETERM_HOOK_TEST_ALMK", "herdr w1:p1")
			wasOrigin := origin
			t.Cleanup(func() { origin = wasOrigin })
			origin = func(*Hook) tabid.Origin { return tabid.Origin{} }
			seatProcs(t, func(pid int) string {
				if pid == 7 {
					return c.app
				}
				return ""
			}, func() int { return 7 })

			now := int64(1793232000)
			for i, s := range c.steps {
				h := New(c.agent, s.mode)
				if err := sys.MkPrivate(h.StDir, h.runDir(), h.linkDir()); err != nil {
					t.Fatal(err)
				}
				h.Now = now + int64(i)
				h.TS = h.Now
				h.Start = h.Now
				h.Began = true
				h.Tab = &tabid.Tab{Mux: "herdr", Pane: "w1:p1"}
				h.input = s.input
				h.parse()
				h.handle()
				h.flush()

				probe := New("notify", "")
				probe.Now = h.Now
				probe.App, probe.Al.Sid = "", ""
				if got := strings.Join(probe.live(), ", "); !strings.HasPrefix(got, c.app+" main-1 ") {
					t.Errorf("after %s: live = %q, want prefix %q", s.name, got, c.app+" main-1 ")
				}
			}
		})
	}
}

// A served agent (OpenCode) keeps one live record per session without a process of its own, so an
// answer that returns reachWaits still refreshes its live record after more than heardFor.
func TestServedRefreshesLiveOnWaitAnswer(t *testing.T) {
	for _, ev := range []string{"FormEnd", "ReqEnd"} {
		t.Run(ev, func(t *testing.T) {
			askHome(t)
			t.Setenv("SIMPLETERM_HOOK_TEST_ALMK", "herdr w1:p1")
			wasOrigin := origin
			t.Cleanup(func() { origin = wasOrigin })
			origin = func(*Hook) tabid.Origin { return tabid.Origin{} }
			seatProcs(t, func(int) string { return "" }, func() int { return 0 })

			t0 := int64(1793232000)
			run := func(at int64, input string) {
				h := New("opencode", "")
				if err := sys.MkPrivate(h.StDir, h.runDir(), h.linkDir()); err != nil {
					t.Fatal(err)
				}
				h.Now, h.TS, h.Start, h.Began = at, at, at, true
				h.Tab = &tabid.Tab{Mux: "herdr", Pane: "w1:p1"}
				h.input = input
				h.parse()
				h.handle()
				h.flush()
			}

			run(t0, `{"hook_event_name":"UserPromptSubmit","session_id":"ses_1","prompt":"hi"}`)
			later := t0 + heardFor + 60
			run(later, `{"hook_event_name":"`+ev+`","session_id":"ses_1","request_id":"req-1"}`)

			probe := New("notify", "")
			probe.Now = later
			probe.App, probe.Al.Sid = "", ""
			if got := strings.Join(probe.live(), ", "); !strings.HasPrefix(got, "opencode ses_1 ") {
				t.Errorf("after %s at +%ds: live = %q, want prefix %q", ev, later-t0, got, "opencode ses_1 ")
			}
		})
	}
}
