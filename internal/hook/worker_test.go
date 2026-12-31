package hook

import (
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/AhMunGa/simpleterm-agent-hooks/internal/jsonx"
	"github.com/AhMunGa/simpleterm-agent-hooks/internal/sys"
	"github.com/AhMunGa/simpleterm-agent-hooks/internal/tabid"
	"github.com/AhMunGa/simpleterm-agent-hooks/internal/wire"
)

// What each agent's hooks say as a turn of session wk goes: its start, an approval that its window asks, the end of that call,
// its end. An agent without a hook for one has "".
var workerTurns = map[string]struct{ start, prompt, ask, went, stop string }{
	"claude": {
		start:  `{"session_id":"wk","cwd":"/w/api","hook_event_name":"SessionStart","source":"startup"}`,
		prompt: `{"session_id":"wk","cwd":"/w/api","hook_event_name":"UserPromptSubmit","prompt":"go on"}`,
		ask:    `{"session_id":"wk","cwd":"/w/api","hook_event_name":"PermissionRequest","tool_name":"Bash","tool_input":{"command":"ls"}}`,
		went:   `{"session_id":"wk","cwd":"/w/api","hook_event_name":"PostToolUse","tool_name":"Bash","tool_input":{"command":"ls"}}`,
		stop:   `{"session_id":"wk","cwd":"/w/api","hook_event_name":"Stop","last_assistant_message":"Which one?"}`,
	},
	"codex": {
		prompt: `{"session_id":"wk","turn_id":"t1","cwd":"/w/api","hook_event_name":"UserPromptSubmit","prompt":"go on"}`,
		ask:    `{"session_id":"wk","turn_id":"t1","cwd":"/w/api","hook_event_name":"PermissionRequest","tool_name":"Bash","tool_input":{"command":"ls"}}`,
		went:   `{"session_id":"wk","turn_id":"t1","cwd":"/w/api","hook_event_name":"PostToolUse","tool_name":"Bash","tool_input":{"command":"ls"}}`,
		stop:   `{"session_id":"wk","turn_id":"t1","cwd":"/w/api","hook_event_name":"Stop","last_assistant_message":"Which one?"}`,
	},
	"opencode": {
		prompt: `{"session_id":"wk","cwd":"/w/api","hook_event_name":"UserPromptSubmit","prompt":"go on"}`,
		stop:   `{"session_id":"wk","cwd":"/w/api","hook_event_name":"Stop"}`,
	},
	"copilot": {
		start:  `{"sessionId":"wk","cwd":"/w/api"}`,
		prompt: `{"sessionId":"wk","cwd":"/w/api","prompt":"go on"}`,
		ask:    `{"sessionId":"wk","cwd":"/w/api","notification_type":"permission_prompt","message":"Run ls?"}`,
		stop:   `{"sessionId":"wk","cwd":"/w/api","stopReason":"end_turn"}`,
	},
	"agy": {
		prompt: `{"conversationId":"wk","invocationNum":0,"initialNumSteps":1,"lastUserInput":"go on"}`,
		ask:    `{"conversationId":"wk","stepIdx":3,"toolCall":{"name":"ask_question","args":{"questions":[{"question":"Which one?"}]}}}`,
		stop:   `{"conversationId":"wk","fullyIdle":true}`,
	},
	"grok": {
		start:  `{"hookEventName":"SessionStart","sessionId":"wk","cwd":"/w/api"}`,
		prompt: `{"hookEventName":"user_prompt_submit","sessionId":"wk","cwd":"/w/api","prompt":"go on"}`,
		ask:    `{"hookEventName":"notification","notificationType":"permission_prompt","sessionId":"wk","cwd":"/w/api","message":"Run ls?"}`,
		stop:   `{"hookEventName":"stop","reason":"end_turn","sessionId":"wk","cwd":"/w/api","lastAssistantMessage":"Which one?"}`,
	},
}

// hookNames are the events of the agents whose hooks name them on the command line, not in what they are told.
var hookNames = map[string]map[string]string{
	"agy":     {"prompt": "PreInvocation", "ask": "PreToolUse", "stop": "Stop"},
	"copilot": {"start": "sessionStart", "prompt": "userPromptSubmitted", "ask": "notification", "stop": "agentStop", "fail": "errorOccurred"},
}

// workerHome is a host with a relay link, which the user's phone listens at, and a tunnel, the app that is connected. Its
// sessions run in herdr pane w1:p1.
func workerHome(t *testing.T) (relay, tun *fakeLink, plain string) {
	t.Helper()
	h := seatRun(t)
	relay, tun, plain = newFake(t), newFake(t), t.TempDir()
	costLink(t, h, idR, relay.URL, false, false)
	costLink(t, h, idT, tun.URL, false, true)
	runJobsHere(t)
	seatProcs(t, func(int) string { return "" }, func() int { return 0 })
	was := origin
	t.Cleanup(func() { origin = was })
	origin = func(*Hook) tabid.Origin { return tabid.Origin{} }
	placeEnv(t, "HERDR_ENV", "1", "HERDR_PANE_ID", "w1:p1")
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	t.Setenv("COPILOT_HOME", t.TempDir())
	t.Setenv("SIMPLETERM_HOOK_TEST_PLAIN", plain)
	t.Setenv("SIMPLETERM_HOOK_TEST_TS", "")
	t.Setenv("SIMPLETERM_HOOK_TEST_RID", "")
	// (No agent of this machine is asked for its limits.)
	putFile(t, filepath.Join(h.StDir, "agent-hook.conf"), "usage_ask=0\ndone_delay=0\n")
	// (The jobs of a child run in the hook's own time here.)
	exit := quit
	t.Cleanup(func() { quit = exit })
	quit = func() {}
	return relay, tun, plain
}

// hookSays runs a hook, as the agent does.
func hookSays(t *testing.T, agent, what, in string) {
	t.Helper()
	from := time.Now()
	Run(agent, hookNames[agent][what], nil, strings.NewReader(in))
	if took := time.Since(from); took > 4*time.Second {
		t.Errorf("%s %s held the agent up for %v", agent, what, took)
	}
}

// heardStates are the states that the tunnel got, in the order they came, and whether each says that it is of a worker.
func heardStates(t *testing.T, plain string) (sts []string, others []string) {
	t.Helper()
	fs, _ := filepath.Glob(filepath.Join(plain, "*"))
	slices.SortFunc(fs, func(a, b string) int {
		x, _ := sys.Stat(a)
		y, _ := sys.Stat(b)
		return x.ModTime().Compare(y.ModTime())
	})
	for _, f := range fs {
		s, _ := sys.Read(f)
		g := jsonx.GetMap(s, "ev", "st", "role")
		if g["ev"] != "state" || g["role"] != "worker" || !strings.HasPrefix(filepath.Base(f), idT[:8]+".") {
			others = append(others, filepath.Base(f)+" "+g["ev"]+" "+g["role"])
			continue
		}
		sts = append(sts, g["st"])
	}
	return sts, others
}

// liveNow is what an app that connects now is told of session wk.
func liveNow() string {
	h := New("notify", "")
	h.alertLevel(false, false, false)
	return strings.Join(h.live(), ", ")
}

// A session that another one started as its worker rings nobody and asks nobody, whatever it does; the app that is
// connected hears what it does, and one that connects in the middle of it is told.
func TestWorkerStates(t *testing.T) {
	for agent, turn := range workerTurns {
		for _, mark := range [][2]string{{"SIMPLETERM_SUBAGENT", "1"}, {"SIMPLETERM_TEAM", "lead-a"}} {
			if mark[0] == "SIMPLETERM_TEAM" && agent != "claude" {
				continue // (the mark is read in one place)
			}
			t.Run(agent+" "+mark[0], func(t *testing.T) {
				relay, _, plain := workerHome(t)
				t.Setenv(mark[0], mark[1])
				app := agents[agent].app()
				live := func(st string) {
					t.Helper()
					got := liveNow()
					place := "herdr w1:p1"
					if agent == "codex" || agent == "opencode" {
						place = "-" // (one server runs their sessions, and no screen of it is here)
					}
					if want := app + " wk " + st; !strings.HasPrefix(got, want) || !strings.HasSuffix(got, " - worker "+place) {
						t.Errorf("live %q, want %q", got, want)
					}
				}
				if turn.start != "" {
					hookSays(t, agent, "start", turn.start)
					live("idle")
				}
				hookSays(t, agent, "prompt", turn.prompt)
				live("running")
				if turn.ask != "" {
					hookSays(t, agent, "ask", turn.ask)
					live("waiting")
				}
				if turn.went != "" {
					hookSays(t, agent, "went", turn.went)
					live("running")
				}
				hookSays(t, agent, "stop", turn.stop)
				live("idle")
				sts, others := heardStates(t, plain)
				if len(others) > 0 || relay.n() > 0 {
					t.Errorf("sent beside its states: %q, %d calls to the relay", others, relay.n())
				}
				if len(sts) == 0 || sts[len(sts)-1] != "idle" || !slices.Contains(sts, "running") || slices.Contains(sts, "waiting") != (turn.ask != "") {
					t.Errorf("states %q", sts)
				}
				// It takes no place of those that may ring, also once the user wrote to it.
				Wrote([]AlertSet{{Agent: app, Sid: "wk", Marker: "herdr w1:p1"}})
				if bs := Bells(); len(bs) > 0 {
					t.Errorf("bells %q", bs)
				}
				if fs, _ := filepath.Glob(filepath.Join(sys.Home(), ".simpleterm", "sessions", "*", "*")); len(fs) > 0 {
					t.Errorf("a worker is no past conversation: %q", fs)
				}
			})
		}
	}
}

// An agent that a worker runs for itself has its environment, and is no session in the worker's pane.
func TestWorkersOwnAgents(t *testing.T) {
	for _, o := range []tabid.Origin{{Under: "claude"}, {Headless: true}} {
		relay, tun, _ := workerHome(t)
		t.Setenv("SIMPLETERM_SUBAGENT", "1")
		origin = func(*Hook) tabid.Origin { return o }
		hookSays(t, "claude", "prompt", workerTurns["claude"].prompt)
		if got := liveNow(); got != "" || relay.n()+tun.n() > 0 {
			t.Errorf("%+v: live %q, %d calls", o, got, relay.n()+tun.n())
		}
	}
}

// An app that connects in the middle of a turn is told that it goes on, of every agent: also of those whose own record has
// no word of it.
func TestTurnGoesOnForAnyApp(t *testing.T) {
	for agent, turn := range workerTurns {
		t.Run(agent, func(t *testing.T) {
			workerHome(t)
			app := agents[agent].app()
			for _, c := range []struct{ what, in, want string }{
				{"prompt", turn.prompt, "running"}, {"stop", turn.stop, "idle"}, {"prompt", turn.prompt, "running"},
			} {
				hookSays(t, agent, c.what, c.in)
				if got, want := liveNow(), app+" wk "+c.want; !strings.HasPrefix(got, want) {
					t.Errorf("after its %s: live %q, want %q", c.what, got, want)
				}
			}
		})
	}
}

// Whatever event a worker's hook or one of its children would send, on either way out: its app hears what the session does by
// it, and no relay hears a word.
func TestWorkerTells(t *testing.T) {
	asks := []wire.Param{{K: "rkind", V: "claude_perm"}, {K: "rid", V: testRid}}
	for _, c := range []struct {
		ev   string
		with []wire.Param
		want string
	}{
		{"permission", asks, "waiting"},
		{"question", asks, "waiting"},
		{"question", nil, "idle"}, // (idleAlert)
		{"question", []wire.Param{{K: "turn", V: "1"}, {K: "end", V: "background"}}, "background"},
		{"done", []wire.Param{{K: "turn", V: "1"}, {K: "end", V: "done"}}, "idle"},
		{"error", nil, "idle"},
		{"auth", nil, "idle"},
		{"usage", nil, ""},
		{"notify", nil, ""},
	} {
		for _, late := range []bool{false, true} {
			relay, _, plain := workerHome(t)
			h := New("claude", "")
			h.RawSid, h.Sid, h.Worker = "wk", "wk", true
			h.refreshLinks()
			h.prep(byForm, c.with)
			if late {
				h.sendAgain(c.ev, "all")
			} else {
				h.send(c.ev, h.Rid, "all", "", "")
			}
			h.flush()
			sts, others := heardStates(t, plain)
			if got := strings.Join(sts, " "); got != c.want || len(others) > 0 || relay.n() > 0 {
				t.Errorf("%s %v (late %v): %q beside %q, %d calls to the relay; want %q", c.ev, c.with, late, got, others, relay.n(), c.want)
			}
		}
	}
}

// A turn of a worker that ends on a plan leaves it waiting, for the app that is there and for one that connects, until
// the picker is gone.
func TestWorkerPlan(t *testing.T) {
	relay, _, plain := workerHome(t)
	t.Setenv("SIMPLETERM_SUBAGENT", "1")
	rollout := filepath.Join(t.TempDir(), "rollout.jsonl")
	putFile(t, rollout, `{"type":"event_msg","payload":{"type":"item_completed","turn_id":"t1","item":{"type":"Plan","text":"First this."}}}`+"\n")
	with := func(s string) string {
		return strings.Replace(s, "{", `{"transcript_path":`+strconv.Quote(rollout)+`,`, 1) // (a Windows path has backslashes)
	}
	// (No pane whose screen would be watched for the picker, nor a record for Esc.)
	placeEnv(t)
	turn := workerTurns["codex"]
	hookSays(t, "codex", "prompt", turn.prompt)
	hookSays(t, "codex", "stop", with(turn.stop))
	if got := liveNow(); !strings.HasPrefix(got, "codex wk waiting") {
		t.Errorf("live %q", got)
	}
	h := New("codex", "")
	h.RawSid, h.Sid, h.Worker = "wk", "wk", true
	h.refreshLinks()
	h.eachPlan(func(sid, rid string) { h.planEnd(byScreen, sid, rid, "terminal") })
	h.flush()
	if got := liveNow(); !strings.HasPrefix(got, "codex wk idle") {
		t.Errorf("once it is gone: live %q", got)
	}
	if sts, others := heardStates(t, plain); strings.Join(sts, " ") != "running waiting idle" || len(others) > 0 || relay.n() > 0 {
		t.Errorf("states %q beside %q, %d calls to the relay", sts, others, relay.n())
	}
}

// A worker's turn that failed, which no hook tells and its record alone does, is over for the app that is there and for one
// that connects.
func TestWorkerFails(t *testing.T) {
	relay, _, plain := workerHome(t)
	t.Setenv("SIMPLETERM_SUBAGENT", "1")
	rec := filepath.Join(copilotHome(), "session-state", "wk", "events.jsonl")
	hookSays(t, "copilot", "prompt", workerTurns["copilot"].prompt)
	// (Written after that, or the turn would be watched for Esc in the hook's own time.)
	putFile(t, rec, `{"type":"user.message","data":{"content":"go on"}}`+"\n")
	// (Its watch runs in the hook's own time here: the record fails while that does.)
	go func() {
		time.Sleep(300 * time.Millisecond)
		_ = sys.Append(rec, `{"type":"session.error","data":{"errorType":"query","message":"model overloaded"}}`+"\n")
	}()
	hookSays(t, "copilot", "fail", `{"sessionId":"wk","cwd":"/w/api","error":{"message":"overloaded","name":"Error"},"errorContext":"model_call","recoverable":true}`)
	if got := liveNow(); !strings.HasPrefix(got, "copilot-cli wk idle") {
		t.Errorf("live %q", got)
	}
	if sts, others := heardStates(t, plain); strings.Join(sts, " ") != "running idle" || len(others) > 0 || relay.n() > 0 {
		t.Errorf("states %q beside %q, %d calls to the relay", sts, others, relay.n())
	}
}

// A worker's turn is watched as any other where a device is linked, though no app is connected at the moment: one that
// connects later is told.
func TestWorkerLinked(t *testing.T) {
	h := costRun(t)
	costLink(t, h, idR, "http://127.0.0.1:1", false, false)
	h.Worker = true
	h.refreshLinks()
	if len(h.Links) > 0 || !h.Linked {
		t.Errorf("links %q, linked %v", h.Links, h.Linked)
	}
}

// A turn whose end no hook told is over once something else says so: a reminder at its prompt, or the start of its next run.
// A compaction in the middle of a turn ends none.
func TestTurnThatNobodyEnded(t *testing.T) {
	for _, c := range []struct{ name, agent, what, in, want string }{
		{"a reminder", "grok", "ask", `{"hookEventName":"notification","notificationType":"idle_prompt","sessionId":"wk","cwd":"/w/api","message":"waiting"}`, "idle"},
		{"resumed", "grok", "start", `{"hookEventName":"SessionStart","sessionId":"wk","cwd":"/w/api","source":"resume"}`, "idle"},
		{"resumed", "claude", "start", `{"session_id":"wk","cwd":"/w/api","hook_event_name":"SessionStart","source":"resume"}`, "idle"},
		{"compacted", "claude", "start", `{"session_id":"wk","cwd":"/w/api","hook_event_name":"SessionStart","source":"compact"}`, "running"},
	} {
		t.Run(c.agent+" "+c.name, func(t *testing.T) {
			workerHome(t)
			hookSays(t, c.agent, "prompt", workerTurns[c.agent].prompt)
			hookSays(t, c.agent, c.what, c.in)
			if got, want := liveNow(), agents[c.agent].app()+" wk "+c.want; !strings.HasPrefix(got, want) {
				t.Errorf("live %q, want %q", got, want)
			}
		})
	}
}
