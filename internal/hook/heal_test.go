package hook

import (
	"encoding/gob"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/AhMunGa/simpleterm-agent-hooks/internal/sys"
	"github.com/AhMunGa/simpleterm-agent-hooks/internal/usage"
)

// A usage entry an ask would mend is healed at a session's other hooks too, under the turn
// end's guards (if/usage-ask#conditions, AhMunGa/simple-term#1541).

// healHook is a hook of agent at event, with the app looking at this host's usage and a
// stand-in agent of version ver on PATH. locked is what the keychain says, and how often it
// was asked.
func healHook(t *testing.T, agent, event, ver, conf string) (*Hook, *bool, *int) {
	t.Helper()
	d := askHome(t)
	for _, v := range []string{"CLAUDE_CONFIG_DIR", "CODEX_HOME"} {
		t.Setenv(v, "")
	}
	bin := t.TempDir()
	exe := filepath.Join(bin, agent)
	if sys.Windows {
		exe += ".exe"
	}
	if err := os.WriteFile(exe, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-time.Hour)
	_ = os.Chtimes(exe, old, old)
	t.Setenv("PATH", bin)
	if conf != "" {
		if err := os.MkdirAll(filepath.Join(d, ".simpleterm"), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(d, ".simpleterm", "agent-hook.conf"), []byte(conf), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	h := New(agent, "")
	if err := sys.MkPrivate(h.StDir, h.runDir()); err != nil {
		t.Fatal(err)
	}
	h.Ev, h.Sid = usualEvents[event], "s1"
	if err := sys.Write(h.run("ver."+agent), exe+"\n"+ver+"\n"); err != nil {
		t.Fatal(err)
	}
	if err := sys.Write(h.run("usage.active"), ""); err != nil {
		t.Fatal(err)
	}
	locked, n := new(bool), new(int)
	was := keychainLocked
	keychainLocked = func() bool { *n++; return *locked }
	t.Cleanup(func() { keychainLocked = was })
	return h, locked, n
}

func asked(h *Hook) bool {
	for _, j := range h.jobs {
		if j.Kind == "ask" {
			return true
		}
	}
	return false
}

// entry gives the agent's account a cache entry: one window resetting at reset, and err.
func entry(t *testing.T, h *Hook, reset int64, err string) {
	t.Helper()
	c, a := usage.CacheIn(h.StDir), usage.AccountOf(h.Agent)
	r := usage.Report{Windows: []usage.Window{{ID: "five_hour", Pct: "40", Min: 300, Reset: reset, Src: "ask", At: h.Now - 60}}}
	if _, e := c.Answered(a, r, "ask", h.Now-60, ""); e != nil {
		t.Fatal(e)
	}
	if err != "" {
		if _, e := c.Failed(a, err); e != nil {
			t.Fatal(e)
		}
	}
}

func TestUsageHeal(t *testing.T) {
	for _, c := range []struct {
		name, agent, event, ver, conf string
		reset                         int64 // seconds from now; 0: no entry
		err                           string
		locked, want                  bool
	}{
		{"claude, no entry yet", "claude", "PostToolUse", "2.1.400", "", 0, "", false, true},
		{"claude, prompt, every window past its reset", "claude", "UserPromptSubmit", "2.1.400", "", -10, "", false, true},
		{"claude, session start, login_locked", "claude", "SessionStart", "2.1.400", "", 3600, usage.Locked, false, true},
		{"claude, a live window", "claude", "PostToolUse", "2.1.400", "", 3600, "", false, false},
		{"claude, a live window that failed", "claude", "PostToolUse", "2.1.400", "", 3600, usage.Timeout, false, false},
		{"claude, keychain shut", "claude", "PostToolUse", "2.1.400", "", 0, "", true, false},
		{"claude, usage_ask=off", "claude", "PostToolUse", "2.1.400", "usage_ask=off\n", 0, "", false, false},
		{"claude, usage=0", "claude", "PostToolUse", "2.1.400", "usage=0\n", 0, "", false, false},
		{"claude, a notification", "claude", "Notification", "2.1.400", "", 0, "", false, false},
		{"claude, a turn end asks as before", "claude", "Stop", "2.1.400", "", 3600, "", false, true},
		{"agy, a model call", "agy", "PreInvocation", "1.5.30", "", 0, "", false, true},
		{"agy, a live window", "agy", "PreInvocation", "1.5.30", "", 3600, "", false, false},
		{"codex is healed by its turn ends only", "codex", "SessionStart", "0.172.0", "", 0, "", false, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			h, locked, _ := healHook(t, c.agent, c.event, c.ver, c.conf)
			*locked = c.locked
			if c.reset != 0 {
				entry(t, h, h.Now+c.reset, c.err)
			}
			h.usageAsk()
			if asked(h) != c.want {
				t.Errorf("asked %v, want %v (log: %s)", asked(h), c.want, readLog(t, h))
			}
		})
	}
}

// A heal waits out the 5 minutes of the last ask before it looks at the keychain, and looks at
// the keychain once per 5 minutes a session.
func TestUsageHealGuards(t *testing.T) {
	h, locked, n := healHook(t, "claude", "PostToolUse", "2.1.400", "")
	h.usageAsk()
	if !asked(h) || *n != 1 {
		t.Fatalf("first: asked %v, keychain looked at %d", asked(h), *n)
	}
	h.jobs = nil
	h.usageAsk()
	if asked(h) || *n != 1 {
		t.Errorf("within 5 minutes: asked %v, keychain looked at %d", asked(h), *n)
	}
	// Another session, the keychain shut to it, after the 5 minutes.
	_ = os.Remove(h.askSlot(usage.AccountOf("claude")))
	h.jobs, h.Sid, *locked = nil, "s2", true
	h.usageAsk()
	h.usageAsk()
	if asked(h) || *n != 2 || !sys.IsFile(h.run("s2.kc")) {
		t.Errorf("shut: asked %v, keychain looked at %d", asked(h), *n)
	}
	// It opens (an older mark): looked at again, and asked.
	old := time.Now().Add(-6 * time.Minute)
	_ = os.Chtimes(h.run("s2.kc"), old, old)
	*locked = false
	h.usageAsk()
	if !asked(h) || *n != 3 || sys.Line(h.run("s2.kc"), 1) != "open" {
		t.Errorf("open again: asked %v, keychain looked at %d", asked(h), *n)
	}
	// Turned down after the keychain (a version stopped meanwhile): not looked at again.
	_ = os.Remove(h.askSlot(usage.AccountOf("claude")))
	if err := sys.Write(h.run("ask.claude.off"), "2.1.400\n"); err != nil {
		t.Fatal(err)
	}
	h.jobs = nil
	h.usageAsk()
	h.usageAsk()
	if asked(h) || *n != 3 {
		t.Errorf("stopped: asked %v, keychain looked at %d", asked(h), *n)
	}
}

// A subordinate session (SIMPLETERM_SUBAGENT=1 / SIMPLETERM_TEAM) still heals login_locked
// and refreshes the host account's plan usage at Stop, without sending any session identity,
// state, or alert.
func TestSubordinateUsageAsk(t *testing.T) {
	setup := func(t *testing.T, reset int64, errStr string, locked bool) (*Hook, []Job, func(string) []Job) {
		t.Helper()
		h, lk, _ := healHook(t, "claude", "PostToolUse", "2.1.400", "")
		*lk = locked
		if reset != 0 {
			entry(t, h, h.Now+reset, errStr)
		}
		var captured []Job
		oldSpawn := spawnFed
		spawnFed = func(_ string, _ *os.File, args ...string) error {
			if len(args) == 2 && args[0] == "__bg" {
				f, err := os.Open(args[1])
				if err != nil {
					t.Errorf("open jobs: %v", err)
					return nil
				}
				var jobs []Job
				err = gob.NewDecoder(f).Decode(&jobs)
				_ = f.Close()
				_ = os.Remove(args[1])
				if err != nil {
					t.Errorf("decode jobs: %v", err)
					return nil
				}
				captured = append(captured, jobs...)
			}
			return nil
		}
		t.Cleanup(func() { spawnFed = oldSpawn })
		t.Setenv("SIMPLETERM_SUBAGENT", "1")
		placeEnv(t, "HERDR_ENV", "1", "HERDR_PANE_ID", "w3:p182", "HERDR_SESSION", "w3")
		run := func(evName string) []Job {
			captured = nil
			in := `{"session_id":"wk-sub-1","cwd":"/tmp/wt-sub","hook_event_name":"` + evName + `"}`
			Run("claude", "", nil, strings.NewReader(in))
			return captured
		}
		return h, captured, run
	}

	t.Run("heals login_locked on PostToolUse with account-only fields", func(t *testing.T) {
		_, _, run := setup(t, 3600, usage.Locked, false)
		jobs := run("PostToolUse")
		if len(jobs) != 1 || jobs[0].Kind != "ask" {
			t.Fatalf("got jobs %+v, want 1 ask job", jobs)
		}
		jh := jobs[0].H
		jh.UsageV1 = `,"lims":[{"id":"five_hour","pct":12,"win_min":300,"resets_at":1793240000,"src":"ask","at":1793232000}],"plan":"max"`
		jh.UsageV2 = `,"uq":{"src":"ask","at":1793232000,"ok":true}`
		jh.NoMsg = true
		jh.prep(noClaim, nil)
		plain, _ := jh.plain(askLink(true), jh.newEvent("usage", "0123456789abcdef"))
		var obj map[string]any
		if err := json.Unmarshal([]byte(plain), &obj); err != nil {
			t.Fatalf("unmarshal %s: %v", plain, err)
		}
		if obj["ev"] != "usage" || obj["app"] != "claude-code" || obj["av"] != "2.1.400" {
			t.Errorf("unexpected usage event: %s", plain)
		}
		if cwd, _ := obj["cwd"].(string); cwd != "" {
			t.Errorf("cwd leaked from subordinate session: %q", cwd)
		}
		for _, forbidden := range []string{"sid", "tid", "dir", "mux", "pane", "msess", "msock", "pm", "mdl", "eff", "began"} {
			if _, has := obj[forbidden]; has {
				t.Errorf("subordinate session field %q leaked into usage event: %s", forbidden, plain)
			}
		}
	})

	t.Run("refreshes healthy cache on Stop without sending done", func(t *testing.T) {
		_, _, run := setup(t, 3600, "", false)
		jobs := run("Stop")
		if len(jobs) != 1 || jobs[0].Kind != "ask" {
			t.Fatalf("got jobs %+v, want 1 ask job only (no done/state)", jobs)
		}
	})

	t.Run("skips Notification and PermissionRequest", func(t *testing.T) {
		_, _, run := setup(t, 3600, usage.Locked, false)
		if jobs := run("Notification"); len(jobs) != 0 {
			t.Errorf("Notification queued jobs: %+v", jobs)
		}
		if jobs := run("PermissionRequest"); len(jobs) != 0 {
			t.Errorf("PermissionRequest queued jobs: %+v", jobs)
		}
	})

	t.Run("respects locked keychain on heal and Stop", func(t *testing.T) {
		h, _, run := setup(t, 3600, usage.Locked, true)
		if jobs := run("PostToolUse"); len(jobs) != 0 {
			t.Errorf("locked keychain queued heal jobs: %+v", jobs)
		}
		if jobs := run("Stop"); len(jobs) != 0 {
			t.Errorf("locked keychain queued Stop jobs: %+v", jobs)
		}
		if sys.IsFile(h.askSlot(usage.AccountOf("claude")) + ".auth") {
			t.Errorf("locked keychain wrote .auth mark")
		}
	})

	t.Run("claude probe maps NotSubscriber under locked keychain to login_locked", func(t *testing.T) {
		h, lk, _ := healHook(t, "claude", "Stop", "2.1.400", "")
		*lk = true
		p := (claude{}).probe()
		// Simulate rate_limits_available:false with zero model usage while keychain is locked.
		tr := &talk{answer: `{"type":"control_response","response":{"subtype":"success","response":{"session":{"total_cost_usd":0,"total_api_duration_ms":0},"rate_limits_available":false}}}`}
		_, fail := p.read(h, tr, true)
		if fail != usage.Locked {
			t.Errorf("got fail=%q, want %q", fail, usage.Locked)
		}
	})
}
