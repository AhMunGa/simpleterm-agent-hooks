//go:build hooktest

package watch

import (
	"fmt"
	"time"

	"github.com/AhMunGa/simpleterm-agent-hooks/internal/sys"
)

// A test build tells what one watch cost: a line in the file SIMPLETERM_HOOK_TEST_WATCH_COST names,
// as it ends.
func init() {
	f := sys.TestEnv("WATCH_COST")
	if f == "" {
		return
	}
	began := time.Now()
	atEnd = func(w *watcher) {
		folders := 0
		if c, ok := w.ears.(interface{ count() int }); ok {
			folders = c.count()
		}
		_ = sys.Append(f, fmt.Sprintf("%.1f s own %.1f ms git %.1f ms runs %d folders %d\n", time.Since(began).Seconds(),
			float64(ownTime().Microseconds())/1000, float64(gitTime.Microseconds())/1000, gitRuns, folders))
	}
}
