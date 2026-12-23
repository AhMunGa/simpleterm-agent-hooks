package hook

import (
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"strconv"
	"time"

	"github.com/AhMunGa/simpleterm-agent-hooks/internal/jsonx"
	"github.com/AhMunGa/simpleterm-agent-hooks/internal/sys"
	"github.com/AhMunGa/simpleterm-agent-hooks/internal/usage"
	"github.com/AhMunGa/simpleterm-agent-hooks/internal/wire"
)

// StandIn is a stand-in agent of the tests (SIMPLETERM_HOOK_TEST=1 in a test build only): this
// program with the arguments of an agent's process (argv[0] too, as "claude bg-spare"), so that
// the hook's ancestors are real processes. SIMPLETERM_HOOK_TEST_AGENTRUN is a JSON list of
// {"exe","argv"}: it runs the first as its child with the rest (the last is the hook), with its
// own standard streams, and gives its exit code.
func StandIn(spec string) int {
	var cmds []struct {
		Exe  string
		Argv []string
	}
	if json.Unmarshal([]byte(spec), &cmds) != nil || len(cmds) == 0 || cmds[0].Exe == "" || len(cmds[0].Argv) == 0 {
		_, _ = os.Stderr.WriteString("stand-in: bad SIMPLETERM_HOOK_TEST_AGENTRUN\n")
		return 2
	}
	env := sys.EnvWithout(os.Environ(), []string{"SIMPLETERM_HOOK_TEST_AGENTRUN"})
	if len(cmds) > 1 {
		b, _ := json.Marshal(cmds[1:])
		env = append(env, "SIMPLETERM_HOOK_TEST_AGENTRUN="+string(b))
	}
	c := &exec.Cmd{Path: cmds[0].Exe, Args: cmds[0].Argv, Env: env, Stdin: os.Stdin, Stdout: os.Stdout, Stderr: os.Stderr}
	if err := c.Run(); err != nil {
		var x *exec.ExitError
		if errors.As(err, &x) {
			return x.ExitCode()
		}
		return 127
	}
	return 0
}

// TestMode prints what the engine makes of one value, for tests/run_tests.py
// (SIMPLETERM_HOOK_TEST=1 only): simpleterm-hook __test <mode> <agent> [args].
func TestMode(mode, agent string, a []string) {
	h := New(agent, "")
	if h == nil || !sys.Test() {
		return
	}
	arg := func(k int) string {
		if k < len(a) {
			return a[k]
		}
		return ""
	}
	word := func(b bool) string {
		if b {
			return "on"
		}
		return "off"
	}
	switch mode {
	case "conf":
		switch k := keyOf(arg(0)); {
		case k == nil:
		case k.kind == kSecs:
			h.print(itoa(h.confSecs(k.name)))
		case k.kind == kFlag:
			h.print(word(h.usageOn()))
		case k.kind == kWord:
			h.print(word(h.confOn(k.name)))
		}
	case "home":
		// The folders the program works in: the suite checks that they are its own.
		h.print(h.StDir)
		for _, n := range usage.Agents {
			h.print(usage.AccountOf(n).Dir)
		}
	case "refresh":
		now, _ := sys.Uint(arg(1))
		if usage.RefreshDue(agent, arg(0), now) != "" {
			h.print("skip")
		} else {
			h.print("ask")
		}
	case "planfp":
		h.print(wire.Sha256(jsonx.Decode(arg(0))))
	case "alerts":
		h.Al.Sid, h.Al.Bg = arg(0), arg(1) == "1"
		h.Al.Mk = h.alertMarker()
		h.alertLevel(false, false, false)
		// The level of its line, and the level the file gives it: all where the levels do not apply.
		lvl := h.ownLevel()
		switch {
		case !h.Al.Applies:
			lvl = "all"
		case lvl == "":
			lvl = "needs-reply"
		}
		h.print(h.Al.Found + " " + lvl)
	case "almarker":
		h.print(h.alertMarker())
	default:
		_, _ = os.Stderr.WriteString("unknown test mode\n")
	}
}

func testSeconds(name string, def float64) time.Duration {
	if v, err := strconv.ParseFloat(sys.TestEnv(name), 64); err == nil && v > 0 {
		def = v
	}
	return time.Duration(def * float64(time.Second))
}
