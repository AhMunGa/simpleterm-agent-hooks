package hook

import (
	"os"
	"path/filepath"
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
		{"agy, before usage --json", "agy", "PreInvocation", "1.5.20", "", 0, "", false, false},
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
