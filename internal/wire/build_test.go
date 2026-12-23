package wire

import (
	"strings"
	"testing"

	"github.com/AhMunGa/simpleterm-agent-hooks/internal/jsonx"
)

// "replay":true goes after the other v2 fields and before cut and ts, only on a replay
// (AhMunGa/simple-term#1410); the rest of the plaintext is the same.
func TestReplayField(t *testing.T) {
	sp := Spec{Lines: []jsonx.Line{{P: "fmt", T: 'r', V: "2"}, {P: "req", T: 'o'}, {P: "req.id", T: 's', V: "st-ab"},
		{P: "req.win", T: 's', V: "shell"}, {P: "req.ask", T: 'o'}, {P: "req.ask.cmd", T: 's', V: "make"}}}
	ev := func(replay bool, cmd string) string {
		sp.Lines[5].V = cmd
		p, _ := Build(&Event{Rid: "0123456789abcdef", Ev: "permission", App: "script", Host: "h", Cwd: "c", HasMsg: true, Msg: "m",
			TS: "1793232000", Spec: &sp, Tunnel: true, Decide: true, Nonce: "n1", Replay: replay})
		return p
	}
	first, again := ev(false, "make"), ev(true, "make")
	if strings.Contains(first, "replay") {
		t.Errorf("a first send: %s", first)
	}
	if again != strings.Replace(first, ",\"ts\":", ",\"replay\":true,\"ts\":", 1) {
		t.Errorf("a replay: %s", again)
	}
	long := ev(true, strings.Repeat("x", 9000))
	if !strings.Contains(long, "}},\"replay\":true,\"cut\":{\"req.ask.cmd\":9000},\"ts\":1793232000}") {
		t.Errorf("a replay with a cut: %s", long[len(long)-120:])
	}
}

// "wait_sec":<n> goes on a copy with a nonce, after replay and before cut and ts: the seconds from
// its ts until its hook stops waiting. Never on a copy nobody decides, never cut.
func TestWaitSecField(t *testing.T) {
	sp := Spec{Lines: []jsonx.Line{{P: "fmt", T: 'r', V: "2"}, {P: "req", T: 'o'}, {P: "req.id", T: 's', V: "st-ab"},
		{P: "req.win", T: 's', V: "shell"}, {P: "req.ask", T: 'o'}, {P: "req.ask.cmd", T: 's', V: "make"}}}
	ev := func(tunnel, decide, replay bool, nonce string, wait int64, cmd string) string {
		sp.Lines[5].V = cmd
		p, _ := Build(&Event{Rid: "0123456789abcdef", Ev: "permission", App: "claude-code", Host: "h", Cwd: "c", HasMsg: true, Msg: "m",
			TS: "1793232000", Spec: &sp, Tunnel: tunnel, Decide: decide, Nonce: nonce, Replay: replay, WaitSec: wait})
		return p
	}
	for _, tunnel := range []bool{false, true} {
		plain := ev(tunnel, true, false, "n1", 0, "make")
		if got := ev(tunnel, true, false, "n1", 540, "make"); got != strings.Replace(plain, ",\"ts\":", ",\"wait_sec\":540,\"ts\":", 1) {
			t.Errorf("tunnel %v: %s", tunnel, got)
		}
		for _, p := range []string{plain, ev(tunnel, false, false, "", 540, "make"), ev(tunnel, false, false, "n1", 540, "make"),
			ev(tunnel, true, false, "", 540, "make")} {
			if strings.Contains(p, "wait_sec") {
				t.Errorf("tunnel %v, no decision: %s", tunnel, p)
			}
		}
	}
	// How long it has waited stands beside a replay alone.
	for replay, want := range map[bool]string{true: ",\"replay\":true,\"waited\":240,\"wait_sec\":300,", false: ",\"wait_sec\":300,"} {
		p, _ := Build(&Event{Rid: "0123456789abcdef", Ev: "permission", App: "claude-code", TS: "1793232000", Spec: &sp, Tunnel: true, Decide: true,
			Nonce: "n1", Replay: replay, Waited: 240, WaitSec: 300})
		if !strings.Contains(p, want) || strings.Contains(p, "waited") != replay {
			t.Errorf("replay %v: %s", replay, p)
		}
	}
	if got := ev(true, true, true, "n1", 37, strings.Repeat("x", 9000)); !strings.Contains(got,
		"}},\"replay\":true,\"wait_sec\":37,\"cut\":{\"req.ask.cmd\":9000},\"ts\":1793232000}") {
		t.Errorf("a replay with a cut: %s", got[len(got)-120:])
	}
}
