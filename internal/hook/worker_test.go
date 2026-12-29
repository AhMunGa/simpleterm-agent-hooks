package hook

import (
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/AhMunGa/simpleterm-agent-hooks/internal/jsonx"
	"github.com/AhMunGa/simpleterm-agent-hooks/internal/sys"
	"github.com/AhMunGa/simpleterm-agent-hooks/internal/tabid"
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
		ask:    `{"conversationId":"wk","toolCall":{"name":"ask_question","args":{"questions":[{"question":"Which one?"}]}}}`,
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
	"copilot": {"start": "sessionStart", "prompt": "userPromptSubmitted", "ask": "notification", "stop": "agentStop"},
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
	putFile(t, filepath.Join(h.StDir, "agent-hook.conf"), "usage_ask=0\n")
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
