package hook

import (
	"os"
	"sync/atomic"
	"time"
)

// runLimit is how long an agent is held by a run that waits for nobody. Such a run takes some 20
// milliseconds; what takes longer is broken (an agent that leaves standard input open, a disk
// that does not answer), and would hold the agent until the agent's own limit, 10 to 30 seconds
// at every event.
const runLimit = 5 * time.Second

// quit ends the program. A variable: a Go test goes on.
var quit = func() { os.Exit(0) }

// guard ends this run after runLimit, with the answer Antigravity gets from every run. It is for
// the run an agent waits for, never for the background child, whose jobs have limits of their
// own.
func (h *Hook) guard() {
	h.limit = time.AfterFunc(time.Duration(testInt("RUN_LIMIT", int64(runLimit/time.Second)))*time.Second, func() {
		h.agyDefault()
		quit()
	})
}

// allow gives the run d from now on: it waits for an answer by design.
func (h *Hook) allow(d time.Duration) {
	if h.limit != nil {
		h.limit.Reset(d)
	}
}

// answer marks the agent as answered; false when it already was.
func (h *Hook) answer() bool { return atomic.CompareAndSwapInt32(&h.answered, 0, 1) }
