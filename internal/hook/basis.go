package hook

import "github.com/AhMunGa/simpleterm-agent-hooks/internal/wire"

// basis is what an event rests on (if/event-v2#basis). Whoever makes an event names it, so none can be made
// on a sentence: what an agent's words alone tell is no event, and no field that decides something. The app
// does nothing on an event without one.
//
// The one exception is the user's own (AhMunGa/simple-term#2237): a turn whose last message ends with a question
// mark asks. turn.asks says so; what such an event rests on is the turn's end.
type basis string

const (
	// byForm: the agent said it in a form of its own: a hook's field, a record's field, an exit code, a socket.
	byForm basis = "told"
	// byScreen: a window that stands on its screen now, or went from it. Only where the agent tells it no other
	// way; the place that looks says where that was checked.
	byScreen basis = "screen"
	// noClaim: an event that claims nothing of a session (notify, test, usage), or a script's (simpleterm ask).
	noClaim basis = ""
)

// rests are the values of an event that rests on that.
func rests(on basis, x []wire.Param) []wire.Param {
	return append([]wire.Param{{K: "basis", V: string(on)}}, x...)
}
