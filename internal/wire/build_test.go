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
